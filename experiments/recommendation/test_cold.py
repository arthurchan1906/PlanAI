import unittest
from datetime import datetime

import cold


class ColdDefinitionTest(unittest.TestCase):
    def setUp(self):
        self.question = {"targets": {"decision-1"}}
        self.start = datetime(2026, 1, 10, 12, 0, 0)

    def _window(self, cross, history):
        return dict(start=self.start, cross=cross, history=history)

    def test_cross_hot_is_also_strict_hot(self):
        w = self._window(
            {"decision-1": "2026-01-09T12:00:00"},
            {"decision-1": "2026-01-09T12:00:00"},
        )
        self.assertTrue(cold.is_hot(self.question, w))
        self.assertTrue(cold.is_strict_hot(self.question, w))
        self.assertFalse(cold.is_warm(self.question, w))

    def test_same_session_only_is_warm_not_cold(self):
        w = self._window(
            {},
            {"decision-1": "2026-01-09T12:00:00"},
        )
        self.assertFalse(cold.is_hot(self.question, w))
        self.assertTrue(cold.is_strict_hot(self.question, w))
        self.assertTrue(cold.is_warm(self.question, w))

    def test_older_than_seven_days_is_strict_cold(self):
        w = self._window(
            {"decision-1": "2026-01-01T12:00:00"},
            {"decision-1": "2026-01-01T12:00:00"},
        )
        self.assertFalse(cold.is_hot(self.question, w))
        self.assertFalse(cold.is_strict_hot(self.question, w))
        self.assertFalse(cold.is_warm(self.question, w))


if __name__ == "__main__":
    unittest.main()
