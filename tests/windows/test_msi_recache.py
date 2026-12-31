"""Interrupt a small update on a fresh GitHub-hosted Windows runner."""
import ctypes
import hashlib
import json
import os
import re
import subprocess
import sys
from pathlib import Path

import test_msi_setup as setup

SOURCE = Path("dist/recache/savecraft.msi").resolve()
MODES = ("commit", "rollback-on", "rollback-off")
LOCAL = (0, 3)
UNKNOWN = (1606, -1)  # ERROR_UNKNOWN_FEATURE


def inspect(folder):
    # Use setup's own validation and New-Update, including the new PackageCode.
    result = subprocess.check_output(
        ["powershell.exe", "-NoProfile", "-NonInteractive", "-File", "internal/svcmgr/package.ps1"],
        env=dict(os.environ, SAVECRAFT_PACKAGE=str(SOURCE), SAVECRAFT_FOLDER=str(folder)), timeout=60)
    return json.loads(result)


def snapshot(product, phase):
    import winreg
    from test_msi_install import powershell

    def feature(name):
        state = ctypes.c_int(-1)
        code = ctypes.windll.msi.MsiQueryFeatureStateExW(product, None, 2, name, ctypes.byref(state))
        if code == 1606:
            return UNKNOWN
        return code, state.value if not code else None

    # Read each independently. A missing cache or stale PackageCode must not
    # prevent recording the feature states or attempting signed setup.
    data = json.loads(powershell(f"$product = '{product}'\n" + """
        $installer = New-Object -ComObject WindowsInstaller.Installer
        $result = @{PackageCode=$null; Summary9=$null; MarkerRow=$null}
        try { $result.PackageCode = $installer.ProductInfo($product, 'PackageCode') } catch {}
        try {
            $db = $installer.OpenDatabase($installer.ProductInfo($product, 'LocalPackage'), 0)
            $result.Summary9 = $db.SummaryInformation(0).Property(9)
            $view = $db.OpenView("SELECT ``Feature`` FROM ``Feature`` WHERE ``Feature``='SavecraftScopedRemovalV1'")
            $view.Execute()
            $result.MarkerRow = $null -ne $view.Fetch()
        } catch {}
        $result | ConvertTo-Json -Compress
    """))
    data.update(Main=feature("Main"), Marker=feature("SavecraftScopedRemovalV1"), ScopedRemoval=None)
    try:
        with winreg.OpenKey(winreg.HKEY_CURRENT_USER, r"Software\Savecraft") as key:
            data["ScopedRemoval"] = winreg.QueryValueEx(key, "ScopedRemoval")
    except FileNotFoundError:
        pass
    print(phase, product, json.dumps(data), flush=True)
    return data


def expected(package, marked):
    return dict(PackageCode=package, Summary9=package, MarkerRow=marked, Main=LOCAL,
                Marker=LOCAL if marked else UNKNOWN, ScopedRemoval=(1, 4) if marked else None)


def check_recovery(mode, recovered, old, new):
    restored, published = expected(old, False), expected(new, True)
    allowed = {"commit": [published], "rollback-on": [restored], "rollback-off": [restored, published]}
    assert recovered in allowed[mode], f"inconsistent registration after {mode}"


def check_execution(mode, result, log):
    # Immediate sequence messages describe script generation, even for actions
    # never executed. Look only at operations in the actual installation script.
    # Rollback can replay action names after the deferred action fails.
    failure = re.search(r"CustomAction AbortRecache returned actual error code 42\b", log)
    if failure:
        log = log[:failure.start()]
    actions = re.findall(r"Executing op: (?:ActionStart\(Name=(RegisterProduct|PublishFeatures)\b"
                         r"|CustomActionSchedule\(Action=(AbortRecache),)", log)
    executed = [standard or custom for standard, custom in actions]
    if mode == "commit":
        assert result == 0 and not failure and executed == ["RegisterProduct", "PublishFeatures"], executed
    else:
        assert result == 1603 and failure and executed == ["RegisterProduct", "AbortRecache"], executed
    return executed


