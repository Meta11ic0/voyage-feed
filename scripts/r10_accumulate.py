#!/usr/bin/env python3
"""R10.3首段真实攒数：固定新库，独立运行上限，故障停机并保卷。"""
import argparse
from datetime import datetime
import hashlib
import fcntl
import json
import os
from pathlib import Path
import re
import signal
import sys
import time
import urllib.request
from zoneinfo import ZoneInfo

import r10_collect_capacity as lib

LONG = lib.CAPACITY + ["-f", str(lib.REPOSITORY / "compose.r10-long.yaml")]
GIB = 2**30
TARGET = 129600
RUNTIME_LOCK = lib.REPOSITORY / ".specstory/r10-long-runtime.lock"
SOURCE_PATHS = ["scripts/r10_accumulate.py", "scripts/r10_collect_capacity.py", "scripts/r10_capacity.py",
                "scripts/sql/r10_identity.sql", "scripts/sql/r10_identity_marker.sql", "scripts/sql/r10_capacity_snapshot.sql",
                "compose.r10.yaml", "compose.r10-capacity.yaml", "compose.r10-long.yaml", "data/scale.json",
                "scripts/r10_watchdog_selftest.py"]


def fingerprints():
    paths = SOURCE_PATHS + [str(path.relative_to(lib.REPOSITORY)) for path in sorted((lib.REPOSITORY / "store/migrations").glob("*.sql"))]
    return {name: hashlib.sha256((lib.REPOSITORY / name).read_bytes()).hexdigest() for name in paths}


def termination_requested(signum, frame):
    raise KeyboardInterrupt("监管收到终止信号：" + str(signum))


class RuntimeLock:
    def __init__(self):
        RUNTIME_LOCK.parent.mkdir(parents=True, exist_ok=True)
        self.stream = RUNTIME_LOCK.open("a")
        try:
            fcntl.flock(self.stream.fileno(), fcntl.LOCK_EX | fcntl.LOCK_NB)
        except BaseException:
            self.stream.close()
            raise ValueError("已有长任务监管或自检正在持有运行锁")

    def close(self):
        try:fcntl.flock(self.stream.fileno(), fcntl.LOCK_UN)
        finally:self.stream.close()


def atomic_json(path, value):
    temporary = path.with_suffix(path.suffix + ".tmp")
    try:
        with temporary.open("w", encoding="utf-8") as stream:
            json.dump(value, stream, ensure_ascii=False, indent=2, allow_nan=False)
            stream.flush()
            os.fsync(stream.fileno())
        os.replace(temporary, path)
        descriptor = os.open(path.parent, os.O_RDONLY | os.O_DIRECTORY)
        try:
            os.fsync(descriptor)
        finally:
            os.close(descriptor)
    finally:
        if temporary.exists():
            temporary.unlink()


class Journal:
    def __init__(self, path):
        self.stream = path.open("a", encoding="utf-8")
        self.last_sync = time.monotonic()

    def emit(self, value, durable=False):
        self.stream.write(json.dumps(value, ensure_ascii=False, allow_nan=False) + "\n")
        self.stream.flush()
        if durable or time.monotonic() - self.last_sync >= 60:
            os.fsync(self.stream.fileno())
            self.last_sync = time.monotonic()

    def close(self):
        try:
            self.stream.flush()
            os.fsync(self.stream.fileno())
        finally:
            self.stream.close()


class LongRunner(lib.Runner):
    def command(self, label, args, **kwargs):
        kwargs.setdefault("timeout", 5)
        return super().command(label, args, **kwargs)

    def combined(self, label, args, **kwargs):
        code, stdout = self.command(label, args, **kwargs)
        prefix = self.output / f"{self.sequence:03d}-{label}"
        return code, stdout + prefix.with_suffix(".stderr").read_text()


def http_sample(path, journal):
    value = {"started_epoch": time.time(), "started_mono": time.monotonic(), "path": path}
    try:
        with lib.HTTP.open("http://127.0.0.1:8790/" + path, timeout=2) as response:
            value.update(http=response.status, body=response.read().decode())
        lib.require(value["http"] == 200, "HTTP状态失败")
    except Exception as exc:
        value["error"] = str(exc)
        raise
    finally:
        value.update(ended_epoch=time.time(), ended_mono=time.monotonic())
        journal.emit({"event": "http", "response": value})
    return value


