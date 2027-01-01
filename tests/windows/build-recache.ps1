# Run inside the loopback fixture build, with its disposable signing certificate.
$ErrorActionPreference = 'Stop'
if ($env:RUNNER_ENVIRONMENT -ne 'github-hosted' -or $env:RUNNER_OS -ne 'Windows') {
    throw 'Hosted Windows fixture build only'
}

# Schedule a checked failure in the execution script. Only the explicit test
# transaction can arm it, and only if MSI reports the requested rollback mode.
$injection = @'
    <CustomAction Id="AbortRecache" Directory="INSTALLFOLDER" Execute="deferred" Return="check"
                  ExeCommand="&quot;[SystemFolder]cmd.exe&quot; /d /c exit 42" />
    <InstallExecuteSequence>
      <Custom Action="AbortRecache" After="RegisterProduct"
              Condition='(ABORTRECACHE = "on" AND NOT RollbackDisabled) OR (ABORTRECACHE = "off" AND RollbackDisabled)' />
'@
$source = [IO.File]::ReadAllText('install/windows/savecraft.wxs')
$source.Replace('<InstallExecuteSequence>', $injection) | Set-Content -Encoding utf8NoBOM dist/recache.wxs

function Build-RecacheMsi($output, $daemon, $tray) {
    wix build -arch x64 -d Version=1.1.0 -d DaemonPath=$daemon -d TrayPath=$tray -o $output dist/recache.wxs
    if ($LASTEXITCODE) { throw 'Recache MSI build failed' }
}

# The guard fingerprints the action sequence. Link the fixture's own layout
# into both images so a committed conversion is eligible for the same retry.
Build-RecacheMsi dist/recache-layout.msi go.mod go.mod
$layout = (Get-Item dist/recache-layout.msi).FullName
$env:SAVECRAFT_MSI_LAYOUT = powershell.exe -NoProfile -NonInteractive -File internal/svcmgr/package.ps1 -Layout $layout
if ($LASTEXITCODE) { throw 'Recache layout failed' }
try {
    just build-windows 1.1.0 1.1.0 $origin $origin savecraft 39182 $origin
    if ($LASTEXITCODE) { throw 'Recache component build failed' }
} finally {
    Remove-Item Env:SAVECRAFT_MSI_LAYOUT
}
$daemon = 'dist/savecraft-daemon-windows-amd64.exe'
$tray = 'dist/savecraft-tray-windows-amd64.exe'
Sign-Fixture $daemon
Sign-Fixture $tray
Build-RecacheMsi dist/savecraft.msi $daemon $tray
just build-setup
if ($LASTEXITCODE) { throw 'Recache setup build failed' }
Sign-Fixture dist/savecraft-setup.exe
New-Item -ItemType Directory -Path dist/recache
Move-Item dist/savecraft.msi,dist/savecraft-setup.exe dist/recache/