def exercise(mode, folder, config, verified):
    from test_msi_install import _run_msiexec, wait_for_live_pair

    seed = Path("dist/first/savecraft.msi").resolve()
    credentials = config.read_bytes()
    _run_msiexec("/i", str(seed), "recache-seed")
    seed.unlink()
    wait_for_live_pair()
    assert verified.is_set() and config.read_bytes() == credentials
    product = setup.check_installed_marker(False)
    state = inspect(folder)
    assert state["Kind"] == "legacy" and state["Product"] == product
    assert state["Filename"] == "savecraft.msi" and state["Package"] != state["Next"]
    update = SOURCE.parent / "update" / "savecraft.msi"
    assert hashlib.sha256(update.read_bytes()).hexdigest().upper() == state["Digest"]
    assert snapshot(product, "seed") == expected(state["Package"], False)
    save = folder / "unrelated.save"
    save.write_bytes(b"synthetic save")
    images = [folder / name for name in ("savecraftd.exe", "savecraft-tray.exe")]
    stock = [hashlib.sha256(path.read_bytes()).digest() for path in images]
    trace = SOURCE.with_suffix(".log")
    command = ["msiexec.exe", "/i", update, "/norestart", "/qn", "/l*v", trace,
               "REINSTALL=Main", "REINSTALLMODE=vpmus",
               "ADDLOCAL=SavecraftScopedRemovalV1,RefreshDaemon,RefreshTray", "MSIRESTARTMANAGERCONTROL=Disable"]
    if mode != "commit":
        command.append("ABORTRECACHE=" + mode.removeprefix("rollback-"))
    if mode == "rollback-off":
        command.append("DISABLEROLLBACK=1")

    with setup.unrelated_processes():
        result = subprocess.run(command, timeout=300).returncode
        print(mode, "msiexec", result, "conversion PackageCode", state["Next"], flush=True)
        update.unlink()
        recovered = snapshot(product, "after msiexec")
        assert stock == [hashlib.sha256(path.read_bytes()).digest() for path in images]
        assert config.read_bytes() == credentials and save.read_bytes() == b"synthetic save"
        verified.clear()
        attempts = []
        for attempt in (1, 2):
            code = subprocess.run([SOURCE.with_name("savecraft-setup.exe"), "/quiet"], timeout=360).returncode
            print("signed setup attempt", attempt, "exit", code, flush=True)
            attempts.append(code)
            assert config.read_bytes() == credentials and save.read_bytes() == b"synthetic save"
            if code == 0:
                break
            snapshot(product, "after refusal")

    log = trace.read_bytes().replace(b"\0", b"").decode(errors="replace")
    print("MSI execution", check_execution(mode, result, log), flush=True)
    assert attempts == [0], f"signed setup failed after {mode}: {attempts}"
    current = setup.check_installed_marker(True)
    final = inspect(folder)
    assert current != product and final["Kind"] == "current" and final["Product"] == current
    assert snapshot(current, "upgraded") == expected(final["Package"], True)
    wait_for_live_pair()
    assert verified.is_set()
    check_recovery(mode, recovered, state["Package"], state["Next"])


def main(argv):
    if (len(argv) != 2 or argv[0] != "--disposable" or argv[1] not in MODES or
            os.getenv("GITHUB_ACTIONS") != "true" or os.getenv("RUNNER_ENVIRONMENT") != "github-hosted"):
        raise SystemExit("requires --disposable and a recache mode on hosted Windows")
    setup.require_disposable(argv[:1])
    setup.check_process_scope()
    from test_msi_install import powershell, registered_source

    folder = Path(os.environ["LOCALAPPDATA"], "Savecraft")
    config = Path(os.environ["APPDATA"], "Savecraft", "env")
    assert not any(key.startswith("SAVECRAFT_") for key in os.environ)
    assert not folder.exists() and not config.parent.exists()
    # The original seed can close processes by image name.
    assert powershell("@(Get-Process | Where-Object ProcessName -in 'savecraftd','savecraft-tray').Count") == "0"
    assert ctypes.windll.msi.MsiEnumRelatedProductsW(
        "{ABFD37BD-EE90-4422-8423-2ECCD3326A30}", 0, 0, ctypes.create_unicode_buffer(39)) == 259
    config.parent.mkdir()
    with registered_source(config) as verified:
        exercise(argv[1], folder, config, verified)


if __name__ == "__main__":
    main(sys.argv[1:])
