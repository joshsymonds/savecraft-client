"""
Integration tests for the Savecraft Windows MSI installer.

Runs on windows-latest GitHub Actions runners. Tests:
- MSI silent install puts binaries in %LOCALAPPDATA%\\Savecraft
- Startup registry key is created
- Direct MSI uninstall and CLI removal of a live daemon and tray

For full acceptance on a disposable interactive desktop, run with --before-login,
sign out and back in as the same user, then run with --after-login. Hosted CI
runs only the single-session checks.
"""

import argparse
import ctypes
import json
import os
import re
import shutil
import subprocess
import sys
import tempfile
import threading
import time
import uuid
from contextlib import closing, contextmanager
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
from pathlib import Path
import winreg

INSTALL_DIR = os.path.join(os.environ.get("LOCALAPPDATA", os.path.expandvars(r"%LOCALAPPDATA%")), "Savecraft")
DAEMON_PATH = os.path.join(INSTALL_DIR, "savecraftd.exe")
TRAY_PATH = os.path.join(INSTALL_DIR, "savecraft-tray.exe")
REGISTRY_KEY = r"Software\Microsoft\Windows\CurrentVersion\Run"
DAEMON_REGISTRY_VALUE = "Savecraft Daemon"
TRAY_REGISTRY_VALUE = "Savecraft Tray"


def find_msi() -> str:
    """Find the MSI file in dist/ and return its absolute path."""
    dist = os.path.join(os.path.dirname(__file__), "..", "..", "dist")
    for f in os.listdir(dist):
        if f.endswith(".msi"):
            return os.path.abspath(os.path.join(dist, f))
    raise FileNotFoundError("No .msi file found in dist/")


def msi_actions(log):
    # The final property dump can push the failing action out of the log
    # tail and contains user-specific paths. Retain action results only.
    pattern = re.compile(
        r"Action ended [\d:]+: [\w.]+\. Return value \d+"
        r"|CustomAction [\w.]+ returned actual error code -?\d+"
        r"|MainEngineThread is returning \d+"
        r"|(?:Error |Note: 1: )\d{4}\b"
        r"|SOURCEMGMT: (?:Source is invalid|Source is incorrect|Failed to resolve source)"
    )
    return [match.group() for match in pattern.finditer(log)]


def _run_msiexec(flag: str, msi_path: str, label: str) -> None:
    """Run a direct install, repair or removal with verbose logging."""
    log_file = os.path.join(tempfile.gettempdir(), f"msi_{label}.log")
    result = subprocess.run(
        ["msiexec", flag, msi_path, "/qn", "/norestart", "/l*v", log_file],
        capture_output=True,
        timeout=120,
    )
    if result.returncode != 0:
        print(f"msiexec {label} failed (exit {result.returncode})", file=sys.stderr)
        print(f"MSI path: {msi_path}", file=sys.stderr)
        print(f"MSI exists: {os.path.isfile(msi_path)}", file=sys.stderr)
        if os.path.isfile(msi_path):
            print(f"MSI size: {os.path.getsize(msi_path)} bytes", file=sys.stderr)
        if os.path.isfile(log_file):
            with open(log_file, encoding="utf-16-le", errors="replace") as f:
                log_content = f.read()
            for action in msi_actions(log_content):
                print(action, file=sys.stderr)
        raise RuntimeError(f"MSI {label} failed with exit code {result.returncode}")


def msi_install(msi_path: str) -> None:
    """Use the public setup for fresh install and reinstall."""
    setup = Path(msi_path).with_name("savecraft-setup.exe")
    subprocess.run([setup, "/qn", "/norestart"], check=True, timeout=360)


def msi_uninstall(msi_path: str) -> None:
    """Silently uninstall the MSI."""
    _run_msiexec("/x", msi_path, "uninstall")


def test_install_creates_daemon():
    """After install, savecraftd.exe exists in %LOCALAPPDATA%\\Savecraft."""
    assert os.path.isfile(DAEMON_PATH), f"Daemon not found at {DAEMON_PATH}"


def test_install_creates_tray():
    """After install, savecraft-tray.exe exists in %LOCALAPPDATA%\\Savecraft."""
    assert os.path.isfile(TRAY_PATH), f"Tray not found at {TRAY_PATH}"


