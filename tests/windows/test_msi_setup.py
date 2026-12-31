"""Disposable Windows x64 runner only. No real account or endpoints."""
import argparse
import csv
import ctypes
import functools
import gzip
import hashlib
import http.client
import json
import os
import shutil
import subprocess
import sys
import tempfile
import threading
import time
import xml.etree.ElementTree as ET
from contextlib import contextmanager
from pathlib import Path

HOST = "127.0.0.1"
PORT = 39184  # setup profile overrides the 39182 compiled into both executables
GUARD = "RequireScopedRemoval"
ORIGIN = f"http://{HOST}:39183"
UUID = b"12345678-1234-4123-8123-123456789012"
TOKEN = b"synthetic-msi-token"
NEW_UUID = b"87654321-4321-4123-8123-123456789012"
NEW_TOKEN = b"replacement-msi-token"


def varint(n):
    return bytes([n]) if n < 128 else bytes([128 | (n & 127)]) + varint(n >> 7)


def field(tag, data):
    return varint(tag * 8 + 2) + varint(len(data)) + data


def expires():
    return b"\x08" + varint(int(time.time()) + 600)


class Fixture:
    registrations = 0
    verify = 200
    token = TOKEN
    replace = False
    rejected = 0
    refused_daemon = False
    opened_link = False
    linked = False
    unlink = False
    connection = None

    def request(self, conn, req):
        if req.path == "/link/DEF-456":
            self.opened_link = True
            return conn.respond(200, "Fixture link opened")
        if req.path == "/api/v1/verify":
            if req.headers.get("Authorization") != "Bearer " + self.token.decode():
                return conn.respond(403, "unexpected verification token")
            if self.verify == 401:
                self.rejected += 1
            return conn.respond(self.verify, "fixture")
        if req.path == "/ws/register":
            self.registrations += 1
            if self.verify == 401 and not self.replace:
                return conn.respond(503, "registration unavailable")
        elif req.path != "/ws/daemon" or req.headers.get("Authorization") != "Bearer " + self.token.decode():
            return conn.respond(403, "unexpected daemon request")
        elif self.verify != 200:
            self.refused_daemon = True
            return conn.respond(503, "offline")
        return None

    def observe(self, msg):
        # Unlike registration, daemon protocol messages use a gzip envelope.
        if msg.startswith(b"\x1f\x8b"):
            msg = gzip.decompress(msg)
        if msg.startswith(varint(103 * 8 + 2)):
            self.unlink = True

    def handle(self, conn):
        if conn.request.path == "/ws/register":
            assert conn.recv(timeout=10).startswith(varint(80 * 8 + 2))
            uuid, code = UUID, b"ABC-123"
            if self.replace:
                assert self.rejected == 2 and self.verify == 401
                uuid, self.token, code = NEW_UUID, NEW_TOKEN, b"JKL-012"
                self.verify = 200
            conn.send(field(81, field(1, uuid) + field(2, self.token) +
                            field(3, code) + field(4, expires())))
            return
        self.observe(conn.recv(timeout=15))
        self.connection = conn
        if self.linked:
            conn.send(field(102, b""))
        # Only registration supplies ABC-123. Never mask a lost initial code.
        for msg in conn:
            self.observe(msg)

    def code(self, code):
        self.connection.send(field(101, field(1, code) + field(2, expires())))


@functools.cache
def profile_id():
    # Match localapi.ProfileID for the disposable login and production-flavor fixture.
    output = subprocess.check_output(
        ["whoami.exe", "/user", "/fo", "csv", "/nh"], timeout=10, encoding="oem"
    )
    _, sid = next(csv.reader(output.splitlines()))
    assert sid.startswith("S-1-")
    return hashlib.sha256((sid + "\0savecraft").encode()).hexdigest()