def metric_values(raw):
    values = {}
    for line in raw.splitlines():
        if line and not line.startswith("#"):
            key, value = line.rsplit(" ", 1)
            lib.require(key not in values, "重复指标：" + key)
            values[key] = float(value)
    for key in ("market_tick_commit_seconds_count", "market_tick_commit_seconds_sum", "market_db_errors_total", "market_stream_disconnects_total", "market_maintain_last_success_unix", "market_event_last_committed"):
        lib.require(key in values and lib.math.isfinite(values[key]) and values[key] >= 0, "指标缺失/非法：" + key)
    buckets = [(bound, values.get('market_tick_commit_seconds_bucket{le="' + label + '"}'))
               for bound, label in zip((.01, .025, .05, .1, .25, .5, 1, 2, float("inf")), ("0.01", "0.025", "0.05", "0.1", "0.25", "0.5", "1", "2", "+Inf"))]
    lib.require(all(value is not None and lib.math.isfinite(value) and value >= 0 for _, value in buckets), "直方图不完整")
    lib.require(all(value.is_integer() for _, value in buckets), "直方图计数不是整数")
    for key in ("market_tick_commit_seconds_count", "market_db_errors_total", "market_stream_disconnects_total", "market_maintain_last_success_unix", "market_event_last_committed"):
        lib.require(values[key].is_integer(), "计数/水位不是整数：" + key)
    lib.require(all(a[1] <= b[1] for a, b in zip(buckets, buckets[1:])) and buckets[-1][1] == values["market_tick_commit_seconds_count"], "直方图/count不一致")
    return values


def parse_fs(raw):
    fields = raw.strip().split()
    lib.require(len(fields) == 5, "FS采样格式无效")
    block, available, total = map(int, fields[:3])
    lib.require(block > 0 and 0 <= available <= total, "FS数值无效")
    return {"fsid": fields[3].lower(), "type": fields[4], "available_bytes": block * available, "total_bytes": block * total}


def budget_sample(runner, label):
    _, data = runner.command(label + "-pgdata-fs", lib.BASE + ["exec", "-T", "db", "stat", "-f", "-c", "%S %a %b %i %T", "/var/lib/postgresql/data"])
    _, evidence = runner.command(label + "-evidence-fs", ["stat", "-f", "-c", "%S %a %b %i %T", str(runner.output)])
    return {"epoch": time.time(), "pgdata": parse_fs(data), "evidence": parse_fs(evidence)}


def check_budget(initial, current):
    distinct = {}
    for name in ("pgdata", "evidence"):
        before, after = initial[name], current[name]
        lib.require(before["fsid"] == after["fsid"] and before["total_bytes"] == after["total_bytes"], "文件系统身份/容量改变")
        lib.require(after["available_bytes"] >= 40 * GIB, "文件系统余量低于40GiB")
        consumed = max(0, before["available_bytes"] - after["available_bytes"])
        distinct[after["fsid"]] = max(distinct.get(after["fsid"], 0), consumed)
    growth = sum(distinct.values())
    lib.require(growth <= 35 * GIB, "参与文件系统新增消耗超过35GiB（非本库独占量）")
    return growth


