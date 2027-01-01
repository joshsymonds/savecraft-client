"""Portable regression tests for the Windows MSI test harness."""

import hashlib
import json
import os
import subprocess
import sys
import test_msi_setup as setup
import tempfile
import unittest
import xml.etree.ElementTree as ET
from contextlib import nullcontext
from http.client import HTTPConnection
from io import StringIO
from pathlib import Path
from threading import Event
from unittest.mock import patch
from urllib.parse import urlsplit

if sys.platform == "win32":
    import test_msi_install as msi
else:
    with patch.dict(sys.modules, winreg=object()):
        import test_msi_install as msi


SHARED_REGISTRATION = (b"SAVECRAFT_AUTH_TOKEN=fixture-secret\nSAVECRAFT_SOURCE_UUID=fixture-id\n"
                       b"SAVECRAFT_SERVER_URL=http://127.0.0.1:1\nFIXTURE_SETTING=preserve\n")

LEGACY_REGISTRATION = (b"SAVECRAFT_SERVER_URL=http://127.0.0.1:1\r\n"
                       b"SAVECRAFT_INSTALL_URL=http://127.0.0.1:1\r\n"
                       b"SAVECRAFT_AUTH_TOKEN=fixture-secret\r\n"
                       b"SAVECRAFT_SOURCE_UUID=fixture-id\r\n"
                       b"SAVECRAFT_DEV=1\r\n")
GENERATION = b"SAVECRAFT_REGISTRATION_ID=ABCDEFGHIJKLMNOPQRSTUVWXYZ\n"
MIGRATED_REGISTRATION = (b"# Daemon configuration\n\n"
                         b"SAVECRAFT_AUTH_TOKEN=fixture-secret\n"
                         b"SAVECRAFT_DEV=1\n"
                         b"SAVECRAFT_INSTALL_URL=http://127.0.0.1:1\n"
                         + GENERATION +
                         b"SAVECRAFT_SERVER_URL=http://127.0.0.1:1\n"
                         b"SAVECRAFT_SOURCE_UUID=fixture-id\n")