def api(endpoint):
    conn = http.client.HTTPConnection(HOST, PORT, timeout=2)
    try:
        conn.request("GET", "/" + endpoint, headers={"X-Savecraft-Profile": profile_id()})
        response = conn.getresponse()
        assert response.getheader("X-Savecraft-Profile") == profile_id(), "wrong daemon profile"
        return response.status, json.loads(response.read())
    finally:
        conn.close()


def eventually(check, timeout=60):
    end = time.monotonic() + timeout
    while time.monotonic() < end:
        try:
            if check():
                return
        except (OSError, http.client.HTTPException):
            pass
        time.sleep(0.5)
    raise AssertionError(f"timed out at check on line {check.__code__.co_firstlineno}")


def check_process_scope():
    # Name-only CloseApplication also runs during maintenance and can kill
    # another user's executable or a different installation.
    package = ET.parse(Path(__file__).resolve().parents[2] / "install/windows/savecraft.wxs")
    assert not package.findall(".//{*}CloseApplication"), "unsafe image-name shutdown"
    assert package.find(".//{*}MajorUpgrade").get("Schedule") == "afterInstallExecute"
    marker = package.find(".//{*}Feature[@Id='Main']/{*}Feature[@Id='SavecraftScopedRemovalV1']")
    assert marker is not None and marker.find("{*}ComponentRef") is not None, "missing removal marker"
    # A reinstall only selects the old Main feature. Its new child must
    # follow Main or the updated product remains ineligible for removal.
    assert marker.get("InstallDefault") == "followParent" and marker.get("AllowAbsent") == "no", (
        "maintenance update may omit the scoped removal feature")
    guard = package.find(f".//{{*}}CustomAction[@Id='{GUARD}']")
    assert guard is not None and guard.get("BinaryRef") and guard.get("Return") == "check"
    action = package.find(f".//{{*}}InstallExecuteSequence/{{*}}Custom[@Action='{GUARD}']")
    assert action is not None and action.get("Before") == "InstallValidate"


@contextmanager
def unrelated_processes():
    # Long-running local programs, outside every installation and profile root
    # used by Savecraft. Clean up only the processes started by this fixture.
    with tempfile.TemporaryDirectory() as temp:
        sentinels = []
        try:
            for name in ("savecraft-tray.exe", "savecraftd.exe"):
                image = Path(temp, name)
                shutil.copyfile(Path(os.environ["SystemRoot"], "System32", "ping.exe"), image)
                sentinels.append(subprocess.Popen([str(image), "-t", "127.0.0.1"],
                                                  stdout=subprocess.DEVNULL))
            yield
            assert all(p.poll() is None for p in sentinels), "MSI stopped unrelated executable"
        finally:
            for proc in sentinels:
                if proc.poll() is None:
                    proc.terminate()
                proc.wait(timeout=10)


def check_installed_marker(expected):
    code = ctypes.create_unicode_buffer(39)
    msi = ctypes.windll.msi
    upgrade = "{ABFD37BD-EE90-4422-8423-2ECCD3326A30}"
    assert msi.MsiEnumRelatedProductsW(upgrade, 0, 0, code) == 0
    state = ctypes.c_int()
    result = msi.MsiQueryFeatureStateExW(code.value, None, 2, "SavecraftScopedRemovalV1",
                                         ctypes.byref(state))
    if expected:
        assert result == 0 and state.value == 3, (result, state.value)
    else:
        assert result == 1606, result  # ERROR_UNKNOWN_FEATURE
    product = code.value
    assert msi.MsiEnumRelatedProductsW(upgrade, 0, 1, code) == 259  # ERROR_NO_MORE_ITEMS
    return product


