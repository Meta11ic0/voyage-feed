#!/usr/bin/env python3
"""R10采集量具的边界、误库拒绝与失败收尾已知答案。"""
import copy
from datetime import datetime
import json
from pathlib import Path
import tempfile
import unittest
from unittest.mock import patch

import r10_collect_capacity as tool
from r10_capacity import estimate


def config_from_environment(env):
    return {"name": "market-simulator-r10", "volumes": {"db-data": {"name": "market-simulator-r10_db-data"}}, "services": {"db": {"volumes": [{"type": "volume", "source": "db-data", "target": "/var/lib/postgresql/data"}]}, "market": {
        "image": env["VF_R10_CAPACITY_IMAGE"],
        "environment": {"DATABASE_URL": "postgres://voyage:redacted@db:5432/" + env["VF_R10_CAPACITY_DB"] + "?sslmode=disable",
                        "MARKET_ID": env["VF_R10_CAPACITY_MARKET"], "TICK_INTERVAL_MS": "10",
                        "EVENT_RETENTION_DAYS": "7",
                        "TRADE_PROBABILITY_BPS": env["VF_R10_CAPACITY_PROBABILITY"]},
        "volumes": [{"type": "bind", "source": env["VF_R10_CAPACITY_DATASET"], "target": "/app/data/capacity.json", "read_only": True}],
        "ports": [{"host_ip": "127.0.0.1", "published": "8790"}]}}}


