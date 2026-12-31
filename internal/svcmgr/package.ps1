# Invoked in a separate, short-lived Windows PowerShell process. Read the
# registered product through Windows Installer. Never run its actions or edit
# its database. The only writable database is a copy of the embedded MSI.
param([string]$Layout)
$ErrorActionPreference = 'Stop'
[Console]::OutputEncoding = [Text.UTF8Encoding]::new($false)
$installer = New-Object -ComObject WindowsInstaller.Installer
$installer.UILevel = 2
$upgrade = '{ABFD37BD-EE90-4422-8423-2ECCD3326A30}'
$source = $env:SAVECRAFT_PACKAGE
$conversionGuard = 'NOT UPGRADINGPRODUCTCODE AND NOT (REINSTALLMODE = "vpmus" AND REINSTALL = "Main" AND NOT REMOVE)'


function Read-Rows($db, $sql) {
    # Use the Installer automation interface explicitly. Windows PowerShell
    # otherwise adapts COM record properties differently across hosts.
    $view = $db.GetType().InvokeMember('OpenView', 'InvokeMethod', $null, $db, @($sql))
    [void]$view.GetType().InvokeMember('Execute', 'InvokeMethod', $null, $view, $null)
    try {
        while ($true) {
            $record = $view.GetType().InvokeMember('Fetch', 'InvokeMethod', $null, $view, $null)
            if ($null -eq $record) { break }
            $count = $record.GetType().InvokeMember('FieldCount', 'GetProperty', $null, $record, $null)
            if ($count -lt 1) { throw 'missing MSI fields' }
            $values = [string[]]::new($count)
            for ($i=1; $i -le $count; $i++) {
                $value = $record.GetType().InvokeMember('StringData', 'GetProperty', $null, $record, @($i))
                $values[$i-1] = [string]$value
            }
            $values -join [char]31
        }
    } finally {
        [void]$view.GetType().InvokeMember('Close', 'InvokeMethod', $null, $view, $null)
    }
}

function Get-Value($db, $name) {
    Read-Rows $db "SELECT ``Value`` FROM ``Property`` WHERE ``Property``='$name'"
}

function Get-Code($value) {
    $id = [guid]$value
    if ($id -eq [guid]::Empty) { throw 'empty identity' }
    $id.ToString('B').ToUpperInvariant()
}

# Canonicalize the release-independent portion of the *current* WiX
# definition. Direct maintenance and CLI have no incoming MSI to compare
# against. Link this same digest into both at build time.
function Get-Layout($db, $legacy, $reference) {
    $tables = [ordered]@{
        Component='Component,ComponentId,Directory_,Attributes,Condition,KeyPath'
        File='File,Component_,FileName,Attributes'
        Registry='Component_,Registry,Root,Key,Name,Value'
        FeatureComponents='Component_,Feature_'
        Feature='Feature,Feature_Parent,Level,Attributes'
        Directory='Directory,Directory_Parent,DefaultDir'
        RemoveFile='FileKey,Component_,FileName,DirProperty,InstallMode'
    }
    if (!$legacy) {
        $tables.CustomAction='Action,Type,Source,Target'
        $tables.Binary='Name'
        $tables.InstallExecuteSequence='Action,Condition,Sequence'
    }
    [string[]]$rows = foreach ($table in $tables.Keys) {
        $fields = $tables[$table].Replace(',', '`,`')
        $sql = "SELECT ``$fields`` FROM ``$table``"
        foreach ($row in (Read-Rows $db $sql)) {
            $parts = $row.Split([char]31)
            $columns = $tables[$table].Split(',').Length
            if ($parts.Length -ne $columns -or $row.Contains("`n")) {
                if ($Layout) { [Console]::Error.WriteLine("Layout query $sql returned " + ($parts -join '|')) }
                throw "invalid $table row ($($parts.Length) fields, expected $columns)"
            }
            if ($legacy -and $reference -and
                ($parts[0] -in 'ScopedRemovalMarker','SavecraftScopedRemovalV1','RefreshTray','RefreshDaemon' -or
                ($table -eq 'FeatureComponents' -and $parts[1] -in 'RefreshTray','RefreshDaemon'))) { continue }
            $table + ':' + $row
        }
    }
    foreach ($table in (Read-Rows $db 'SELECT `Name` FROM `_Tables`')) {
        if ($table -eq 'MsiFileHash' -or ($legacy -and $table -eq 'Wix4CloseApplication')) { continue }
        # Only the new source has an Add/Remove Programs icon. Project it
        # out of the reference when comparing to a pre-marker product.
        if ($legacy -and $reference -and $table -eq 'Icon') { continue }
        $rows += 'Table:' + $table
    }
    $normal = Get-Digest $rows
    if ($legacy -or !$reference) { return $normal }

    # A retry may encounter the exact small update built by New-Update.
    # Predict its sequence from our own WiX definition, never from the
    # installed package. Both forms must schedule the maintenance guard.
    [string[]]$converted = foreach ($row in $rows) {
        if ($row.StartsWith('InstallExecuteSequence:')) {
            $parts = $row.Split([char]31)
            if ($parts[0] -in 'InstallExecuteSequence:RemoveExistingProducts','InstallExecuteSequence:VerifySavecraftStartup') { continue }
            if ($parts[0] -eq 'InstallExecuteSequence:RequireScopedRemoval') {
                $parts[1] = $conversionGuard
                $row = $parts -join [char]31
            }
        }
        $row
    }
    $normal + '.' + (Get-Digest $converted)
}