def visible_code(pid, code, previous="", *, click=False):
    # Poll within one UIA client per transition. Re-resolve the tray window
    # each time so both in-place refresh and WebView recreation work.
    script = f"""
    $tray = {pid}
    $expected = '{code}'
    $previous = '{previous}'
    $click = ${click}
    """ + """
    $ErrorActionPreference = 'Stop'
    Add-Type -AssemblyName UIAutomationClient, UIAutomationTypes
    $owner = [Windows.Automation.PropertyCondition]::new(
        [Windows.Automation.AutomationElement]::ProcessIdProperty, $tray)
    $desktop = [Windows.Automation.AutomationElement]::RootElement
    $children = [Windows.Automation.TreeScope]::Children
    $descendants = [Windows.Automation.TreeScope]::Descendants
    function VisibleNamed($root, $name) {
        $condition = [Windows.Automation.PropertyCondition]::new(
            [Windows.Automation.AutomationElement]::NameProperty, $name)
        $root.FindAll($descendants, $condition) | Where-Object { !$_.Current.IsOffscreen }
    }
    while ($true) {
        Start-Sleep -Milliseconds 250
        try {
            $windows = @($desktop.FindAll($children, $owner) | Where-Object {
                $_.Current.ClassName -eq 'webview' -and $_.Current.Name -eq 'Savecraft' -and
                !$_.Current.IsOffscreen
            })
            if ($windows.Count -ne 1) { continue }
            $root = $windows[0]
            if (!(VisibleNamed $root $expected)) { continue }
            if ($previous -and (VisibleNamed $root $previous)) { continue }
            if (!$click) { exit 0 }
            $links = @(VisibleNamed $root 'Link Account' | Where-Object {
                $_.Current.ControlType -eq [Windows.Automation.ControlType]::Button
            })
            if ($links.Count -ne 1) { continue }
            $invoke = $links[0].GetCurrentPattern([Windows.Automation.InvokePattern]::Pattern)
        } catch [Windows.Automation.ElementNotAvailableException] { continue }
        $invoke.Invoke()
        exit 0
    }
    """
    subprocess.run(["powershell.exe", "-NoProfile", "-NonInteractive", "-Command", script],
                   check=True, timeout=60)


@contextmanager
def unrelated_legacy_mutex():
    kernel = ctypes.WinDLL("kernel32", use_last_error=True)
    kernel.CreateMutexW.restype = ctypes.c_void_p
    handle = kernel.CreateMutexW(None, False, r"Global\Savecraft_Tray")
    assert handle
    try:
        assert ctypes.get_last_error() != 183  # ERROR_ALREADY_EXISTS
        yield
    finally:
        kernel.CloseHandle(ctypes.c_void_p(handle))


def interrupt_after_conversion(setup):
    # Suspend only our bootstrapper while Windows Installer commits. Kill it
    # before it can start the major upgrade. No special production test flags.
    import psutil
    with subprocess.Popen([setup, "/quiet"]) as child:
        try:
            proc = psutil.Process(child.pid)
            deadline = time.monotonic() + 120
            while time.monotonic() < deadline:
                assert child.poll() is None, "missed conversion"
                for installer in proc.children():
                    try:
                        if "REINSTALLMODE=vpmus" not in installer.cmdline():
                            continue
                        proc.suspend()
                        assert installer.wait(timeout=120) == 0
                        return
                    except psutil.NoSuchProcess:
                        continue
                time.sleep(0.01)
            raise AssertionError("no conversion")
        finally:
            child.kill()
            child.wait(timeout=10)


