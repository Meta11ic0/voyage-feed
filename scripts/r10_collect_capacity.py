#!/usr/bin/env python3
"""R-10.2 三环境隔离短样本采集；新库保留，拒绝覆盖，最多每档120秒。"""
import argparse
from datetime import datetime, timedelta
import hashlib
import json
import math
import os
from pathlib import Path
import re
import shutil
import subprocess
import sys
import time
import urllib.parse
import urllib.request

from r10_capacity import estimate

REPOSITORY = Path(__file__).resolve().parent.parent
SQL_DIRECTORY = REPOSITORY / "scripts/sql"
BASE = ["docker", "compose", "-f", str(REPOSITORY / "compose.r10.yaml")]
CAPACITY = BASE + ["-f", str(REPOSITORY / "compose.r10-capacity.yaml")]
DATASETS = (("dev", "开发", "data/dev.json", 12, 2000),
            ("full", "正式（截止1198章）", "data/release/one-piece.json", 1528, 200),
            ("scale", "压力", "data/scale.json", 1500, 200))
HTTP = urllib.request.build_opener(urllib.request.ProxyHandler({}))


def require(condition, message):
    if not condition:
        raise ValueError(message)


def names(run_id, kind):
    require(isinstance(run_id, str) and re.fullmatch(r"\d{8}_\d{6}", run_id) is not None, "run-id格式必须YYYYMMDD_HHMMSS")
    datetime.strptime(run_id, "%Y%m%d_%H%M%S")
    require(kind in {entry[0] for entry in DATASETS}, "未知档位")
    return "r10cap_" + run_id + "_" + kind, "r10-cap-" + run_id.replace("_", "-") + "-" + kind