function Get-Digest([string[]]$rows) {
    [Array]::Sort($rows, [StringComparer]::Ordinal)
    $bytes = [Text.Encoding]::UTF8.GetBytes(($rows -join "`n"))
    [Convert]::ToBase64String([Security.Cryptography.SHA256]::Create().ComputeHash($bytes))
}

if ($Layout) {
    Get-Layout ($installer.OpenDatabase($Layout,0)) $false $true
    exit 0
}

function Assert-Layout($db, $legacy, $state) {
    $want = $env:SAVECRAFT_LAYOUT
    if ($source) { $want = Get-Layout $release $legacy $true }
    if (!$want) { throw 'missing package layout' }
    $expected = $want.Split('.')
    $actual = Get-Layout $db $legacy $false
    if ($actual -cne $expected[0] -and
        ($legacy -or ($source -and $product -eq $target) -or $actual -cne $expected[1])) {
        throw 'unexpected package layout'
    }

    foreach ($id in 'DaemonExe','TrayExe') {
        $component = Read-Rows $db "SELECT ``ComponentId`` FROM ``Component`` WHERE ``Component``='$id'"
        # For scoped installations the caller validates the registered
        # path with MsiGetComponentPathExW, including a missing key file.
        if (!$legacy) {
            $state[$id] = Get-Code $component
            continue
        }
        $name = if ($id -eq 'DaemonExe') {'savecraftd.exe'} else {'savecraft-tray.exe'}
        $expected = [IO.Path]::Combine($env:SAVECRAFT_FOLDER, $name)
        if ($installer.ComponentPath($product, $component) -ne $expected) { throw 'redirected image' }
    }
}

function Assert-LegacyActions($db) {
    # Check the full operation set. None of these actions are executed.
    $targets = @(Read-Rows $db 'SELECT `Target` FROM `Wix4CloseApplication`')
    if ($targets.Count -ne 2 -or (Compare-Object @('savecraftd.exe','savecraft-tray.exe') $targets)) { throw 'unknown close targets' }
    $util = 'Wix4UtilCA_X64'
    $expected = @(
        "1|$util|WixCloseApplications"
        "3073|$util|WixCloseApplicationsDeferred"
        "65|$util|WixCheckRebootRequired"
    )
    $commands = @{
        CreateLaunchTask='/create /tn "Savecraft_Launch" /tr "\"[INSTALLFOLDER]savecraftd.exe\" setup" /sc once /st 00:00 /f'
        RunLaunchTask='/run /tn "Savecraft_Launch"'
        DeleteLaunchTask='/delete /tn "Savecraft_Launch" /f'
    }
    foreach ($action in $commands.Keys) {
        $expected += "1089|$util|WixQuietExec"
        $expected += '51|' + $action + '|"[SystemFolder]schtasks.exe" ' + $commands[$action]
        if ((Read-Rows $db "SELECT ``Target`` FROM ``CustomAction`` WHERE ``Action``='$action'") -cne 'WixQuietExec') { throw 'unexpected task' }
    }
    $actual = @(Read-Rows $db 'SELECT `Type`,`Source`,`Target` FROM `CustomAction`' | ForEach-Object { $_.Replace([char]31,[char]'|') })
    if ($actual.Count -ne $expected.Count -or (Compare-Object $expected $actual)) { throw 'unknown predecessor' }
}

function New-Update($path, $next) {
    [IO.File]::Copy($source, $path, $false)
    $copy = $installer.OpenDatabase($path, 1)
    # Small update, same ProductCode, version, filename and existing components.
    # No RemoveExistingProducts, setup or first install in this transaction.
    foreach ($sql in @(
        "UPDATE ``Property`` SET ``Value``='$product' WHERE ``Property``='ProductCode'",
        "UPDATE ``Property`` SET ``Value``='$version' WHERE ``Property``='ProductVersion'",
        "DELETE FROM ``InstallExecuteSequence`` WHERE ``Action``='RemoveExistingProducts'",
        "DELETE FROM ``InstallExecuteSequence`` WHERE ``Action``='VerifySavecraftStartup'",
        "UPDATE ``InstallExecuteSequence`` SET ``Condition``='$conversionGuard' WHERE ``Action``='RequireScopedRemoval'",
        "INSERT INTO ``LaunchCondition`` (``Condition``,``Description``) VALUES ('Installed','Run Savecraft Setup.')"
    )) {
        $view = $copy.OpenView($sql)
        [void]$view.Execute()
        [void]$view.Close()
    }
    $summary = $copy.SummaryInformation(1)
    $summary.Property(9) = $next
    [void]$summary.Persist()
    [void]$copy.Commit()
}