def journey(server, env, folder, args):
    import winreg

    import psutil
    from test_msi_install import REGISTRY_KEY, _run_msiexec, test_cli_uninstall

    log = folder / "startup.log"

    def install(flag, version, expected="ready", *, interactive=False, running=None):
        before_logs = set(folder.glob("startup*.log"))
        trace = Path("dist", f"setup-{version}-{flag[1:]}-{expected}.log")
        trace.unlink(missing_ok=True)
        if expected == "blocked":
            command = ["msiexec", flag, str(Path("dist", version, "savecraft.msi").resolve()),
                       "/qn", "/norestart", "/l*v", str(trace)]
        else:
            command = [Path("dist", version, "savecraft-setup.exe").resolve()]
            if not interactive:
                command.append("/quiet")
        result = subprocess.run(command, check=False, timeout=360, capture_output=True)
        if expected == "blocked":
            assert result.returncode == 1603
            assert GUARD.encode() + b". Return value 3" in trace.read_bytes().replace(b"\0", b"")
            return
        startup, = set(folder.glob("startup*.log")) - before_logs
        evidence = startup.read_text(errors="replace")
        print(version, flag, result.returncode, evidence, flush=True)
        assert (result.returncode == 0) == (expected == "ready")
        assert "Setup launched" in evidence
        if expected == "ready":
            assert "Daemon and tray ready" in evidence
            eventually(lambda: healthy(running or version))
            if args.interactive and version == "1.1.0":
                expected_hash = hashlib.sha256(newer.read_bytes()).hexdigest().upper()
            else:
                expected_hash = Path("dist", version, "tray.sha256").read_text().strip()
            with (folder / "savecraft-tray.exe").open("rb") as image:
                assert hashlib.file_digest(image, "sha256").hexdigest().upper() == expected_hash
        else:
            assert expected in evidence and "run savecraftd.exe setup" in evidence

    def processes(name):
        return [p for p in psutil.process_iter(["exe"]) if p.info["exe"] and
                Path(p.info["exe"]) == folder / name]

    def healthy(version):
        status, boot = api("boot")
        return (status == 200 and boot.get("version") == version and
                boot["state"] in ("registered", "running") and
                len(processes("savecraftd.exe")) == len(processes("savecraft-tray.exe")) == 1)

    def installed():
        for name in ("savecraft-tray.exe", "savecraftd.exe"):
            proc, = processes(name)
            yield proc

    def stop_installed():
        for proc in installed():
            proc.terminate()
            proc.wait(timeout=10)

    user = ctypes.windll.user32
    user.FindWindowW.restype = ctypes.c_void_p

    def dialog():
        return user.FindWindowW("webview", "Savecraft")

    def show_code(code, previous="", *, click=False):
        eventually(lambda: api("link")[1].get("linkCode") == code)
        tray, = processes("savecraft-tray.exe")
        visible_code(tray.pid, code, previous, click=click)

    def pending():
        return api("link")[0] == 503 and not api("boot")[1]["linked"]

    def linked():
        return api("boot")[1].get("linked") and api("link")[0] == 404

    def confirm():
        server.linked = True
        server.connection.send(field(102, b""))
        eventually(lambda: linked() and not dialog())

    # The frozen predecessor runs image-wide actions even on first install.
    # Only seed a clean, ephemeral hosted machine before starting namesakes.
    assert not any(p.info["name"] and p.info["name"].lower() in ("savecraftd.exe", "savecraft-tray.exe")
                   for p in psutil.process_iter(["name"]))
    seed = "foreign" if args.foreign else ("second" if args.interactive else "first")
    predecessor = Path("dist", seed, "savecraft.msi").resolve()
    _run_msiexec("/i", str(predecessor), "seed")
    predecessor.unlink()  # Setup cannot depend on the original source media.
    eventually(lambda: healthy("1.0.0"))
    check_installed_marker(False)
    eventually(lambda: server.connection is not None)
    if not (args.interactive or args.interrupted or args.foreign):
        show_code("ABC-123")
        server.code(b"DEF-456")
        show_code("DEF-456", "ABC-123", click=True)
        eventually(lambda: server.opened_link)
        server.code(b"GHI-789")
        show_code("GHI-789", "DEF-456")
    confirm()
    assert healthy("1.0.0")
    credentials = env.read_bytes()
    assert UUID in credentials and TOKEN in credentials and b"FIXTURE_SETTING=preserve" in credentials
    setup = Path("dist/1.1.0/savecraft-setup.exe").resolve()
    if args.foreign:
        before = list(installed())
        original = check_installed_marker(False)
        with unrelated_processes():
            assert subprocess.run([setup, "/qn"], timeout=120).returncode != 0
            assert check_installed_marker(False) == original
            assert list(installed()) == before and env.read_bytes() == credentials
        return
    # Interruption uses the untouched seed. The other two journeys each
    # have a different component ahead of the incoming MSI.
    daemon = folder / "savecraftd.exe"
    newer = Path("dist", seed, "newer.exe")
    preserved = folder / "savecraft-tray.exe" if args.interactive else daemon
    prior_version, upgraded_version = "1.0.0", "1.1.0"
    if not args.interrupted:
        stop_installed()
        if not args.interactive:
            prior_version = upgraded_version = "1.1.5"
        shutil.copyfile(newer, preserved)
        subprocess.Popen([daemon, "run"])
        subprocess.Popen([folder / "savecraft-tray.exe"])
        eventually(lambda: healthy(prior_version) and linked())
    save = folder / "unrelated.save"
    save.write_bytes(b"synthetic save")

    original = check_installed_marker(False)
    with unrelated_processes():
        if not (args.interrupted or args.interactive):
            # The unmarked package cannot be removed directly.
            result = subprocess.run([daemon, "uninstall"], capture_output=True, text=True,
                                    encoding="utf-8", timeout=90)
            assert result.returncode != 0 and not result.stdout
            assert "Automatic removal stopped" in result.stderr and "latest signed Savecraft installer" in result.stderr
            assert "support" not in result.stderr.lower() and str(folder.parent).lower() not in result.stderr.lower()
            assert not list(folder.parent.glob("Savecraft-remove-*.exe"))
            assert not list(folder.parent.glob("Savecraft-removal-*.log"))
            before = list(installed())
            install("/i", "1.1.0", expected="blocked")
            assert healthy(prior_version) and linked() and credentials == env.read_bytes()
            assert before == list(installed())
            with winreg.OpenKey(winreg.HKEY_CURRENT_USER, REGISTRY_KEY, 0,
                                winreg.KEY_READ | winreg.KEY_SET_VALUE) as key:
                login, kind = winreg.QueryValueEx(key, "Savecraft Tray")
                try:
                    winreg.SetValueEx(key, "Savecraft Tray", 0, kind, "foreign")
                    assert subprocess.run([setup, "/qn"], timeout=120).returncode != 0
                    assert winreg.QueryValueEx(key, "Savecraft Tray")[0] == "foreign"
                    assert check_installed_marker(False) == original
                finally:
                    winreg.SetValueEx(key, "Savecraft Tray", 0, kind, login)
            # A pre-existing diagnostics path must never truncate a save.
            assert not log.exists()
            os.link(save, log)
        if args.interrupted:
            stock = [hashlib.sha256((folder / n).read_bytes()).digest() for n in ("savecraftd.exe", "savecraft-tray.exe")]
            interrupt_after_conversion(setup)
            assert check_installed_marker(True) == original
            assert env.read_bytes() == credentials
            assert stock == [hashlib.sha256((folder / n).read_bytes()).digest() for n in ("savecraftd.exe", "savecraft-tray.exe")]
        server.verify = 503
        server.linked = False
        install("/i", "1.1.0", interactive=args.interactive, running=upgraded_version)
        upgraded = check_installed_marker(True)
        assert upgraded != original
        if not args.interrupted:
            assert preserved.read_bytes() == newer.read_bytes()
        assert save.read_bytes() == b"synthetic save" and credentials == env.read_bytes()
        assert server.registrations == 1 and not server.unlink
        server.verify = 200
        server.linked = True
        # A newer daemon may still be connected after a tray-only upgrade.
        eventually(linked, timeout=120)
        if not args.interrupted:
            install("/repair", "1.1.0", running=upgraded_version)
            eventually(linked)
            assert check_installed_marker(True) == upgraded
            assert env.read_bytes() == credentials and preserved.read_bytes() == newer.read_bytes()
        server.refused_daemon = False
        old_tray, _ = installed()
        server.verify = 503
        server.linked = False
        install("/i", "1.2.0")
        assert check_installed_marker(True) != upgraded
        assert pending()
        assert env.read_bytes() == credentials and server.registrations == 1
        eventually(lambda: server.refused_daemon)
        offline = list(installed())
        assert not old_tray.is_running() and offline[0] != old_tray
        previous = server.connection
        server.verify = 200
        eventually(lambda: server.connection is not previous, timeout=120)
        assert pending()
        confirm()
        assert offline == list(installed()) and healthy("1.2.0")
        assert env.read_bytes() == credentials

    if args.interrupted or args.interactive:
        with unrelated_processes():
            test_cli_uninstall(shared_env=env)
        return

    # Each supported entry point must reject the *same* mismatched
    # installation before changing its registration, profile or images.
    stop_installed()
    product = check_installed_marker(True)
    tray_image = folder / "savecraft-tray.exe"
    saved = tray_image.rename(folder / "saved-tray.exe")
    current = Path("dist/1.2.0").resolve()
    try:
        tray_image.write_bytes(b"unrelated replacement")
        for command in ([current / "savecraft-setup.exe", "/qn"],
                        ["msiexec", "/fa", current / "savecraft.msi", "/qn", "/norestart"],
                        ["msiexec", "/x", product, "/qn", "/norestart"],
                        [daemon, "uninstall"]):
            assert subprocess.run(command, timeout=120).returncode != 0
            assert check_installed_marker(True) == product and env.read_bytes() == credentials
            assert tray_image.read_bytes() == b"unrelated replacement"
            assert not list(folder.parent.glob("Savecraft-remove-*.exe"))
            assert not processes("savecraftd.exe") and not processes("savecraft-tray.exe")
    finally:
        saved.replace(tray_image)
    _run_msiexec("/fa", str(current / "savecraft.msi"), "confirmed-repair")
    eventually(lambda: healthy("1.2.0") and linked())
    assert check_installed_marker(True) == product and env.read_bytes() == credentials

    # Exercise the actual HKCU commands concurrently, including duplicate login.
    stop_installed()
    # A global legacy marker from a different installation must allow login.
    with unrelated_legacy_mutex(), winreg.OpenKey(winreg.HKEY_CURRENT_USER, REGISTRY_KEY) as key:
        for attempt in range(2):
            for name, exe, suffix in (("Tray", "savecraft-tray.exe", ""),
                                      ("Daemon", "savecraftd.exe", " run")):
                cmd = winreg.QueryValueEx(key, "Savecraft " + name)[0]
                assert cmd.lower() == f'"{folder / exe}"{suffix}'.lower()
                subprocess.Popen(cmd)
        eventually(lambda: healthy("1.2.0") and linked())
    assert server.registrations == 1 and not server.unlink
    generation = api("boot")[1]["registrationId"]
    assert generation
    server.verify = 401
    install("/repair", "1.2.0", expected="setup failed")
    assert server.registrations == 2 and env.read_bytes() == credentials and not server.unlink

    # Retry the same repair with registration restored. Only a daemon using
    # the new token can receive a link confirmation from this point on.
    server.replace = True
    server.linked = False
    previous = server.connection
    install("/repair", "1.2.0")
    eventually(lambda: server.connection is not previous)
    show_code("JKL-012")
    replacement = env.read_bytes()
    assert NEW_UUID in replacement and NEW_TOKEN in replacement
    assert TOKEN not in replacement and UUID not in replacement
    assert b"FIXTURE_SETTING=preserve" in replacement
    current = api("boot")[1]["registrationId"]
    assert current and current != generation
    confirm()

    # Leave the tray alive. Its supervisor must start the replacement process
    # with the persisted registration, without another setup or login.
    tray, daemon = installed()
    previous = server.connection
    daemon.terminate()
    daemon.wait(timeout=10)
    eventually(lambda: server.connection is not previous and healthy("1.2.0") and linked())
    survivor, restarted = installed()
    assert survivor == tray and restarted != daemon and restarted.ppid() == tray.pid
    assert api("boot")[1]["registrationId"] == current and env.read_bytes() == replacement
    assert server.registrations == 3 and server.rejected == 2 and not server.unlink

    # This marked product owns the executables and login entries. Its mixed
    # profile includes unrelated settings and must remain byte-for-byte intact.
    with unrelated_processes():
        assert env.read_bytes() == replacement
        test_cli_uninstall(shared_env=env)
        code = ctypes.create_unicode_buffer(39)
        assert ctypes.windll.msi.MsiEnumRelatedProductsW(
            "{ABFD37BD-EE90-4422-8423-2ECCD3326A30}", 0, 0, code) == 259
        assert save.read_bytes() == b"synthetic save" and env.read_bytes() == replacement


