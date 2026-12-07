from pathlib import Path
import tempfile
import unittest
from unittest.mock import patch

import install


class ReleaseTransitionTests(unittest.TestCase):
    def setUp(self):
        temporary = tempfile.TemporaryDirectory()
        self.addCleanup(temporary.cleanup)
        self.base = Path(temporary.name).resolve()
        self.old = self.release("a" * 40)
        self.new = self.release("b" * 40)
        self.prior = self.release("c" * 40)
        self.session = self.base / "device-session"
        self.database = self.base / "message-history"
        self.session.write_bytes(b"synthetic session")
        self.database.write_bytes(b"synthetic existing history")
        for variable, value in (
            ("BASE", self.base), ("SYSTEM_UNITS", self.base / "units"),
        ):
            mock = patch.object(install, variable, value)
            mock.start()
            self.addCleanup(mock.stop)
        self.units = patch.object(install, "stage_units").start()
        self.restart = patch.object(install, "restart").start()
        patch.object(install, "is_active", side_effect=lambda unit: "audit" not in unit).start()
        patch.object(install, "has_unit", return_value=True).start()
        self.health = patch.object(install, "health_check").start()
        self.addCleanup(patch.stopall)
        install.set_link("current", self.old)
        install.set_link("previous", self.prior)

    def release(self, commit, state_format="1"):
        directory = self.base / "releases" / commit
        directory.mkdir(parents=True)
        (directory / "state-format").write_text(state_format)
        (directory / "commit").write_text(commit)
        return directory

    def assert_preserved(self):
        self.assertEqual(self.session.read_bytes(), b"synthetic session")
        self.assertEqual(self.database.read_bytes(), b"synthetic existing history")

    def test_update_and_rollback_keep_state_and_point_to_previous_version(self):
        self.assertEqual(install.get_link("current"), self.old)
        install.switch_release(self.new)
        self.assertEqual(install.get_link("current"), self.new)
        self.assertEqual(install.get_link("previous"), self.old)
        self.assert_preserved()
        install.switch_release(install.get_link("previous"))
        self.assertEqual(install.get_link("current"), self.old)
        self.assertEqual(install.get_link("previous"), self.new)
        self.assert_preserved()

    def test_failed_health_restores_the_previous_running_release(self):
        self.restart.side_effect = [RuntimeError("test failed health"), None]
        with self.assertRaisesRegex(RuntimeError, "test failed health"):
            install.switch_release(self.new)
        self.assertEqual(install.get_link("current"), self.old)
        self.assertEqual(install.get_link("previous"), self.prior)
        self.assertFalse((self.base / ".transition.json").exists())
        self.assert_preserved()

    def test_recovery_is_not_locked_by_a_degraded_external_session(self):
        self.restart.side_effect = [RuntimeError("test failed new health"), None]
        self.health.side_effect = RuntimeError("external account unavailable")
        with self.assertRaisesRegex(RuntimeError, "test failed new health"):
            install.switch_release(self.new)
        self.assertEqual(install.get_link("current"), self.old)
        self.assertEqual(install.get_link("previous"), self.prior)
        self.assertFalse((self.base / ".transition.json").exists())
        self.assert_preserved()

    def test_successful_switch_survives_interruption_when_only_journal_cleanup_remains(self):
        install.persist_transition(self.old, self.new, set(install.CHAINS[0]))
        install.set_link("current", self.new)
        install.set_link("previous", self.old)
        self.assertFalse(install.recover_transition())
        self.assertEqual(install.get_link("current"), self.new)
        self.assertEqual(install.get_link("previous"), self.old)
        self.restart.assert_not_called()

    def test_recovery_after_stop_between_switch_and_health(self):
        install.persist_transition(self.old, self.new, set(install.CHAINS[0]))
        install.set_link("current", self.new)
        install.recover_transition()
        self.assertEqual(install.get_link("current"), self.old)
        self.assertEqual(install.get_link("previous"), self.prior)
        self.assert_preserved()

    def test_incompatible_state_format_refuses_switch(self):
        (self.new / "state-format").write_text("2")
        with self.assertRaisesRegex(ValueError, "formats differ"):
            install.switch_release(self.new)
        self.assertEqual(install.get_link("current"), self.old)
        self.restart.assert_not_called()
        self.assert_preserved()