if ($source) {
    $release = $installer.OpenDatabase($source, 0)
    $target = Get-Code (Get-Value $release 'ProductCode')
    $targetPackage = Get-Code ($release.SummaryInformation(0).Property(9))
    $targetVersion = Get-Value $release 'ProductVersion'
}
$related = @($installer.RelatedProducts($upgrade))
if ($related.Count -eq 0) {
    if ($source -and @($installer.ProductsEx($target, '', 7)).Count) { throw 'conflicting product' }
    @{Kind='absent'; Version=$targetVersion} | ConvertTo-Json -Compress
    exit 0
}
if ($related.Count -ne 1) { throw 'multiple registrations' }
$product = Get-Code $related[0]
$instances = @($installer.ProductsEx($product, '', 7))
if ($instances.Count -ne 1) { throw 'unexpected registration count' }
$instance = $instances[0]
$context = $instance.GetType().InvokeMember('Context', 'GetProperty', $null, $instance, $null)
$sid = $instance.GetType().InvokeMember('UserSid', 'GetProperty', $null, $instance, $null)
if ($context -ne 2) { throw 'unexpected installation context' }
if ($sid -ne [Security.Principal.WindowsIdentity]::GetCurrent().User.Value) { throw 'unexpected account' }
if ($installer.ProductInfo($product, 'AssignmentType') -ne '0') { throw 'unexpected assignment' }
if ($installer.ProductInfo($product, 'ProductName') -cne 'Savecraft') { throw 'unexpected product name' }
if ($installer.ProductInfo($product, 'Transforms')) { throw 'transformed product' }
if (@($installer.Patches($product)).Count) { throw 'patched product' }
$version = $installer.ProductInfo($product, 'VersionString')
$package = Get-Code ($installer.ProductInfo($product, 'PackageCode'))
$db = $installer.OpenDatabase($installer.ProductInfo($product, 'LocalPackage'), 0)
$info = $db.SummaryInformation(0)
if ($version -notmatch '^[0-9]+\.[0-9]+\.[0-9]+$' -or ($source -and [version]$version -gt [version]$targetVersion) -or
    $info.Property(7) -notlike 'x64;*' -or (Get-Code ($info.Property(9))) -ne $package -or
    (Get-Value $db 'ProductCode') -ne $product -or (Get-Value $db 'UpgradeCode') -ne $upgrade -or
    (Get-Value $db 'ProductVersion') -ne $version -or (Get-Value $db 'ALLUSERS') -or
    (Get-Value $db 'ProductName') -cne 'Savecraft' -or (Get-Value $db 'Manufacturer') -cne 'Savecraft') {
    throw 'unexpected database'
}
$features = @(Read-Rows $db 'SELECT `Feature` FROM `Feature`')
$legacy = $features -notcontains 'SavecraftScopedRemovalV1'
if ($legacy -and !$source) {
    @{Kind='legacy';Product=$product} | ConvertTo-Json -Compress
    exit 0
}
$state = @{Product=$product; Package=$package; Kind='scoped';Version=$targetVersion}
Assert-Layout $db $legacy $state
if (!$source) {
    $state.Version = $version
    $state | ConvertTo-Json -Compress
    exit 0
}
if ($product -eq $target -or $package -eq $targetPackage) {
    if ($product -ne $target -or $package -ne $targetPackage -or $version -ne $targetVersion -or $legacy) {
        throw 'inconsistent product identity'
    }
    $state.Kind = 'current'
} elseif ([version]$version -ge [version]$targetVersion -or @($installer.ProductsEx($target, '', 7)).Count) {
    throw 'conflicting release'
}
if ($legacy) {
    Assert-LegacyActions $db
    $name = $installer.ProductInfo($product, 'PackageName')
    if ($name -ne [IO.Path]::GetFileName($name) -or $name.IndexOfAny([IO.Path]::GetInvalidFileNameChars()) -ge 0 -or
        [IO.Path]::GetExtension($name) -ne '.msi') { throw 'invalid package filename' }
    $dir = [IO.Path]::Combine([IO.Path]::GetDirectoryName($source), 'update')
    if ([IO.Directory]::Exists($dir)) { throw 'unexpected staging directory' }
    [void][IO.Directory]::CreateDirectory($dir)
    $path = [IO.Path]::Combine($dir, $name)
    $state.Kind = 'legacy'
    $state.Filename = $name
    $state.Next = Get-Code ([guid]::NewGuid())
    try {
        New-Update $path $state.Next
        [GC]::Collect()
        [GC]::WaitForPendingFinalizers()
        # Installer hosts can lack the PowerShell Utility module. Hash
        # the closed, committed copy directly without buffering the MSI.
        $hash = [Security.Cryptography.SHA256]::Create()
        try {
            $inputFile = [IO.File]::OpenRead($path)
            try {
                $state.Digest = [BitConverter]::ToString($hash.ComputeHash($inputFile)).Replace('-', '')
            } finally {
                $inputFile.Dispose()
            }
        } finally {
            $hash.Dispose()
        }
    } catch {
        [GC]::Collect()
        [GC]::WaitForPendingFinalizers()
        [IO.File]::Delete($path)
        [IO.Directory]::Delete($dir)
        throw
    }
}
$state | ConvertTo-Json -Compress
