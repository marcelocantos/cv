# Copyright 2026 The cv Authors
# SPDX-License-Identifier: Apache-2.0
"""Launchd transitions during the schema 10 upgrade. No real service or process."""

import importlib.util
import io
import unittest
from contextlib import redirect_stderr
from pathlib import Path
from unittest.mock import Mock, patch

spec = importlib.util.spec_from_file_location("upgrade", Path(__file__).with_name("upgrade-schema-10.py"))
upgrade = importlib.util.module_from_spec(spec)
spec.loader.exec_module(upgrade)


class LaunchTransition(unittest.TestCase):
    def setUp(self):
        self.now = 0
        self.clock = Mock(monotonic=lambda: self.now, sleep=self.advance)
        self.state = Mock()
        self.probe = Mock()
        for obj, name, fake in ((upgrade, "time", self.clock), (upgrade, "agent_state", self.state),
                                (upgrade.os, "kill", self.probe)):
            replacement = patch.object(obj, name, fake)
            replacement.start()
            self.addCleanup(replacement.stop)

    def advance(self, seconds):
        self.now += seconds

    def test_stop_waits_for_label_after_process_exit(self):
        self.state.side_effect = [42, 0, 0, None]
        self.probe.side_effect = [ProcessLookupError()]
        upgrade.wait_agent("daemon", 30, stopping=True, pid=42)
        self.assertEqual(self.state.call_count, 4)
        self.probe.assert_called_with(42, 0)

    def test_stop_waits_after_the_label_goes(self):
        self.state.return_value = None
        self.probe.side_effect = [None] * 12 + [ProcessLookupError()]
        upgrade.wait_agent("daemon", 30, stopping=True, pid=42)
        self.assertEqual(self.now, 3)

    def test_start_waits_for_daemon_but_accepts_idle_timer(self):
        self.state.side_effect = [None, 0, 42, 0]
        upgrade.wait_agent("daemon", 30, stopping=False)
        self.assertEqual(self.state.call_count, 3)
        upgrade.wait_agent("com.marcelocantos.cv-observe", 30, stopping=False)
        self.assertEqual(self.state.call_count, 4)

    def test_neither_direction_waits_forever(self):
        for stopping in (True, False):
            self.now = 0
            self.state.return_value = 0
            with redirect_stderr(io.StringIO()) as err, self.assertRaises(SystemExit):
                upgrade.wait_agent("daemon", 30, stopping=stopping)
            self.assertEqual(self.now, 30)
            self.assertIn("daemon: timed out after 30s", err.getvalue())


if __name__ == "__main__":
    unittest.main()