def test_install_creates_daemon_registry_key():
    """After install, HKCU Run key exists for Savecraft Daemon."""
    try:
        key = winreg.OpenKey(winreg.HKEY_CURRENT_USER, REGISTRY_KEY, 0, winreg.KEY_READ)
        value, _ = winreg.QueryValueEx(key, DAEMON_REGISTRY_VALUE)
        winreg.CloseKey(key)
        assert "savecraftd.exe" in value, f"Registry value doesn't reference savecraftd.exe: {value}"
    except FileNotFoundError:
        raise AssertionError(f"Registry key {REGISTRY_KEY}\\{DAEMON_REGISTRY_VALUE} not found")


def test_install_creates_tray_registry_key():
    """After install, HKCU Run key exists for Savecraft Tray."""
    try:
        key = winreg.OpenKey(winreg.HKEY_CURRENT_USER, REGISTRY_KEY, 0, winreg.KEY_READ)
        value, _ = winreg.QueryValueEx(key, TRAY_REGISTRY_VALUE)
        winreg.CloseKey(key)
        assert "savecraft-tray.exe" in value, f"Registry value doesn't reference savecraft-tray.exe: {value}"
    except FileNotFoundError:
        raise AssertionError(f"Registry key {REGISTRY_KEY}\\{TRAY_REGISTRY_VALUE} not found")


def test_daemon_runs():
    """The installed daemon starts and responds to version."""
    result = subprocess.run(
        [DAEMON_PATH, "version"],
        capture_output=True,
        text=True,
        timeout=10,
    )
    assert result.returncode == 0, f"Daemon exited with {result.returncode}: {result.stderr}"
    assert len(result.stdout.strip()) > 0, f"No version output (stdout={result.stdout!r}, stderr={result.stderr!r})"


def test_uninstall_removes_daemon():
    """After uninstall, savecraftd.exe is removed."""
    assert not os.path.isfile(DAEMON_PATH), f"Daemon still exists at {DAEMON_PATH}"


def test_uninstall_removes_tray():
    """After uninstall, savecraft-tray.exe is removed."""
    assert not os.path.isfile(TRAY_PATH), f"Tray still exists at {TRAY_PATH}"


def test_uninstall_removes_daemon_registry_key():
    """After uninstall, HKCU Run key for daemon is removed."""
    try:
        key = winreg.OpenKey(winreg.HKEY_CURRENT_USER, REGISTRY_KEY, 0, winreg.KEY_READ)
        winreg.QueryValueEx(key, DAEMON_REGISTRY_VALUE)
        winreg.CloseKey(key)
        raise AssertionError(f"Registry key {REGISTRY_KEY}\\{DAEMON_REGISTRY_VALUE} still exists after uninstall")
    except FileNotFoundError:
        pass  # Expected — key should not exist


def test_uninstall_removes_tray_registry_key():
    """After uninstall, HKCU Run key for tray is removed."""
    try:
        key = winreg.OpenKey(winreg.HKEY_CURRENT_USER, REGISTRY_KEY, 0, winreg.KEY_READ)
        winreg.QueryValueEx(key, TRAY_REGISTRY_VALUE)
        winreg.CloseKey(key)
        raise AssertionError(f"Registry key {REGISTRY_KEY}\\{TRAY_REGISTRY_VALUE} still exists after uninstall")
    except FileNotFoundError:
        pass  # Expected — key should not exist


@contextmanager
def registered_source(config):
    """Let scheduled setup verify a synthetic registration. All other routes stay offline."""
    verified = threading.Event()
    token = uuid.uuid4().hex

    class Handler(BaseHTTPRequestHandler):
        def do_GET(self):
            if self.path == "/api/v1/verify" and self.headers.get("Authorization") == "Bearer " + token:
                verified.set()
                self.send_response(200)
            else:
                self.send_response(503)
            self.end_headers()

    with ThreadingHTTPServer(("127.0.0.1", 0), Handler) as server:
        url = f"http://127.0.0.1:{server.server_port}"
        with config.open("x", encoding="utf-8") as stream:
            stream.write(
                f"SAVECRAFT_SERVER_URL={url}\nSAVECRAFT_INSTALL_URL={url}\n"
                f"SAVECRAFT_AUTH_TOKEN={token}\nSAVECRAFT_SOURCE_UUID={uuid.uuid4()}\n"
                "SAVECRAFT_DEV=1\n"
            )
        thread = threading.Thread(target=server.serve_forever, daemon=True)
        thread.start()
        try:
            yield verified
        finally:
            server.shutdown()
            thread.join()