def check_point(point, previous, environment, identity, now_mono, last_advance_mono):
    status, metrics = json.loads(point["status"]["body"]), point["values"]
    for key in ("market_id", "dataset_id"):
        lib.require(status[key] == environment[key], "HTTP身份改变：" + key)
    lib.require(status["model_version"] == "random-v2" and status["state"] == "running", "模型或running状态不符")
    lib.require(int(status["first_retained_seq"]) == 1, "本段出现提前删除")
    lib.require(all(point["identity"][key] == identity[key] for key in ("id", "started_at", "restart_count")), "进程被替换/重启")
    lib.require(metrics["market_db_errors_total"] == 0 and metrics["market_stream_disconnects_total"] == 0, "数据库/订阅错误计数非零")
    if previous:
        lib.require(now_mono - previous["monotonic"] <= 30, "观测间隔超过30秒")
        old_status = json.loads(previous["status"]["body"])
        lib.require(int(status["logical_tick"]) >= int(old_status["logical_tick"]) and int(status["last_event_seq"]) >= int(old_status["last_event_seq"]), "持久水位回退")
        for key, value in previous["values"].items():
            if key.startswith("market_tick_commit_seconds_") or key in ("market_maintain_last_success_unix", "market_db_errors_total", "market_event_last_committed"):
                lib.require(key in metrics and metrics[key] >= value, "累计指标回退/缺失：" + key)
        if int(status["logical_tick"]) > int(old_status["logical_tick"]):
            last_advance_mono = now_mono
    lib.require(now_mono - last_advance_mono <= 120, "超过120秒无持久进度")
    return last_advance_mono


def old_database_heads(runner, label):
    _, raw = runner.psql(label + "-catalog", "postgres", "SELECT json_agg(datname ORDER BY datname) FROM pg_database WHERE datname='voyage' OR datname ~ '^r10cap_[0-9]{8}_[0-9]{6}_(dev|full|scale)$';")
    result = {}
    for index, database in enumerate(json.loads(raw) or []):
        _, exists = runner.psql(label + f"-{index}-schema", database, "SELECT to_regclass('public.market_instances') IS NOT NULL;")
        if exists.strip() == "t":
            _, data = runner.psql(label + f"-{index}-heads", database, "SELECT COALESCE(json_agg(json_build_object('market_id',market_id,'tick',logical_tick,'seq',last_event_seq,'first',first_retained_seq,'sha',dataset_sha256) ORDER BY market_id),'[]'::json) FROM public.market_instances;")
            result[database] = json.loads(data)
        else:
            result[database] = []
    return result


def long_environment(run_id, suffix, self_test):
    database, _ = lib.names(run_id, "scale")
    lib.require(re.fullmatch("[a-z]", suffix) is not None, "身份后缀须为单个小写字母")
    day = datetime.now(ZoneInfo("Asia/Shanghai")).strftime("%m%d")
    market = ("r10-test-" if self_test else "r10-long-") + day + "-" + suffix
    lib.require(len(market.encode("ascii")) == 15, "市场ID必须15字节")
    path = lib.REPOSITORY / "data/scale.json"
    raw = path.read_bytes();dataset = json.loads(raw)
    lib.require(len(dataset["instruments"]) == 1500, "数据人数改变")
    return {"kind": "scale", "name": "首段长测", "database": database, "market_id": market,
            "dataset_id": dataset["dataset_id"], "dataset_sha256": hashlib.sha256(raw).hexdigest(),
            "dataset_path": str(path), "symbols": 1500, "probability": 200}