def complete_window(origin, tick):
    origin = datetime.fromisoformat(origin.replace("Z", "+00:00"))
    require(origin.tzinfo is not None, "clock_origin必须有时区")
    require(isinstance(tick, int) and not isinstance(tick, bool) and tick >= 0, "tick无效")
    start = origin.replace(second=0, microsecond=0)
    if start < origin:
        start += timedelta(minutes=1)
    end = (origin + timedelta(seconds=tick)).replace(second=0, microsecond=0)
    return start, end, max(0, int((end - start).total_seconds() // 60))


def validate_snapshot(sample, environment):
    for key in ("database", "market_id", "dataset_id", "dataset_sha256"):
        require(sample[key] == environment[key], "采样身份不符：" + key)
    require(sample["schema"] == "public" and sample["model_version"] == "random-v2" and sample["seed"] == "7", "schema/模型/种子不符")
    require(sample["symbols"] == environment["symbols"] and sample["trade_probability_bps"] == environment["probability"], "人数/概率不符")
    require(sample["other_client_sessions"] == 0, "静止采样仍有其他客户端会话")
    require(sample["first_retained_seq"] == sample["min_seq"] == 1, "短样本出现删除或空事件")
    require(sample["event_rows"] == sample["max_seq"] == sample["last_event_seq"] > 0, "事件序号/行数不完整")
    start, end, minutes = complete_window(sample["clock_origin"], sample["tick"])
    require(datetime.fromisoformat(sample["complete_from"]) == start and datetime.fromisoformat(sample["complete_to"]) == end, "完整分钟边界不符")
    require(sample["complete_minutes"] == minutes, "完整分钟数不符")
    require(0 <= sample["complete_bar_rows"] <= min(sample["bar_rows"], sample["symbols"] * minutes), "完整分钟行数不自洽")
    require(sample["bar_rows"] > 0 and sample["event_total_bytes"] > 0 and sample["bar_total_bytes"] > 0, "样本没有有效体量")
    return minutes > 0


def sample_rate(before, after, metrics_before, metrics_after, interval_ms=10):
    a, b = json.loads(before["body"]), json.loads(after["body"])
    require(a["market_id"] == b["market_id"] and a["dataset_id"] == b["dataset_id"], "速率前后市场/数据集改变")
    elapsed = after["ended_mono"] - before["ended_mono"]
    ticks = int(b["logical_tick"]) - int(a["logical_tick"])
    require(elapsed > 0 and ticks > 0 and int(b["last_event_seq"]) > int(a["last_event_seq"]), "速率水位未前进")
    def counter(raw):
        values = [line.split()[1] for line in raw.splitlines() if line.startswith("market_tick_commit_seconds_count ")]
        require(len(values) == 1, "commit count缺失/重复")
        require(values[0].isdigit(), "commit count非非负整数")
        return int(values[0])
    delta = counter(metrics_after["body"]) - counter(metrics_before["body"])
    # metrics包围status，计数在commit之后回调；留一个tick观察错位余量，并按端点跨度给额外上界。
    edge = (before["ended_mono"] - metrics_before["started_mono"]) + (metrics_after["ended_mono"] - after["started_mono"])
    allowance = math.ceil(edge / (interval_ms / 1000)) + 2
    require(ticks - 1 <= delta <= ticks + allowance, "metrics与持久tick差超出端点时间余量")
    return {"elapsed_seconds": elapsed, "tick_delta": ticks, "commit_count_delta": delta,
            "endpoint_allowance_ticks": allowance, "ticks_per_second": ticks / elapsed,
            "limitation": "同进程短样本速率，不代表长期或各原环境性能"}


def capacity_markdown(result):
    lines = ["# 三环境配置的隔离短样本外推", "", "单位GiB；只含逐笔与K线两表。短样本外推，不是长期实测或保留策略结论。", "",
             "可用磁盘字节：" + str(result["available_disk_bytes"]), ""]
    for env in result["environments"]:
        lines += ["## " + env["name"], "", "来源：" + str(env["source"]), "",
                  "| 模拟日 | K线GiB | 活逐笔GiB | 两表合计GiB | 占当前余量 | 日常配置理想墙钟（日） | 短样本速率墙钟（日） |",
                  "| --- | --- | --- | --- | --- | --- | --- |"]
        def size(value):
            return "待测" if value is None else f"{value / 2**30:.4f}"
        for row in env["rows"]:
            percentage = "待测" if row["fraction_of_available_disk"] is None else f"{row['fraction_of_available_disk'] * 100:.4f}%"
            observed_days = "待测" if row["observed_rate_wall_seconds"] is None else f"{row['observed_rate_wall_seconds'] / 86400:.4f}"
            lines.append(f"| {row['simulated_days']} | {size(row['projected_bar_bytes'])} | {size(row['projected_event_bytes'])} | {size(row['projected_total_bytes'])} | {percentage} | {row['configured_ideal_wall_seconds'] / 86400:.4f} | {observed_days} |")
        lines += ["", "每日逐笔活行只在前7日增长；之后活行估算封顶，不代表物理文件、WAL、膨胀、其他表和备份停止增长。", ""]
    return "\n".join(lines)


class Runner:
    def __init__(self, output):
        self.output = output
        self.sequence = 0

    def command(self, label, args, *, env=None, input_text=None, timeout=60, allow_failure=False, private=False):
        self.sequence += 1
        prefix = self.output / f"{self.sequence:03d}-{label}"
        started = time.time()
        try:
            done = subprocess.run(args, cwd=REPOSITORY, env=env, input=input_text, text=True, capture_output=True, timeout=timeout)
            code, stdout, stderr = done.returncode, done.stdout, done.stderr
        except subprocess.TimeoutExpired as exc:
            code = 124
            stdout = (exc.stdout or b"").decode(errors="replace") if isinstance(exc.stdout, bytes) else (exc.stdout or "")
            stderr = "timeout\n" + ((exc.stderr or b"").decode(errors="replace") if isinstance(exc.stderr, bytes) else (exc.stderr or ""))
        # config/env检查的原文含连接信息，只在内存比较，不落证据。
        prefix.with_suffix(".stdout").write_text("<private config omitted>" if private else stdout)
        prefix.with_suffix(".stderr").write_text("<private config error omitted>" if private else stderr)
        prefix.with_suffix(".json").write_text(json.dumps({"label": label, "args": args, "started_epoch": started, "ended_epoch": time.time(), "code": code}, ensure_ascii=False, indent=2))
        if not allow_failure:
            require(code == 0, f"{label}失败，退出{code}，见本步日志")
        return code, stdout

    def psql(self, label, database, sql, variables=None, allow_failure=False, timeout=25):
        args = BASE + ["exec", "-T", "-e", "PGAPPNAME=r10-capacity", "db", "psql", "-X", "-qAt", "-v", "ON_ERROR_STOP=1", "-U", "voyage", "-d", database]
        for key, value in (variables or {}).items():
            args += ["-v", f"{key}={value}"]
        return self.command(label, args, input_text=sql, timeout=timeout, allow_failure=allow_failure)


def request(output, label, path):
    started_epoch, started_mono = time.time(), time.monotonic()
    row = {"started_epoch": started_epoch, "started_mono": started_mono}
    try:
        with HTTP.open("http://127.0.0.1:8790/" + path, timeout=5) as response:
            row.update(http=response.status, body=response.read().decode())
    except Exception as exc:
        row["error"] = str(exc)
        raise
    finally:
        row.update(ended_epoch=time.time(), ended_mono=time.monotonic())
        (output / (label + ".json")).write_text(json.dumps(row, ensure_ascii=False, indent=2))
    require(row["http"] == 200, "HTTP失败：" + label)
    return row


def sql_text(fragment, statement_timeout_seconds=10):
    require(isinstance(statement_timeout_seconds, int) and not isinstance(statement_timeout_seconds, bool) and 1 <= statement_timeout_seconds <= 120, "只读SQL超时须为1到120秒整数")
    return "\\set ON_ERROR_STOP on\nBEGIN ISOLATION LEVEL REPEATABLE READ READ ONLY;\nSET LOCAL statement_timeout='" + str(statement_timeout_seconds) + "s';\nSET LOCAL lock_timeout='2s';\n" + (SQL_DIRECTORY / "r10_identity.sql").read_text() + "\n" + (SQL_DIRECTORY / fragment).read_text() + "\nCOMMIT;\n"


def variables(environment):
    return {"expected_database": environment["database"], "expected_market": environment["market_id"],
            "expected_dataset": environment["dataset_id"], "expected_sha256": environment["dataset_sha256"],
            "expected_probability": environment["probability"], "expected_symbols": environment["symbols"],
            "expected_migrations": json.dumps(sorted(p.name for p in (REPOSITORY / "store/migrations").glob("*.sql")))}


def inspect_market(runner, label, env):
    _, cid = runner.command(label + "-cid", CAPACITY + ["ps", "-q", "market"], env=env)
    cid = cid.strip()
    require(re.fullmatch(r"[a-f0-9]{64}", cid) is not None, "无法确认唯一市场容器")
    _, raw = runner.command(label + "-state", ["docker", "inspect", "--format", '{{json .State}}', cid])
    state = json.loads(raw)
    _, count = runner.command(label + "-restarts", ["docker", "inspect", "--format", '{{.RestartCount}}', cid])
    require(state["Running"] and not state["Paused"] and state.get("Health", {}).get("Status") == "healthy", "市场未健康运行")
    return {"id": cid, "started_at": state["StartedAt"], "restart_count": int(count), "state": state}


def check_config(config, environment, image, expected_interval_ms=10, expected_retention_days=7):
    require(isinstance(expected_interval_ms, int) and not isinstance(expected_interval_ms, bool) and 10 <= expected_interval_ms <= 60000, "期望步长须为10到60000ms整数")
    require(isinstance(expected_retention_days, int) and not isinstance(expected_retention_days, bool) and 1 <= expected_retention_days <= 30, "期望保留期须为1到30日整数")
    require(config["name"] == "market-simulator-r10", "Compose项目不符")
    require(set(config["services"]) == {"db", "market"}, "Compose包含未知服务")
    require(config["volumes"]["db-data"]["name"] == "market-simulator-r10_db-data" and not config["volumes"]["db-data"].get("external", False), "数据库卷配置不符")
    db_mounts = config["services"]["db"].get("volumes", [])
    require(len(db_mounts) == 1 and db_mounts[0]["type"] == "volume" and db_mounts[0]["source"] == "db-data" and db_mounts[0]["target"] == "/var/lib/postgresql/data", "数据库挂载不符")
    market = config["services"]["market"]
    url = urllib.parse.urlsplit(market["environment"]["DATABASE_URL"])
    require(url.hostname == "db" and url.port == 5432 and url.path == "/" + environment["database"], "启动前DSN目标不符")
    require(market["image"] == image and market["environment"]["MARKET_ID"] == environment["market_id"], "镜像/市场配置不符")
    require(str(market["environment"]["TICK_INTERVAL_MS"]) == str(expected_interval_ms), "实验步长不符")
    require(str(market["environment"]["TRADE_PROBABILITY_BPS"]) == str(environment["probability"]), "概率配置不符")
    require(str(market["environment"]["EVENT_RETENTION_DAYS"]) == str(expected_retention_days), "保留期配置不符")
    require(urllib.parse.parse_qs(url.query).get("sslmode") == ["disable"], "连接SSL模式与基础环境不符")
    mounts = market.get("volumes", [])
    require(len(mounts) == 1 and mounts[0]["type"] == "bind" and mounts[0]["source"] == environment["dataset_path"] and mounts[0]["target"] == "/app/data/capacity.json" and mounts[0].get("read_only") is True, "数据源挂载不符")
    require(len(market.get("ports", [])) == 1 and market["ports"][0]["host_ip"] == "127.0.0.1" and str(market["ports"][0]["published"]) == "8790", "实验端口不符")


def collect(run_id, output, seconds):
    require(isinstance(seconds, int) and not isinstance(seconds, bool) and 30 <= seconds <= 120, "sample-seconds必须30到120")
    environments = []
    for kind, name, relative, symbols, probability in DATASETS:
        database, market = names(run_id, kind)
        path = REPOSITORY / relative
        raw = path.read_bytes()
        dataset = json.loads(raw)
        require(len(dataset["instruments"]) == symbols, "固定源人数改变，需重新评审")
        environments.append({"kind": kind, "name": name, "database": database, "market_id": market,
                             "dataset_id": dataset["dataset_id"], "dataset_sha256": hashlib.sha256(raw).hexdigest(),
                             "dataset_path": str(path), "symbols": symbols, "probability": probability})
    output.mkdir(parents=True, exist_ok=False)
    runner = Runner(output)
    owned = False
    results = []
    summary = {"run_id": run_id, "sample_seconds_per_environment": seconds, "success": False, "environments": environments}
    old_head = None
    try:
        _, running = runner.command("running-project", ["docker", "ps", "-q", "--filter", "label=com.docker.compose.project=market-simulator-r10"])
        require(not running.strip(), "R10已有运行中容器，本工具不接管")
        _, image = runner.command("image-id", ["docker", "image", "inspect", "market-simulator-r10-market", "--format", '{{.Id}}'])
        image = image.strip()
        require(re.fullmatch(r"sha256:[a-f0-9]{64}", image) is not None, "本地固定镜像无效")
        summary["image_id"] = image
        _, volumes = runner.command("volume-before-list", ["docker", "volume", "ls", "--filter", "name=^market-simulator-r10_db-data$", "--format", '{{.Name}}'])
        if volumes.strip():
            require(volumes.strip() == "market-simulator-r10_db-data", "卷清单包含意外名称")
            _, labels = runner.command("volume-before-labels", ["docker", "volume", "inspect", "market-simulator-r10_db-data", "--format", '{{json .Labels}}'])
            require(json.loads(labels).get("com.docker.compose.project") == "market-simulator-r10", "启动前卷归属不符")
        configs = []
        for environment in environments:
            env = os.environ.copy()
            env.update(VF_R10_CAPACITY_IMAGE=image, VF_R10_CAPACITY_DB=environment["database"], VF_R10_CAPACITY_MARKET=environment["market_id"],
                       VF_R10_CAPACITY_DATASET=environment["dataset_path"], VF_R10_CAPACITY_PROBABILITY=str(environment["probability"]), VF_R10_CAPACITY_INTERVAL_MS="10")
            _, config = runner.command(environment["kind"] + "-config", CAPACITY + ["config", "--format", "json"], env=env, private=True)
            check_config(json.loads(config), environment, image)
            configs.append(env)
        owned = True  # up即使部分成功，finally也要收尾；此前拒绝已有运行资源，不误停他人。
        runner.command("db-up", BASE + ["up", "-d", "--no-build", "--wait", "db"], timeout=90)
        _, labels = runner.command("volume-labels", ["docker", "volume", "inspect", "market-simulator-r10_db-data", "--format", '{{json .Labels}}'])
        require(json.loads(labels).get("com.docker.compose.project") == "market-simulator-r10", "卷归属不符")
        _, old = runner.psql("old-voyage-before", "voyage", "SELECT json_agg(json_build_object('market_id',market_id,'tick',logical_tick,'seq',last_event_seq,'first',first_retained_seq) ORDER BY market_id) FROM public.market_instances;")
        old_head = json.loads(old)
        for environment in environments:
            _, exists = runner.psql(environment["kind"] + "-exists", "postgres", "SELECT EXISTS(SELECT 1 FROM pg_database WHERE datname=:'new_database');", {"new_database": environment["database"]})
            require(exists.strip() == "f", "实验库已存在，拒绝覆盖：" + environment["database"])
        for environment, env in zip(environments, configs):
            kind = environment["kind"]
            stage = output / kind
            stage.mkdir()
            runner.command(kind + "-createdb", BASE + ["exec", "-T", "db", "createdb", "-U", "voyage", "--template=template0", environment["database"]])
            runner.command(kind + "-up", CAPACITY + ["up", "-d", "--no-deps", "--no-build", "--wait", "market"], env=env, timeout=90)
            identity = inspect_market(runner, kind + "-before", env)
            _, runtime_image = runner.command(kind + "-runtime-image", ["docker", "inspect", "--format", '{{.Image}}', identity["id"]])
            require(runtime_image.strip() == image, "启动后镜像ID改变")
            _, config_env = runner.command(kind + "-runtime-env", ["docker", "inspect", "--format", '{{json .Config.Env}}', identity["id"]], private=True)
            runtime = dict(item.split("=", 1) for item in json.loads(config_env))
            require(urllib.parse.urlsplit(runtime["DATABASE_URL"]).path == "/" + environment["database"] and runtime["MARKET_ID"] == environment["market_id"], "实际运行容器目标不符")
            runner.psql(kind + "-identity", environment["database"], sql_text("r10_identity_marker.sql"), variables(environment))
            metrics_before = request(stage, "metrics-before", "metrics")
            before = request(stage, "status-before", "v1/markets/" + environment["market_id"] + "/status")
            require(json.loads(before["body"])["market_id"] == environment["market_id"] and json.loads(before["body"])["dataset_id"] == environment["dataset_id"], "起点HTTP身份不符")
            time.sleep(seconds)
            after = request(stage, "status-after", "v1/markets/" + environment["market_id"] + "/status")
            metrics_after = request(stage, "metrics-after", "metrics")
            current_identity = inspect_market(runner, kind + "-after", env)
            require(all(identity[key] == current_identity[key] for key in ("id", "started_at", "restart_count")), "采样进程被替换/重启")
            rate = sample_rate(before, after, metrics_before, metrics_after)
            (stage / "rate.json").write_text(json.dumps(rate, ensure_ascii=False, indent=2))
            runner.command(kind + "-stop", CAPACITY + ["stop", "market"], env=env, timeout=30)
            _, state = runner.command(kind + "-stopped-state", ["docker", "inspect", "--format", '{{json .State}}', identity["id"]])
            require(not json.loads(state)["Running"] and not json.loads(state)["Paused"], "行情未停止")
            samples = []
            for index in (1, 2):
                _, raw = runner.psql(kind + f"-snapshot-{index}", environment["database"], sql_text("r10_capacity_snapshot.sql"), variables(environment))
                sample = json.loads(raw)
                complete = validate_snapshot(sample, environment)
                (stage / f"snapshot-{index}.json").write_text(json.dumps(sample, ensure_ascii=False, indent=2))
                samples.append(sample)
                if index == 1:
                    time.sleep(.3)
            require(all(samples[0][key] == samples[1][key] for key in ("tick", "last_event_seq", "event_rows", "bar_rows", "first_retained_seq")), "静止水位/行数改变")
            for suffix, changed in (("wrong-market", {"expected_market": environment["market_id"] + "-wrong"}), ("wrong-symbols", {"expected_symbols": environment["symbols"] + 1})):
                args = variables(environment);args.update(changed)
                code, _ = runner.psql(kind + "-" + suffix, environment["database"], sql_text("r10_capacity_snapshot.sql"), args, allow_failure=True)
                require(code == 3, "错身份守卫没有按预期退出3")
            args = variables(environment);args["retention_days"] = 7
            runner.psql(kind + "-plans", environment["database"], sql_text("r10_plan_probe.sql"), args)
            # 负例和计划只读后再核水位，确认没有删除或写入。
            _, raw = runner.psql(kind + "-snapshot-final", environment["database"], sql_text("r10_capacity_snapshot.sql"), variables(environment))
            sample = json.loads(raw);validate_snapshot(sample, environment)
            require(all(sample[key] == samples[1][key] for key in ("tick", "last_event_seq", "event_rows", "bar_rows")), "只读负例/计划改变数据")
            (stage / "snapshot-final.json").write_text(json.dumps(sample, ensure_ascii=False, indent=2))
            observed = None
            if complete:
                observed = {key: sample[key] for key in ("event_rows", "event_total_bytes", "bar_rows", "bar_total_bytes", "complete_minutes", "complete_bar_rows")}
                observed.update(source=str(stage / "snapshot-final.json") + "；隔离短样本、未删过期行，死元组为估计值", ticks_per_second=rate["ticks_per_second"])
            results.append({"name": environment["name"], "symbols": environment["symbols"], "trade_probability_bps": environment["probability"], "tick_interval_ms": 1000, "observed": observed})
            summary.setdefault("stages", []).append({"kind": kind, "rate": rate, "snapshot": sample, "complete": complete})
        inputs = {"available_disk_bytes": shutil.disk_usage(REPOSITORY).free, "environments": results}
        result = estimate(inputs)
        (output / "capacity-input.json").write_text(json.dumps(inputs, ensure_ascii=False, indent=2))
        (output / "capacity-output.json").write_text(json.dumps(result, ensure_ascii=False, indent=2))
        (output / "capacity-table.md").write_text(capacity_markdown(result))
        summary["success"] = True
    except BaseException as exc:
        summary["error"] = f"{type(exc).__name__}: {exc}"
        raise
    finally:
        if owned:
            cleanup_errors = []
            for label, args in (("final-stop", BASE + ["stop", "market"]),):
                try:
                    runner.command(label, args, timeout=30)
                except Exception as exc:
                    cleanup_errors.append(str(exc))
            try:
                _, old = runner.psql("old-voyage-after", "voyage", "SELECT json_agg(json_build_object('market_id',market_id,'tick',logical_tick,'seq',last_event_seq,'first',first_retained_seq) ORDER BY market_id) FROM public.market_instances;")
                require(old_head is None or json.loads(old) == old_head, "旧voyage水位改变")
                summary["old_voyage_unchanged"] = old_head is not None
            except Exception as exc:
                cleanup_errors.append(str(exc))
            try:
                runner.command("final-logs", BASE + ["logs", "--no-color"])
            except Exception as exc:
                cleanup_errors.append(str(exc))
            try:
                runner.command("final-down", BASE + ["down"], timeout=40)
            except Exception as exc:
                cleanup_errors.append(str(exc))
            try:
                runner.command("retained-volume", ["docker", "volume", "inspect", "market-simulator-r10_db-data"])
            except Exception as exc:
                cleanup_errors.append(str(exc))
            try:
                _, running = runner.command("after-down", ["docker", "ps", "-aq", "--filter", "label=com.docker.compose.project=market-simulator-r10"])
                require(not running.strip(), "收尾仍有实验容器")
            except Exception as exc:
                cleanup_errors.append(str(exc))
            summary["cleanup_errors"] = cleanup_errors
            if cleanup_errors:
                summary["success"] = False
        (output / "run-result.json").write_text(json.dumps(summary, ensure_ascii=False, indent=2))
    require(summary["success"], "本轮未完成，见run-result.json")
    return summary


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--run-id", required=True, help="新库标识YYYYMMDD_HHMMSS，已存在即拒绝")
    parser.add_argument("--output-dir", required=True, type=Path, help="必须新建的证据目录")
    parser.add_argument("--sample-seconds", type=int, default=120, help="每档30到120秒（默认120）")
    args = parser.parse_args()
    try:
        result = collect(args.run_id, args.output_dir.resolve(), args.sample_seconds)
    except (ValueError, OSError, KeyError, TypeError, json.JSONDecodeError) as exc:
        print(f"R10容量准备失败：{exc}", file=sys.stderr)
        return 1
    print(json.dumps({"success": result["success"], "run_id": result["run_id"], "stages": len(result.get("stages", []))}, ensure_ascii=False))
    return 0


if __name__ == "__main__":
    sys.exit(main())