def read_registration(config):
    assert config.is_file() and not config.is_symlink(), "Lost isolated MSI configuration"
    return config.read_bytes()


def check_registration_migration(config, legacy):
    """Allow only setup's one-time generation addition and envfile.Write formatting."""
    assert b"SAVECRAFT_REGISTRATION_ID=" not in legacy, "Expected a pre-generation fixture"
    migrated = read_registration(config)
    # Go's rand.Text uses 26 base32 characters. Derive every other byte from
    # the original fixture, including both loopback URLs and the source UUID.
    generation = re.search(rb"^SAVECRAFT_REGISTRATION_ID=[A-Z2-7]{26}$", migrated, re.MULTILINE)
    assert generation, "Missing or invalid registration generation"
    lines = sorted([*legacy.splitlines(), generation.group()])
    expected = b"# Daemon configuration\n\n" + b"\n".join(lines) + b"\n"
    assert migrated == expected, "Setup changed the legacy registration or settings"
    return migrated


def shell_command(script):
    return ["powershell.exe", "-NoProfile", "-NonInteractive", "-Command",
            "$ErrorActionPreference='Stop'; [Console]::OutputEncoding=[Text.Encoding]::UTF8; " + script]


def powershell(script):
    return subprocess.run(
        shell_command(script),
        capture_output=True, encoding="utf-8-sig", check=True, timeout=15,
    ).stdout.strip()


def live_pair(rows):
    # Setup and version share the daemon image. Wait until setup itself exits.
    if len(rows) != 2:
        return False
    paths = {os.path.normcase(row["ExecutablePath"] or ""): row for row in rows}
    daemon = paths.get(os.path.normcase(DAEMON_PATH))
    return (daemon is not None and os.path.normcase(TRAY_PATH) in paths
            and (daemon["CommandLine"] or "").split()[-1:] == ["run"])


PROCESS_QUERY = """
        $sid = [Security.Principal.WindowsIdentity]::GetCurrent().User.Value
        $rows = @(Get-CimInstance Win32_Process -Filter "Name='savecraftd.exe' OR Name='savecraft-tray.exe' OR Name='savecraftd.exe.next.exe' OR Name='savecraft-tray.exe.next.exe'" |
            ForEach-Object {
                $owner = Invoke-CimMethod -InputObject $_ -MethodName GetOwnerSid
                if ($owner.ReturnValue -ne 0 -or !$owner.Sid) { throw 'Cannot verify process owner' }
                [pscustomobject]@{
                    Owned = $owner.Sid -eq $sid
                    ExecutablePath = $_.ExecutablePath
                    CommandLine = $_.CommandLine
                }
            })
        ConvertTo-Json -Compress -InputObject $rows
    """


def installed_processes():
    return filter_installed(json.loads(powershell(PROCESS_QUERY)))


def filter_installed(rows):
    installed = {os.path.normcase(path + suffix) for path in (DAEMON_PATH, TRAY_PATH)
                 for suffix in ("", ".next.exe")}
    assert all(row["ExecutablePath"] for row in rows), "Cannot verify running image"
    matches = [row for row in rows if os.path.normcase(row["ExecutablePath"]) in installed]
    assert all(row["Owned"] for row in matches), "Installed image running under a different account"
    return matches


def process_samples(count, interval_ms, timeout):
    # Keep one shell, with a fresh CIM query per sample and a deadline even
    # if a query hangs. The readiness check can close the stream early.
    script = (f"for ($i=0; $i -lt {count}; $i++) {{ "
              f"if ($i) {{ Start-Sleep -Milliseconds {interval_ms} }}; " + PROCESS_QUERY + "}")
    with subprocess.Popen(shell_command(script), stdout=subprocess.PIPE, encoding="utf-8-sig") as child:
        timer = threading.Timer(timeout, child.kill)
        timer.start()
        try:
            for _ in range(count):
                sample = child.stdout.readline()
                assert sample, "Incomplete process observation"
                yield filter_installed(json.loads(sample))
            assert child.wait() == 0, "Process query failed"
        finally:
            timer.cancel()
            if child.poll() is None:
                child.kill()