def main_run(run_id, output, *, self_test=False, proof_path=None, suffix="a"):
    environment = long_environment(run_id, suffix, self_test)
    output.mkdir(parents=True, exist_ok=False)
    runner = LongRunner(output)
    source_hashes = fingerprints()
    summary = {"run_id": run_id, "environment": environment, "success": False, "self_test": self_test,
               "controller_pid": os.getpid(), "boot_id": Path("/proc/sys/kernel/random/boot_id").read_text().strip(),
               "sources": source_hashes, "target_tick": TARGET, "wall_limit_seconds": 30 if self_test else 14400}
    wall = summary["wall_limit_seconds"]
    expected_entrypoint = ["/usr/bin/timeout", "--signal=TERM", "--kill-after=20s", str(wall) + "s", "/app/market-simulator"]
    owned = False; old_heads = {}; journal = None; runtime_lock = None
    try:
        runtime_lock = RuntimeLock()
        _, running = runner.command("pre-running", ["docker", "ps", "-q", "--filter", "label=com.docker.compose.project=market-simulator-r10"])
        lib.require(not running.strip(), "R10有运行资源，拒绝接管")
        _, image = runner.command("image-id", ["docker", "image", "inspect", "market-simulator-r10-market", "--format", '{{.Id}}'])
        image = image.strip();lib.require(re.fullmatch(r"sha256:[a-f0-9]{64}", image) is not None, "固定镜像无效")
        summary["image_id"] = image
        if not self_test:
            lib.require(proof_path is not None, "真正首段须提供监管SIGKILL自检证据")
            proof = json.loads(proof_path.read_text())
            lib.require(proof["success"] and proof["monitor_sigkill"] and proof["exit_code"] == 124 and proof["restart_count"] == 0 and proof["image_id"] == image and proof["sources"] == source_hashes and proof["container_elapsed_seconds"] <= 55 and not proof["cleanup_errors"] and proof["old_heads_unchanged"], "独立兜底自检证据不符/代码已改")
        _, labels = runner.command("volume-labels", ["docker", "volume", "inspect", "market-simulator-r10_db-data", "--format", '{{json .Labels}}'])
        lib.require(json.loads(labels).get("com.docker.compose.project") == "market-simulator-r10", "原卷归属不符")
        env = os.environ.copy()
        env.update(VF_R10_CAPACITY_IMAGE=image, VF_R10_CAPACITY_DB=environment["database"], VF_R10_CAPACITY_MARKET=environment["market_id"],
                   VF_R10_CAPACITY_DATASET=environment["dataset_path"], VF_R10_CAPACITY_PROBABILITY="200", VF_R10_CAPACITY_INTERVAL_MS="10",
                   VF_R10_LONG_RETENTION_DAYS="7", VF_R10_LONG_WALL_SECONDS=str(wall))
        _, raw = runner.command("long-config", LONG + ["config", "--format", "json"], env=env, private=True)
        config = json.loads(raw);lib.check_config(config, environment, image)
        lib.require(config["services"]["market"]["entrypoint"] == expected_entrypoint and config["services"]["market"]["restart"] == "no", "独立上限/禁止重启配置不符")
        atomic_json(output / "ownership.json", {"controller_pid": os.getpid(), "run_id": run_id, "environment": environment, "project": "market-simulator-r10", "previous_running_empty": True})
        owned = True
        phase_started = time.monotonic();summary["phase_started_epoch"] = time.time()
        runner.command("db-up", lib.BASE + ["up", "-d", "--no-build", "--wait", "db"], timeout=90)
        initial_budget = budget_sample(runner, "initial");check_budget(initial_budget, initial_budget)
        summary["initial_budget"] = initial_budget
        old_heads = old_database_heads(runner, "old-before")
        lib.require(environment["database"] not in old_heads, "目标数据库已存在，拒绝覆盖")
        _, exists = runner.psql("new-database-exists", "postgres", "SELECT EXISTS(SELECT 1 FROM pg_database WHERE datname=:'database');", {"database": environment["database"]})
        lib.require(exists.strip() == "f", "数据库已存在")
        lib.require(all(head["market_id"] != environment["market_id"] for heads in old_heads.values() for head in heads), "市场ID已用过，不能重置/覆盖")
        summary["old_heads"] = old_heads
        runner.command("createdb", lib.BASE + ["exec", "-T", "db", "createdb", "-U", "voyage", "--template=template0", environment["database"]])
        runner.command("market-up", LONG + ["up", "-d", "--no-deps", "--no-build", "--wait", "market"], env=env, timeout=90)
        identity = lib.inspect_market(runner, "initial-market", env)
        _, raw = runner.command("actual-image", ["docker", "inspect", "--format", '{{.Image}}', identity["id"]]);lib.require(raw.strip() == image, "实际镜像不同")
        _, raw = runner.command("actual-entrypoint", ["docker", "inspect", "--format", '{{json .Config.Entrypoint}}', identity["id"]]);lib.require(json.loads(raw) == expected_entrypoint, "实际独立入口不符")
        _, raw = runner.command("actual-restart-policy", ["docker", "inspect", "--format", '{{json .HostConfig.RestartPolicy}}', identity["id"]]);lib.require(json.loads(raw)["Name"] == "no", "实际重启策略不是no")
        _, raw = runner.command("actual-env", ["docker", "inspect", "--format", '{{json .Config.Env}}', identity["id"]], private=True)
        runtime = dict(item.split("=", 1) for item in json.loads(raw))
        lib.require(lib.urllib.parse.urlsplit(runtime["DATABASE_URL"]).path == "/" + environment["database"] and all(runtime[key] == value for key, value in {"MARKET_ID": environment["market_id"], "TICK_INTERVAL_MS": "10", "EVENT_RETENTION_DAYS": "7", "TRADE_PROBABILITY_BPS": "200"}.items()), "实际参数/库不符")
        runner.psql("initial-identity", environment["database"], lib.sql_text("r10_identity_marker.sql"), lib.variables(environment))
        _, size = runner.psql("initial-size", environment["database"], "SELECT pg_database_size(current_database());")
        initial_database_size = int(size);summary.update(identity=identity, initial_database_size=initial_database_size)
        _, binary = runner.command("runtime-binary-sha", LONG + ["exec", "-T", "market", "sha256sum", "/app/market-simulator"], env=env)
        summary["binary_sha256"] = binary.split()[0]
        atomic_json(output / "manifest.json", summary)
        journal = Journal(output / "observations.jsonl")
        baseline_metrics = http_sample("metrics", journal)
        previous = None;baseline_point = None;last_advance = time.monotonic();last_probe = 0;database_size = initial_database_size;database_size_epoch = time.time()
        sequence = 0;next_poll = time.monotonic()
        while True:
            now = time.monotonic()
            lib.require(now - phase_started < wall, "父监管墙钟上限已到，未达目标")
            status = http_sample("v1/markets/" + environment["market_id"] + "/status", journal)
            metrics = http_sample("metrics", journal)
            point = {"sequence": sequence, "epoch": time.time(), "monotonic": time.monotonic(), "status": status, "metrics": metrics,
                     "values": metric_values(metrics["body"]), "identity": lib.inspect_market(runner, f"point-{sequence}", env),
                     "budget": budget_sample(runner, f"point-{sequence}")}
            now = time.monotonic();point["monotonic"] = now
            last_advance = check_point(point, previous, environment, identity, now, last_advance)
            point["filesystem_growth_bytes"] = check_budget(initial_budget, point["budget"])
            if now - last_probe >= 60:
                lib.require(fingerprints() == source_hashes, "监管/数据/配置源文件改变")
                _, size = runner.psql(f"point-{sequence}-db-size", environment["database"], "SELECT pg_database_size(current_database());")
                database_size = int(size);database_size_epoch = time.time()
                lib.require(database_size - initial_database_size <= 35 * GIB, "单库增长超过35GiB")
                _, logs = runner.combined(f"point-{sequence}-logs", ["docker", "logs", "--since", "70s", identity["id"]])
                lib.require(not any(text in logs for text in ("保留期维护失败", "生成事务失败", "生成器意外退出", "level=ERROR")), "行情/维护错误日志")
                last_probe = now
            point.update(database_size_bytes=database_size, database_size_epoch=database_size_epoch)
            status_body = json.loads(status["body"]);tick = int(status_body["logical_tick"])
            if baseline_point is None:
                baseline_point = point
            elif tick > int(json.loads(baseline_point["status"]["body"])["logical_tick"]):
                rate = lib.sample_rate(baseline_point["status"], status, baseline_metrics, metrics)
                point["cumulative_rate"] = rate
                point["remaining_ticks"] = max(0, TARGET - tick)
                point["estimated_remaining_seconds"] = point["remaining_ticks"] / rate["ticks_per_second"]
                if previous:
                    elapsed = status["ended_mono"] - previous["status"]["ended_mono"]
                    point["window_ticks_per_second"] = (tick - int(json.loads(previous["status"]["body"])["logical_tick"])) / elapsed
                if "ten_minute_rate" not in summary and rate["elapsed_seconds"] >= 600:
                    summary["ten_minute_rate"] = rate
                    atomic_json(output / "ten-minute-rate.json", {"rate": rate, "before": baseline_point["status"], "after": status, "metrics_before": baseline_metrics, "metrics_after": metrics, "identity": identity})
            journal.emit({"event": "point", "point": point}, durable=now - last_probe < 2)
            checkpoint = {"manifest": summary, "point": point, "last_persisted_tick": tick, "last_persisted_seq": int(status_body["last_event_seq"])}
            atomic_json(output / "checkpoint.json", checkpoint)
            if tick >= TARGET:
                summary["observed_target_tick"] = tick
                break
            previous = point;sequence += 1
            next_poll += 10
            time.sleep(max(0, next_poll - time.monotonic()))
        runner.command("target-stop", lib.BASE + ["stop", "market"], timeout=30)
        _, stopped = runner.command("target-state", ["docker", "inspect", "--format", '{{json .State}}', identity["id"]])
        lib.require(not json.loads(stopped)["Running"] and not json.loads(stopped)["Paused"], "目标后行情未停")
        final = []
        for index in (1, 2):
            _, raw = runner.psql(f"final-snapshot-{index}", environment["database"], lib.sql_text("r10_capacity_snapshot.sql", 60), lib.variables(environment), timeout=75)
            snapshot = json.loads(raw);lib.validate_snapshot(snapshot, environment);final.append(snapshot)
            atomic_json(output / f"final-snapshot-{index}.json", snapshot)
        lib.require(all(final[0][key] == final[1][key] for key in ("tick", "last_event_seq", "event_rows", "bar_rows")), "终点静止不一致")
        lib.require(final[1]["tick"] >= TARGET and "ten_minute_rate" in summary, "目标或完整600秒速率缺证")
        summary.update(success=True, final_snapshot=final[1], actual_overshoot_ticks=final[1]["tick"] - TARGET)
    except BaseException as exc:
        summary["error"] = f"{type(exc).__name__}: {exc}"
        raise
    finally:
        errors = []
        if owned:
            actions = [("cleanup-stop", lib.BASE + ["stop", "market"], 30), ("cleanup-logs", lib.BASE + ["logs", "--no-color"], 30)]
            for label, args, timeout in actions:
                try:runner.command(label, args, timeout=timeout)
                except Exception as exc:errors.append(str(exc))
            try:
                current = old_database_heads(runner, "old-after")
                lib.require(all(current.get(database) == heads for database, heads in old_heads.items()), "原库水位/配置变化")
                summary["old_heads_unchanged"] = bool(old_heads)
            except Exception as exc:errors.append(str(exc))
            for label, args, timeout in [("cleanup-down", lib.BASE + ["down"], 40), ("retained-volume", ["docker", "volume", "inspect", "market-simulator-r10_db-data"], 10)]:
                try:runner.command(label, args, timeout=timeout)
                except Exception as exc:errors.append(str(exc))
            try:
                _, left = runner.command("cleanup-containers", ["docker", "ps", "-aq", "--filter", "label=com.docker.compose.project=market-simulator-r10"])
                lib.require(not left.strip(), "清理仍有容器残留")
            except Exception as exc:errors.append(str(exc))
        if journal:
            try:journal.close()
            except Exception as exc:errors.append(str(exc))
        if runtime_lock:
            try:runtime_lock.close()
            except Exception as exc:errors.append(str(exc))
        summary["cleanup_errors"] = errors
        if errors:summary["success"] = False
        atomic_json(output / "run-result.json", summary)
    lib.require(summary["success"], "首段未完成")
    return summary


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--run-id", required=True)
    parser.add_argument("--output-dir", required=True, type=Path)
    parser.add_argument("--watchdog-proof", type=Path)
    parser.add_argument("--identity-suffix", default="a")
    parser.add_argument("--self-test", action="store_true", help="仅30秒超时负例，不算首段成功")
    args = parser.parse_args()
    try:
        result = main_run(args.run_id, args.output_dir.resolve(), self_test=args.self_test, proof_path=args.watchdog_proof, suffix=args.identity_suffix)
    except (ValueError, OSError, KeyError, TypeError) as exc:
        print("R10长段停止：" + str(exc), file=sys.stderr)
        return 1
    print(json.dumps({"success": result["success"], "tick": result["final_snapshot"]["tick"]}))
    return 0


if __name__ == "__main__":
    signal.signal(signal.SIGTERM, termination_requested)
    sys.exit(main())
