#!/usr/bin/env python3
"""容量量具已知答案，不把样例字节当实测。"""
import copy
import unittest
from r10_capacity import estimate


class CapacityTests(unittest.TestCase):
    def fixture(self):
        return {"available_disk_bytes": 10**12, "environments": [{"name": "自检样例", "symbols": 10,
                "trade_probability_bps": 200, "tick_interval_ms": 1000,
                "observed": {"source": "仅测试合成值", "event_rows": 1000, "event_total_bytes": 300000,
                             "bar_rows": 100, "bar_total_bytes": 20000, "complete_minutes": 10,
                             "complete_bar_rows": 50, "ticks_per_second": 2}}]}

    def test_known_capacity_and_retention(self):
        rows = estimate(self.fixture())["environments"][0]["rows"]
        self.assertEqual(rows[0]["projected_bar_bytes"], 10 * 1440 * .5 * 200)
        self.assertEqual(rows[0]["projected_event_bytes"], (10 * .02 * 86400 + 1) * 300)
        self.assertEqual(rows[1]["projected_event_bytes"], rows[-1]["projected_event_bytes"])
        self.assertEqual(rows[-1]["projected_bar_bytes"], rows[0]["projected_bar_bytes"] * 365)
        self.assertEqual(rows[0]["observed_rate_wall_seconds"], 43200)
        self.assertEqual(rows[0]["configured_ideal_wall_seconds"], 86400)

    def test_no_observation_is_not_measured(self):
        data = self.fixture()
        del data["environments"][0]["observed"]
        data["environments"].append({"name": "开发", "symbols": 12, "trade_probability_bps": 2000, "tick_interval_ms": 1000})
        envs = estimate(data)["environments"]
        self.assertIsNone(envs[0]["rows"][0]["projected_total_bytes"])
        self.assertAlmostEqual(envs[0]["theoretical_fill_ratio"], 1 - .98**60)
        self.assertAlmostEqual(envs[1]["theoretical_fill_ratio"], 1 - .8**60)
        self.assertGreater(envs[1]["theoretical_fill_ratio"], envs[0]["theoretical_fill_ratio"])

    def test_invalid_observation_is_rejected(self):
        for key, value in [("source", ""), ("event_rows", 0), ("bar_rows", -1),
                           ("event_total_bytes", float("nan")), ("complete_minutes", 0),
                           ("complete_bar_rows", 101), ("ticks_per_second", True),
                           ("event_rows", 1.5), ("complete_minutes", 1.5),
                           ("event_total_bytes", 10**1000)]:
            with self.subTest(key=key):
                data = copy.deepcopy(self.fixture())
                data["environments"][0]["observed"][key] = value
                with self.assertRaises(ValueError):
                    estimate(data)
        data = self.fixture()
        del data["environments"][0]["observed"]["complete_minutes"]
        with self.assertRaises(KeyError):
            estimate(data)
        data = self.fixture()
        data["environments"][0]["tick_interval_ms"] = 9
        with self.assertRaises(ValueError):
            estimate(data)
        data = self.fixture()
        data["environments"][0]["observed"]["bar_rows"] = 40
        with self.assertRaises(ValueError):
            estimate(data)
        for data in ([], {"available_disk_bytes": 1, "environments": [None]}):
            with self.assertRaises(ValueError):
                estimate(data)


if __name__ == "__main__":
    unittest.main()