def wait_for_live_pair():
    with closing(process_samples(150, 500, timeout=75)) as samples:
        for rows in samples:
            if live_pair(rows):
                return
    raise AssertionError(f"Expected installed daemon run and tray after setup, saw {[r['ExecutablePath'] for r in rows]}")


def login_identity():
    # Require a desktop session. A new terminal in the same login is insufficient.
    desktop = powershell("""
        $session = (Get-Process -Id $PID).SessionId
        $shell = Get-Process explorer | Where-Object SessionId -eq $session |
            Sort-Object StartTime | Select-Object -First 1
        if (!$shell) { throw 'Desktop required' }
        [Security.Principal.WindowsIdentity]::GetCurrent().User.Value
        $shell.StartTime.ToFileTimeUtc()
    """)
    user, shell_start = desktop.splitlines()
    logon = subprocess.check_output(["whoami.exe", "/logonid"], timeout=10).strip()
    assert user and logon, "Missing Windows login identity"
    return [user, logon.hex(), int(shell_start)]


def require_new_login(before, current):
    assert before[0] == current[0], "Use the same Windows account"
    assert before[1] != current[1], "Sign out and back in before checking startup"
    assert current[2] > before[2], "Expected a fresh Explorer desktop"


def removal_report(stdout):
    prefix = "Removal pending. Final status: %LOCALAPPDATA%\\"
    assert stdout.startswith(prefix), "Expected a profile-independent pending MSI result"
    name = stdout.removeprefix(prefix).rstrip("\r\n")
    assert re.fullmatch(r"Savecraft-removal-[0-9]+\.log", name), "Unexpected removal status filename"
    return Path(os.environ["LOCALAPPDATA"], name)


def check_shared_profile(path, registration, status):
    assert path.is_file() and not path.is_symlink() and path.read_bytes() == registration, "Shared profile changed"
    text = "\n".join(status)
    assert "Shared configuration and local credentials remain." in text
    assert "remote removal unconfirmed" in text and "Server confirmed" not in text
    assert "Removal complete" not in text and "FIXTURE_SETTING" not in text
    fields = dict(line.split("=", 1) for line in registration.decode().splitlines() if "=" in line)
    for key in ("SAVECRAFT_AUTH_TOKEN", "SAVECRAFT_SOURCE_UUID", "SAVECRAFT_SERVER_URL"):
        assert fields[key] not in text, "Disclosed registration"


def test_cli_uninstall(shared_env=None):
    """Installed CLI hands off to MSI and leaves both login entries and processes absent."""
    from test_msi_setup import check_installed_marker

    check_installed_marker(True)
    with tempfile.TemporaryDirectory() as tmp:
        sentinel = Path(tmp) / "unrelated.save"
        sentinel.write_bytes(b"keep")
        wait_for_live_pair()
        env = {**os.environ, "SAVECRAFT_CACHE_DIR": str(Path(tmp) / "plugins")}
        if shared_env is not None:
            registration = shared_env.read_bytes()
            assert b"FIXTURE_SETTING=preserve" in registration
            retry = Path(tmp) / "retry.exe"
            shutil.copyfile(DAEMON_PATH, retry)
            # Keep the fixture's HTTP loopback origin offline for uninstall.
            env.pop("SAVECRAFT_DEV", None)
        result = subprocess.run(
            [DAEMON_PATH, "uninstall"],
            env=env,
            capture_output=True, text=True, encoding="utf-8", timeout=60, check=True,
        )
        report = removal_report(result.stdout)
        deadline = time.monotonic() + 120
        while time.monotonic() < deadline:
            status = report.read_text(encoding="utf-8", errors="replace").splitlines()
            if status and status[-1] == "MSI removal confirmed.":
                break
            if status and status[-1].startswith("Removal incomplete"):
                raise AssertionError("CLI reported incomplete removal")
            time.sleep(0.5)
        else:
            raise AssertionError("Timed out waiting for MSI handoff")
        if shared_env is not None:
            check_shared_profile(shared_env, registration, status)
            check_removed()
            repeat = subprocess.run([retry, "uninstall"], env=env, capture_output=True,
                                    text=True, encoding="utf-8", timeout=60, check=True)
            assert "No registered MSI." in repeat.stdout
            check_shared_profile(shared_env, registration, repeat.stdout.splitlines())
        assert sentinel.read_bytes() == b"keep"
        assert not list(report.parent.glob("Savecraft-remove-*.exe"))
        report.unlink()
    check_removed()