class FixtureTests(unittest.TestCase):
    def test_msi_action_survives_property_dump(self):
        log = ("Action ended 13:15:20: RequireScopedRemoval. Return value 1.\n"
               "CustomAction VerifySavecraftStartup returned actual error code 1 (note)\n"
               "Action ended 13:15:24: VerifySavecraftStartup. Return value 3.\n"
               + "Property(S): UserName = private\n" * 150
               + "MSI (s): MainEngineThread is returning 1603")
        self.assertEqual(msi.msi_actions(log), [
            "Action ended 13:15:20: RequireScopedRemoval. Return value 1",
            "CustomAction VerifySavecraftStartup returned actual error code 1",
            "Action ended 13:15:24: VerifySavecraftStartup. Return value 3",
            "MainEngineThread is returning 1603",
        ])

    def test_still_registered_is_not_a_successful_removal(self):
        with patch.object(msi, "ctypes") as api:
            for result in (0, 5, 259):
                api.windll.msi.MsiEnumRelatedProductsW.return_value = result
                if result == 259:
                    msi.check_unregistered()
                else:
                    with self.assertRaises(AssertionError):
                        msi.check_unregistered()

    def test_setup_probes_bind_the_daemon_to_the_disposable_login(self):
        sid = "S-1-5-21-111-222-333-1001"
        profile = hashlib.sha256((sid + "\0savecraft").encode()).hexdigest()
        self.addCleanup(setup.profile_id.cache_clear)
        with (patch.object(subprocess, "check_output", return_value=f'"test, user","{sid}"\r\n'),
              patch.object(setup.http.client, "HTTPConnection") as http):
            connection = http.return_value
            response = connection.getresponse.return_value
            response.getheader.return_value = profile
            response.status, response.read.return_value = 200, b"{}"
            self.assertEqual(setup.api("boot"), (200, {}))
            connection.request.assert_called_once_with(
                "GET", "/boot", headers={"X-Savecraft-Profile": profile})
            response.getheader.return_value = "different"
            with self.assertRaisesRegex(AssertionError, "wrong daemon profile"):
                setup.api("link")

    def test_installed_app_uses_tray_icon(self):
        root = Path(__file__).resolve().parents[2]
        package = ET.parse(root / "install/windows/savecraft.wxs")
        key = package.find(".//{*}Property[@Id='ARPPRODUCTICON']").get("Value")
        icon = package.find(f".//{{*}}Icon[@Id='{key}']")
        self.assertEqual(icon.get("SourceFile"), "cmd/savecraft-tray/assets/icon.ico")
        data = (root / icon.get("SourceFile")).read_bytes()
        self.assertEqual(data[:4], b"\x00\x00\x01\x00")
        sizes = {data[6 + 16 * i] or 256 for i in range(int.from_bytes(data[4:6], "little"))}
        self.assertTrue({16, 20, 24, 32, 48, 256} <= sizes)

    def test_upgrade_scope(self):
        setup.check_process_scope()

    def test_marked_rejections_check_each_entry_before_continuing(self):
        calls = []
        checks = []

        def run(command, **kwargs):
            calls.append(command[:3])
            if command[0] == "msiexec":
                log = "Action ended: RequireScopedRemoval. Return value 3."
                command[-1].write_bytes(log.encode("utf-16-le"))
            if command[0] == "savecraftd.exe":
                return subprocess.CompletedProcess(command, 1, "", "Local removal incomplete.")
            return subprocess.CompletedProcess(command, 1603)

        with patch.object(subprocess, "run", side_effect=run):
            setup.check_rejections("new-setup.exe", "installed.msi", "{product}", "savecraftd.exe",
                                   lambda: checks.append(len(calls)))
        self.assertEqual(calls, [["new-setup.exe", "/qn"], ["msiexec", "/fa", "installed.msi"],
                                 ["msiexec", "/x", "{product}"], ["savecraftd.exe", "uninstall"]])
        self.assertEqual(checks, [1, 2, 3, 4])

    def test_forced_repair_requires_guard_failure(self):
        for code, log in ((0, "RequireScopedRemoval. Return value 3"),
                          (1603, "InstallFiles. Return value 3"),
                          (1603, "RequireScopedRemoval. Return value 1")):
            def run(command, **kwargs):
                command[-1].write_text(log)
                return subprocess.CompletedProcess(command, code)

            with (self.subTest(code=code, log=log), patch.object(subprocess, "run", side_effect=run),
                  self.assertRaises(AssertionError)):
                setup.blocked_msi("/fa", "installed.msi")

    def test_predecessor_requires_disposable_host_before_profile_writes(self):
        with tempfile.TemporaryDirectory() as tmp:
            profile = {"APPDATA": tmp, "LOCALAPPDATA": tmp, "PROCESSOR_ARCHITECTURE": "AMD64"}
            with (patch.dict(os.environ, profile, clear=True),
                  patch.object(sys, "platform", "win32"),
                  patch.object(sys, "argv", ["test_msi_setup.py", "--interrupted"]),
                  patch.object(sys, "stderr"), self.assertRaises(SystemExit)):
                setup.main()
            self.assertFalse(Path(tmp, "Savecraft").exists())
            with patch.dict(os.environ, profile, clear=True), patch.object(sys, "platform", "win32"):
                self.assertTrue(setup.require_disposable(["--disposable", "--before-login"]).before_login)

    def test_report_location_hides_profile(self):
        with tempfile.TemporaryDirectory() as tmp, patch.dict(os.environ, LOCALAPPDATA=tmp):
            name = "Savecraft-removal-123.log"
            prefix = "Removal pending. Final status: "
            relative = "%LOCALAPPDATA%\\"
            self.assertEqual(msi.removal_report(prefix + relative + name + "\n"), Path(tmp, name))
            for path in (str(Path(tmp, name)), relative + "..\\" + name, relative + "other.log"):
                with self.assertRaises(AssertionError):
                    msi.removal_report(prefix + path)

    def test_legacy_migration_rejects_other_profile_changes(self):
        with tempfile.TemporaryDirectory() as tmp:
            config = Path(tmp, "env")
            for before, after in (
                (GENERATION, b""),
                (GENERATION, b"SAVECRAFT_REGISTRATION_ID=\n"),
                (GENERATION, GENERATION.replace(b"ABC", b"abc")),
                (GENERATION, GENERATION.replace(b"ABC", b"AB")),
                (GENERATION, GENERATION * 2),
                (b"fixture-secret", b"replacement"),
                (b"fixture-id", b"other-source"),
                (b"SERVER_URL=http", b"SERVER_URL=https"),
                (b"INSTALL_URL=http", b"INSTALL_URL=https"),
                (b"SAVECRAFT_DEV=1\n", b""),
                (b"SAVECRAFT_DEV=1\n", b"SAVECRAFT_DEV=1\nSAVECRAFT_DEV=1\n"),
                (b"SAVECRAFT_DEV=1\n", b"SAVECRAFT_DEV=1\nSAVECRAFT_EXTRA=1\n"),
                (b"# Daemon configuration", b"# unexpected header"),
                (b"\n", b"\r\n"),
            ):
                with self.subTest(before=before, after=after), self.assertRaises(AssertionError):
                    config.write_bytes(MIGRATED_REGISTRATION.replace(before, after))
                    msi.check_registration_migration(config, LEGACY_REGISTRATION)

    def test_reinstall_requires_isolated_profile_and_stopped_processes(self):
        for case in ("missing", "changed", "changed_on_install", "unmigrated", "running", "rotated", "clean"):
            with self.subTest(case=case), tempfile.TemporaryDirectory() as tmp:
                config = Path(tmp, "Savecraft", "env")
                verified = Event()
                installs = []

                def source(path):
                    path.write_bytes(LEGACY_REGISTRATION)
                    return nullcontext(verified)

                def install(path):
                    installs.append(path)
                    if case == "changed_on_install":
                        config.write_bytes(b"other settings")
                    elif len(installs) == 1 and case != "unmigrated":
                        config.write_bytes(MIGRATED_REGISTRATION)
                    elif len(installs) == 2 and case == "rotated":
                        config.write_bytes(MIGRATED_REGISTRATION.replace(b"ABC", b"234"))
                    verified.set()

                def uninstall(_path):
                    if case == "missing":
                        config.unlink()
                    elif case == "changed":
                        config.write_bytes(b"other settings")

                def processes():
                    return [{"ExecutablePath": msi.DAEMON_PATH}] if case == "running" else []

                def passed():
                    """Simulate successful native file, registry and version checks."""

                native = {name: passed for name in vars(msi) if name.startswith("test_")}
                native["test_cli_uninstall"] = lambda: config.unlink(missing_ok=True)
                with (
                    patch.dict(os.environ, {"APPDATA": tmp, "LOCALAPPDATA": tmp}, clear=True),
                    patch.object(sys, "argv", ["wrapper", "--legacy"]),
                    patch.multiple(
                        msi, **native, INSTALL_DIR=str(Path(tmp, "local", "Savecraft")),
                        find_msi=lambda: "fixture.msi", registered_source=source,
                        msi_install=install, msi_uninstall=uninstall, installed_processes=processes,
                        wait_for_live_pair=passed, check_unregistered=passed,
                    ),
                ):
                    if case == "clean":
                        msi.main([])
                        self.assertEqual(installs, ["fixture.msi", "fixture.msi"])
                        self.assertFalse(config.exists())
                    else:
                        with self.assertRaises(AssertionError):
                            msi.main([])
                        self.assertEqual(installs, ["fixture.msi"] * (2 if case == "rotated" else 1))

    def test_only_fixture_token_verifies(self):
        with tempfile.TemporaryDirectory() as tmp:
            config = Path(tmp) / "env"
            with msi.registered_source(config) as verified:
                settings = dict(line.split("=", 1) for line in config.read_text().splitlines())
                self.assertNotIn("SAVECRAFT_REGISTRATION_ID", settings)
                url = urlsplit(settings["SAVECRAFT_SERVER_URL"])
                self.assertEqual(url.hostname, "127.0.0.1")
                self.assertEqual(settings["SAVECRAFT_INSTALL_URL"], url.geturl())
                self.assertEqual(settings["SAVECRAFT_DEV"], "1")
                client = HTTPConnection(url.hostname, url.port, timeout=3)
                self.addCleanup(client.close)
                client.request("GET", "/api/v1/verify")
                self.assertEqual(client.getresponse().status, 503)
                self.assertFalse(verified.is_set())
                auth = "Bearer " + settings["SAVECRAFT_AUTH_TOKEN"]
                wrong_auth = auth[:-1] + ("1" if auth.endswith("0") else "0")
                client.request("GET", "/api/v1/verify", headers={"Authorization": wrong_auth})
                self.assertEqual(client.getresponse().status, 503)
                self.assertFalse(verified.is_set())
                client.request("GET", "/api/v1/verify", headers={"Authorization": auth})
                self.assertEqual(client.getresponse().status, 200)
                self.assertTrue(verified.is_set())

    def test_requires_installed_run_and_tray(self):
        daemon = dict(ExecutablePath=msi.DAEMON_PATH, CommandLine=f'"{msi.DAEMON_PATH}" run')
        tray = dict(ExecutablePath=msi.TRAY_PATH, CommandLine=f'"{msi.TRAY_PATH}"')
        setup = dict(daemon, CommandLine=f'"{msi.DAEMON_PATH}" setup')
        other = dict(tray, ExecutablePath="elsewhere/savecraft-tray.exe")
        for rows in ([], [daemon], [tray], [setup, tray], [daemon, other], [daemon, tray, setup]):
            self.assertFalse(msi.live_pair(rows))
        self.assertTrue(msi.live_pair([daemon, tray]))

    def test_pair_samples_share_process_and_stop_when_ready(self):
        daemon = dict(ExecutablePath=msi.DAEMON_PATH, CommandLine="savecraftd.exe run", Owned=True)
        tray = dict(ExecutablePath=msi.TRAY_PATH, Owned=True)
        pending = [[], [tray], [tray, daemon, dict(daemon, CommandLine="savecraftd.exe setup")]]
        for ready in (False, True):
            with self.subTest(ready=ready), patch.object(subprocess, "Popen") as start:
                child = start.return_value.__enter__.return_value
                samples = pending + ([[daemon, tray]] if ready else [])
                child.stdout = StringIO("".join(json.dumps(rows) + "\n" for rows in samples))
                child.poll.return_value = None
                if ready:
                    msi.wait_for_live_pair()
                else:
                    with self.assertRaisesRegex(AssertionError, "Incomplete process observation"):
                        msi.wait_for_live_pair()
                start.assert_called_once()
                child.kill.assert_called_once()

    def test_removal_entry_owns_clean_fixture(self):
        with tempfile.TemporaryDirectory() as tmp:
            profile = {"APPDATA": tmp, "LOCALAPPDATA": tmp, "GITHUB_ACTIONS": "true",
                       "RUNNER_ARCH": "X64", "RUNNER_ENVIRONMENT": "github-hosted"}
            with (patch.dict(os.environ, profile, clear=True),
                  patch.object(sys, "platform", "win32"),
                  patch.object(sys, "argv", ["test_msi_setup.py", "--legacy"]),
                  patch.dict(sys.modules, test_msi_install=msi),
                  patch.object(setup, "unrelated_processes", return_value=nullcontext()),
                  patch.object(msi, "main") as entry):
                setup.main()
                entry.assert_called_once_with([])
                self.assertFalse(Path(tmp, "Savecraft", "env").exists())

    def test_same_name_processes_elsewhere_do_not_count(self):
        installed = dict(ExecutablePath=msi.DAEMON_PATH, Owned=True)
        others = [dict(ExecutablePath="other/savecraftd.exe", Owned=owner) for owner in (False, True)]
        for rows, expected in [(others, []), (others + [installed], [installed])]:
            with patch.object(msi, "powershell", return_value=json.dumps(rows)):
                self.assertEqual(msi.installed_processes(), expected)

    def test_installed_process_requires_known_path_and_current_owner(self):
        for owner in (False, True):
            with self.assertRaisesRegex(AssertionError, "Cannot verify"):
                msi.filter_installed([dict(ExecutablePath=None, Owned=owner)])
        for path in (msi.DAEMON_PATH, msi.TRAY_PATH):
            for suffix in ("", ".next.exe"):
                with self.subTest(image=path+suffix), self.assertRaisesRegex(AssertionError, "different account"):
                    msi.filter_installed([dict(ExecutablePath=path+suffix, Owned=False)])

    def test_login_requires_same_account_new_logon(self):
        before = ["user", "logon1", 1]
        for current in (before, ["other", "logon2", 2], ["user", "logon2", 1], ["user", "logon1", 2]):
            with self.assertRaises(AssertionError):
                msi.require_new_login(before, current)
        msi.require_new_login(before, ["user", "logon2", 2])

    def test_staged_images_are_live(self):
        rows = [dict(ExecutablePath=path+".next.exe", Owned=True)
                for path in (msi.DAEMON_PATH, msi.TRAY_PATH)]
        with patch.object(msi, "powershell", return_value=json.dumps(rows)) as shell:
            self.assertEqual(msi.installed_processes(), rows)
            for row in rows:
                self.assertIn(os.path.basename(row["ExecutablePath"]), shell.call_args.args[0])

    def test_login_samples_share_process(self):
        for case in ("clean", "late tray", "early exit", "failure"):
            with self.subTest(case=case), tempfile.TemporaryDirectory() as tmp:
                marker = Path(tmp, "Savecraft-msi-login.json")
                marker.write_text(json.dumps(["user","logon1",1]))
                samples = ["[]"] * 15
                if case != "early exit":
                    samples.append(json.dumps([dict(ExecutablePath=msi.TRAY_PATH, Owned=True)])
                                   if case == "late tray" else "[]")
                with (patch.dict(os.environ, LOCALAPPDATA=tmp),
                      patch.object(msi, "login_identity", return_value=["user","logon2",2]),
                      patch.object(msi, "powershell", return_value="[]") as single,
                      patch.object(msi.time, "sleep"),
                      patch.object(msi.subprocess, "Popen") as start,
                      patch.object(msi, "test_uninstall_removes_daemon") as file_check,
                      patch.object(msi, "test_uninstall_removes_tray"),
                      patch.object(msi, "test_uninstall_removes_daemon_registry_key") as key_check,
                      patch.object(msi, "test_uninstall_removes_tray_registry_key")):
                    child = start.return_value.__enter__.return_value
                    child.stdout = StringIO("\n".join(samples)+"\n")
                    child.wait.return_value = int(case=="failure")
                    if case == "clean":
                        msi.main(["--after-login"])
                        self.assertFalse(marker.exists())
                        self.assertEqual(file_check.call_count, 16)
                        self.assertEqual(key_check.call_count, 16)
                    else:
                        with self.assertRaises(AssertionError):
                            msi.main(["--after-login"])
                        self.assertTrue(marker.exists())
                    single.assert_not_called()
                    start.assert_called_once()

    def test_shared_profile_msi_handoff_and_repeat(self):
        # Drive the report reader used after marked setup, without starting MSI.
        with tempfile.TemporaryDirectory() as tmp, patch.dict(os.environ, LOCALAPPDATA=tmp):
            profile = Path(tmp, "env")
            profile.write_bytes(SHARED_REGISTRATION)
            daemon = Path(tmp, "savecraftd.exe")
            daemon.write_bytes(b"fixture")
            report = Path(tmp, "Savecraft-removal-42.log")
            warnings = ("Shared configuration and local credentials remain. Review them before reinstalling.\n"
                        "Warning: remote removal unconfirmed.\n")
            pending = "Removal pending. Final status: %LOCALAPPDATA%\\" + report.name
            with (patch.object(msi, "DAEMON_PATH", str(daemon)),
                  patch.object(setup, "check_installed_marker"),
                  patch.object(msi, "wait_for_live_pair"),
                  patch.object(msi, "check_removed"),
                  patch.object(msi.time, "sleep", side_effect=AssertionError("Unrecognized final status")),
                  patch.object(msi.subprocess, "run") as run):
                run.side_effect = [subprocess.CompletedProcess([], 0, stdout=text) for text in
                                   (pending, "No registered MSI.\n" + warnings, pending)]
                report.write_text(warnings + "MSI removal confirmed.\n")
                msi.test_cli_uninstall(shared_env=profile)
                self.assertEqual(run.call_count, 2)
                self.assertFalse(report.exists())
                report.write_text(warnings + "Removal incomplete: temporary helper remains\n")
                with self.assertRaisesRegex(AssertionError, "incomplete removal"):
                    msi.test_cli_uninstall(shared_env=profile)

    def test_shared_profile_requires_preservation_and_accurate_status(self):
        registration = SHARED_REGISTRATION
        local = "Shared configuration and local credentials remain."
        offline = "Warning: remote removal unconfirmed."
        with tempfile.TemporaryDirectory() as tmp:
            path = Path(tmp, "env")
            for case, status in (
                ("ok", [local, offline]),
                ("missing warning", [offline]),
                ("missing remote", [local]),
                ("misleading", [local, offline, "Removal complete"]),
                ("leak", [local, offline, "fixture-secret"]),
                ("changed", [local, offline]),
            ):
                with self.subTest(case=case):
                    path.write_bytes(registration if case != "changed" else registration.replace(b"preserve", b"lost"))
                    if case == "ok":
                        msi.check_shared_profile(path, registration, status)
                    else:
                        with self.assertRaises(AssertionError):
                            msi.check_shared_profile(path, registration, status)
