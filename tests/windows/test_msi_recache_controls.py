"""Portable checks for the native recache evidence."""
import os
import unittest
from unittest.mock import patch

import test_msi_recache as recache


class RecacheControls(unittest.TestCase):
    def test_no_local_or_self_hosted_install(self):
        for env in ({}, {"GITHUB_ACTIONS": "true", "RUNNER_ENVIRONMENT": "self-hosted"}):
            with patch.dict(os.environ, env, clear=True), self.assertRaises(SystemExit):
                recache.main(["--disposable", "rollback-off"])

    def test_abort_requires_script_execution_in_order(self):
        register = "Executing op: ActionStart(Name=RegisterProduct)\n"
        abort = ("Executing op: CustomActionSchedule(Action=AbortRecache,ActionType=1058)\n"
                 "CustomAction AbortRecache returned actual error code 42\n")
        publish = "Executing op: ActionStart(Name=PublishFeatures)\n"
        recache.check_execution("commit", 0, register + publish)
        recache.check_execution("rollback-on", 1603, "Action start: PublishFeatures.\n" + register + abort + register)
        with self.assertRaises(AssertionError):
            recache.check_execution("commit", 0, register)
        for log in ("Action start: RegisterProduct.\n" + abort, abort + register,
                    register + publish + abort, register + abort.replace("42", "1")):
            with self.assertRaises(AssertionError):
                recache.check_execution("rollback-off", 1603, log)

    def test_only_whole_registrations_match_controls(self):
        old = recache.expected("old", False)
        new = recache.expected("new", True)
        recache.check_recovery("commit", new, "old", "new")
        recache.check_recovery("rollback-on", old, "old", "new")
        for data in (old, new):
            recache.check_recovery("rollback-off", data, "old", "new")
        for key in new:
            split = dict(new, **{key: old[key] if key != "Main" else recache.UNKNOWN})
            with self.subTest(key=key), self.assertRaises(AssertionError):
                recache.check_recovery("rollback-off", split, "old", "new")