def require_disposable(argv):
    parser = argparse.ArgumentParser(description=__doc__, allow_abbrev=False)
    parser.add_argument("--disposable", action="store_true",
                        help="confirm this is a fresh disposable Windows x64 VM")
    modes = parser.add_mutually_exclusive_group()
    modes.add_argument("--before-login", action="store_true",
                       help="arm test_msi_install.py --after-login after converted removal")
    modes.add_argument("--foreign", action="store_true")
    modes.add_argument("--interactive", action="store_true")
    modes.add_argument("--interrupted", action="store_true")
    modes.add_argument("--legacy", action="store_true", help="run the marked removal journey")
    args = parser.parse_args(argv)
    hosted = (os.getenv("GITHUB_ACTIONS") == "true" and
              os.getenv("RUNNER_ENVIRONMENT") == "github-hosted" and
              os.getenv("RUNNER_ARCH") == "X64")
    local_vm = (args.disposable and "GITHUB_ACTIONS" not in os.environ and
                os.getenv("PROCESSOR_ARCHITECTURE") == "AMD64")
    if not (__debug__ and sys.platform == "win32" and (hosted or local_vm)):
        parser.error("requires disposable Windows x64 with assertions enabled "
                     "(GitHub-hosted or explicit --disposable)")
    return args