class CollectionTests(unittest.TestCase):
    def test_complete_minute_boundaries(self):
        start, end, count = tool.complete_window("2026-12-12T00:00:00+00:00", 120)
        self.assertEqual(count, 2)
        self.assertEqual(start.isoformat(), "2026-12-12T00:00:00+00:00")
        self.assertEqual(end.isoformat(), "2026-12-12T00:02:00+00:00")
        self.assertEqual(tool.complete_window("2026-12-12T00:00:59+00:00", 61)[2], 1)
        self.assertEqual(tool.complete_window("2026-12-12T00:00:59+00:00", 1)[2], 0)
        with self.assertRaises(ValueError):
            tool.complete_window("2026-12-12T00:00:00", 60)
        for run_id in ("bad", "20260230_120000", "20261212_120000;drop"):
            with self.assertRaises(ValueError):
                tool.names(run_id, "dev")

    def fixture(self):
        env = {"database": "r10cap_20261212_120000_dev", "market_id": "r10-cap-20261212-120000-dev", "dataset_id": "test", "dataset_sha256": "f" * 64, "symbols": 12, "probability": 2000}
        sample = {**{key: env[key] for key in ("database", "market_id", "dataset_id", "dataset_sha256")},
                  "schema": "public", "model_version": "random-v2", "seed": "7", "symbols": 12, "trade_probability_bps": 2000,
                  "other_client_sessions": 0, "first_retained_seq": 1, "min_seq": 1, "max_seq": 100, "event_rows": 100, "last_event_seq": 100,
                  "clock_origin": "2026-12-12T00:00:00+00:00", "tick": 120, "complete_from": "2026-12-12T00:00:00+00:00", "complete_to": "2026-12-12T00:02:00+00:00",
                  "complete_minutes": 2, "complete_bar_rows": 24, "bar_rows": 24, "event_total_bytes": 30000, "bar_total_bytes": 4800}
        return env, sample

    def test_snapshot_identity_and_static_counts(self):
        env, sample = self.fixture()
        self.assertTrue(tool.validate_snapshot(sample, env))
        for key, bad in (("database", "voyage"), ("schema", "other"), ("other_client_sessions", 1),
                         ("symbols", 1500), ("event_rows", 99), ("min_seq", 2), ("complete_bar_rows", 25), ("complete_minutes", 1)):
            with self.subTest(key=key):
                broken = copy.deepcopy(sample);broken[key] = bad
                with self.assertRaises(ValueError):
                    tool.validate_snapshot(broken, env)
        sample.update(tick=1, complete_to=sample["complete_from"], complete_minutes=0, complete_bar_rows=0)
        self.assertFalse(tool.validate_snapshot(sample, env))

    def test_rate_is_measured_and_counters_bracket(self):
        def status(tick, mono):
            return {"body": json.dumps({"market_id": "test", "dataset_id": "data", "logical_tick": str(tick), "last_event_seq": str(tick * 2)}), "started_mono": mono - .01, "ended_mono": mono}
        before, after = status(100, 1), status(110, 2)
        ma = {"body": "market_tick_commit_seconds_count 100\n", "started_mono": .98, "ended_mono": .99}
        mb = {"body": "market_tick_commit_seconds_count 110\n", "started_mono": 2, "ended_mono": 2.01}
        rate = tool.sample_rate(before, after, ma, mb)
        self.assertEqual(rate["ticks_per_second"], 10)
        self.assertEqual(rate["tick_delta"], 10)
        self.assertEqual(rate["commit_count_delta"], 10)
        for body in ("market_tick_commit_seconds_count 10\n", "market_tick_commit_seconds_count 1000\n", ""):
            with self.assertRaises(ValueError):
                tool.sample_rate(before, after, ma, {**mb, "body": body})

    def test_markdown_known_cells_and_missing_values(self):
        fixture = {"available_disk_bytes": 2**40, "environments": [{"name": "已知样本", "symbols": 10, "trade_probability_bps": 200,
                   "tick_interval_ms": 1000, "observed": {"source": "只用于自检", "event_rows": 1000, "event_total_bytes": 300000,
                   "bar_rows": 100, "bar_total_bytes": 20000, "complete_minutes": 10, "complete_bar_rows": 50, "ticks_per_second": 2}}]}
        result = estimate(fixture)
        rows = [line for line in tool.capacity_markdown(result).splitlines() if line.startswith("| 1 |")]
        # 独立已知答案：一日7200根*200B、17281条*300B、墙钟1日/0.5日。
        expected = f"| 1 | {1440000 / 2**30:.4f} | {5184300 / 2**30:.4f} | {6624300 / 2**30:.4f} | {6624300 / 2**40 * 100:.4f}% | 1.0000 | 0.5000 |"
        self.assertEqual(rows, [expected])
        fixture["environments"][0].pop("observed")
        self.assertIn("| 365 | 待测 | 待测 | 待测 | 待测 | 365.0000 | 待测 |", tool.capacity_markdown(estimate(fixture)))

    def test_config_rejects_wrong_database_image_and_mount(self):
        env = {"database": "r10cap_20261212_120000_dev", "market_id": "r10-cap-20261212-120000-dev", "dataset_path": "/test/data.json", "probability": 2000}
        process_env = {"VF_R10_CAPACITY_DB": env["database"], "VF_R10_CAPACITY_MARKET": env["market_id"], "VF_R10_CAPACITY_IMAGE": "sha256:" + "1" * 64, "VF_R10_CAPACITY_DATASET": env["dataset_path"], "VF_R10_CAPACITY_PROBABILITY": "2000"}
        config = config_from_environment(process_env)
        tool.check_config(config, env, process_env["VF_R10_CAPACITY_IMAGE"])
        for key in ("database", "image", "mount", "retention", "volume"):
            bad = copy.deepcopy(config)
            if key == "database":bad["services"]["market"]["environment"]["DATABASE_URL"] = "postgres://voyage:redacted@db:5432/voyage"
            if key == "image":bad["services"]["market"]["image"] = "mutable-tag"
            if key == "mount":bad["services"]["market"]["volumes"][0]["read_only"] = False
            if key == "retention":bad["services"]["market"]["environment"]["EVENT_RETENTION_DAYS"] = "1"
            if key == "volume":bad["volumes"]["db-data"]["name"] = "voyage-feed-v2_db-data"
            with self.assertRaises(ValueError):tool.check_config(bad, env, process_env["VF_R10_CAPACITY_IMAGE"])

    def fake_runner(self, existing=False, fail_start=False, running=False, fail_logs=False, wrong_volume=False):
        calls = []
        class Fake:
            def __init__(self, output):self.output = output
            def command(self, label, args, **kw):
                calls.append(label)
                if label == "running-project":return 0, "already-running" if running else ""
                if label == "image-id":return 0, "sha256:" + "1" * 64
                if label == "volume-before-list":return 0, "market-simulator-r10_db-data" if wrong_volume else ""
                if label == "volume-before-labels":return 0, '{"com.docker.compose.project":"other-project"}'
                if label.endswith("-config"):return 0, json.dumps(config_from_environment(kw["env"]))
                if label == "volume-labels":return 0, '{"com.docker.compose.project":"market-simulator-r10"}'
                if label.endswith("-up") and label != "db-up" and fail_start:raise ValueError("synthetic partial startup failure")
                if label == "final-logs" and fail_logs:raise ValueError("synthetic logs timeout")
                return 0, ""
            def psql(self, label, database, sql, variables=None, **kw):
                calls.append(label)
                if label.startswith("old-voyage-"):return 0, '[{"market_id":"one-piece-r10","tick":2415,"seq":72029,"first":1}]'
                if label.endswith("-exists"):return 0, "t" if existing else "f"
                raise AssertionError("unexpected psql " + label)
        return Fake, calls

    def test_existing_database_is_not_created_or_dropped(self):
        fake, calls = self.fake_runner(existing=True)
        with tempfile.TemporaryDirectory() as directory, patch.object(tool, "Runner", fake):
            output = Path(directory) / "evidence"
            with self.assertRaisesRegex(ValueError, "已存在"):
                tool.collect("20261212_120000", output, 30)
            summary = json.loads((output / "run-result.json").read_text())
            self.assertFalse(summary["success"])
            self.assertTrue(summary["old_voyage_unchanged"])
            self.assertIn("final-down", calls)
            self.assertFalse(any("createdb" in call or "drop" in call for call in calls))

    def test_partial_start_failure_stops_remaining_stages_and_cleans_up(self):
        fake, calls = self.fake_runner(fail_start=True)
        with tempfile.TemporaryDirectory() as directory, patch.object(tool, "Runner", fake):
            output = Path(directory) / "evidence"
            with self.assertRaisesRegex(ValueError, "partial startup"):
                tool.collect("20261212_120000", output, 30)
            self.assertIn("dev-createdb", calls)
            self.assertNotIn("full-createdb", calls)
            self.assertIn("final-stop", calls)
            self.assertIn("final-down", calls)
            self.assertFalse(json.loads((output / "run-result.json").read_text())["success"])

    def test_already_running_project_is_not_stopped(self):
        fake, calls = self.fake_runner(running=True)
        with tempfile.TemporaryDirectory() as directory, patch.object(tool, "Runner", fake):
            output = Path(directory) / "evidence"
            with self.assertRaisesRegex(ValueError, "运行中"):
                tool.collect("20261212_120000", output, 30)
            self.assertNotIn("final-stop", calls)
            self.assertNotIn("final-down", calls)

    def test_log_failure_still_attempts_down_and_all_resource_checks(self):
        fake, calls = self.fake_runner(existing=True, fail_logs=True)
        with tempfile.TemporaryDirectory() as directory, patch.object(tool, "Runner", fake):
            output = Path(directory) / "evidence"
            with self.assertRaisesRegex(ValueError, "已存在"):
                tool.collect("20261212_120000", output, 30)
            self.assertIn("final-down", calls)
            self.assertIn("retained-volume", calls)
            self.assertIn("after-down", calls)
            self.assertIn("synthetic logs timeout", json.loads((output / "run-result.json").read_text())["cleanup_errors"])

    def test_wrong_volume_is_rejected_before_start_or_cleanup(self):
        fake, calls = self.fake_runner(wrong_volume=True)
        with tempfile.TemporaryDirectory() as directory, patch.object(tool, "Runner", fake):
            with self.assertRaisesRegex(ValueError, "启动前卷归属"):
                tool.collect("20261212_120000", Path(directory) / "evidence", 30)
            self.assertNotIn("db-up", calls)
            self.assertNotIn("final-down", calls)


if __name__ == "__main__":
    unittest.main()