def check_unregistered():
    code = ctypes.create_unicode_buffer(39)
    result = ctypes.windll.msi.MsiEnumRelatedProductsW("{ABFD37BD-EE90-4422-8423-2ECCD3326A30}", 0, 0, code)
    assert result == 259, "MSI removal did not confirm the absence of related products"


def check_removed(processes=None):
    if processes is None:
        check_unregistered()
    test_uninstall_removes_daemon()
    test_uninstall_removes_tray()
    test_uninstall_removes_daemon_registry_key()
    test_uninstall_removes_tray_registry_key()
    if processes is None:
        processes = installed_processes()
    assert not processes, "Installed daemon or tray still running"


def observe_login():
    # Repeat the file and registry checks throughout the 30-second window.
    with closing(process_samples(16, 2000, timeout=30 + 16 * 15)) as samples:
        for rows in samples:
            check_removed(rows)


def main(argv=None):
    if not __debug__:
        raise RuntimeError("MSI tests require Python assertions")
    parser = argparse.ArgumentParser(description=__doc__)
    modes = parser.add_mutually_exclusive_group()
    modes.add_argument("--before-login", action="store_true")
    modes.add_argument("--after-login", action="store_true")
    args = parser.parse_args(argv)
    marker = Path(os.environ["LOCALAPPDATA"]) / "Savecraft-msi-login.json"
    if args.after_login:
        require_new_login(json.loads(marker.read_text(encoding="utf-8")), login_identity())
        # Allow delayed Run processing, checking throughout the interval.
        observe_login()
        marker.unlink()
        print("PASS: removal persisted across Windows sign-in")
        return
    if marker.exists():
        raise RuntimeError("Previous removal awaits --after-login")
    if args.before_login:
        before = login_identity()

    msi_path = find_msi()
    print(f"Found MSI: {msi_path}")

    # A fresh, disposable runner profile only. Force setup and removal offline,
    # including the scheduled task which doesn't inherit this process's env.
    config = Path(os.environ["APPDATA"]) / "Savecraft" / "env"
    if any(key.startswith("SAVECRAFT_") for key in os.environ):
        raise RuntimeError("Remove ambient Savecraft settings from the disposable profile")
    if config.exists() or Path(INSTALL_DIR).exists():
        raise RuntimeError("MSI test requires a clean disposable profile")
    config.parent.mkdir(parents=True, exist_ok=True)

    # Both installs must pass the MSI startup check before exercising removal.
    with registered_source(config) as verified:
        legacy = read_registration(config)
        msi_install(msi_path)
        assert verified.is_set(), "Scheduled setup never verified the fixture registration"
        registration = check_registration_migration(config, legacy)
        test_install_creates_daemon()
        test_install_creates_tray()
        test_install_creates_daemon_registry_key()
        test_install_creates_tray_registry_key()
        test_daemon_runs()
        wait_for_live_pair()
        msi_uninstall(msi_path)
        check_removed()
        assert read_registration(config) == registration, "Lost isolated MSI configuration"
        verified.clear()
        msi_install(msi_path)
        assert verified.is_set(), "Reinstalled setup never verified the fixture registration"
        assert read_registration(config) == registration, "Reinstall changed the MSI configuration"
        test_install_creates_daemon_registry_key()
        test_install_creates_tray_registry_key()
        test_cli_uninstall()
        assert not config.exists(), "CLI did not remove the verified profile"

    if args.before_login:
        with marker.open("x", encoding="utf-8") as f:
            json.dump(before, f)
        print("PENDING: sign out and back in, then run with --after-login")
    else:
        print("Single-session checks passed. Fresh login was not tested.")


if __name__ == "__main__":
    main()