def main():
    args = require_disposable(sys.argv[1:])
    check_process_scope()
    folder = Path(os.environ["LOCALAPPDATA"], "Savecraft")
    env = Path(os.environ["APPDATA"], "Savecraft", "env")
    assert not any(k.startswith("SAVECRAFT_") for k in os.environ)
    assert not folder.exists() and not env.parent.exists()
    if args.legacy:
        import test_msi_install
        with unrelated_processes():
            test_msi_install.main([])
        return
    from websockets.sync.server import serve

    if args.before_login:
        from test_msi_install import login_identity
        receipt = folder.parent / "Savecraft-msi-login.json"
        assert not receipt.exists()
        before = login_identity()
    env.parent.mkdir()
    port = f"SAVECRAFT_STATUS_PORT={PORT}\n"
    env.write_text(f"{port}SAVECRAFT_DEV=1\nSAVECRAFT_SERVER_URL={ORIGIN}\n"
                   f"SAVECRAFT_INSTALL_URL={ORIGIN}\nFIXTURE_SETTING=preserve\n")
    # Positive control for the no-unlink assertion below.
    control = Fixture()
    control.observe(gzip.compress(field(103, b"")))
    assert control.unlink
    fixture = Fixture()
    with serve(fixture.handle, HOST, 39183, process_request=fixture.request) as server:
        threading.Thread(target=server.serve_forever, daemon=True).start()
        journey(fixture, env, folder, args)
    if args.before_login:
        with receipt.open("x", encoding="utf-8") as stream:
            json.dump(before, stream)
        print("PENDING: sign out and back in, then run test_msi_install.py --after-login")


if __name__ == "__main__":
    main()
