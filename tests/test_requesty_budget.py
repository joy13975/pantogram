import sys
import unittest
from datetime import date
from pathlib import Path

sys.path.insert(0, str(Path(__file__).resolve().parents[1]))
from requesty_budget import pace, used_share


class Budget(unittest.TestCase):
    def test_pace_counts_weekdays_up_to_the_month_edges(self):
        # October 2026 has 22 weekdays and starts on a Thursday; August 2026 starts on a Saturday.
        for day, today, friday in [
            (date(2026, 10, 1), 1 / 22, 2 / 22),
            (date(2026, 10, 10), 7 / 22, 7 / 22),
            (date(2026, 10, 11), 7 / 22, 12 / 22),
            (date(2026, 9, 30), 1.0, 1.0),
            (date(2026, 8, 1), 0.0, 0.0),
        ]:
            with self.subTest(day=day):
                self.assertEqual(pace(day), (today, friday))

    def test_no_budget_is_unlimited_only_for_an_ungrouped_key(self):
        self.assertIsNone(used_share({'budget': 0.0, 'grouped': False, 'spend': 5.0}))
        self.assertEqual(used_share({'budget': 0.0, 'grouped': True, 'spend': 0.0}), 0.0)


if __name__ == '__main__':
    unittest.main()
