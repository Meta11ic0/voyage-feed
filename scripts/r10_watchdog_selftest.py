#!/usr/bin/env python3
"""杀死自己的短测监管子进程，验证容器独立30秒上限；只操作R10新测试库。"""
import argparse
from datetime import datetime
import json
import os
import re
import signal
from pathlib import Path
import subprocess
import sys
import time

import r10_accumulate as control
import r10_collect_capacity as lib


def stamp(value):
    match = re.fullmatch(r"(\d{4}-\d{2}-\d{2}T\d{2}:\d{2}:\d{2})(?:\.(\d+))?(Z|[+-]\d{2}:\d{2})", value)
    lib.require(match is not None, "Docker时间戳不是有时区的RFC3339")
    # Python3.10不接受Docker的9位小数；只在计算时截到微秒，原State证据保留纳秒。
    fraction = (match.group(2) or "").ljust(6, "0")[:6]
    zone = "+00:00" if match.group(3) == "Z" else match.group(3)
    return datetime.fromisoformat(match.group(1) + "." + fraction + zone).timestamp()


def stop_child(child, errors):
    try:
        if child is not None and child.poll() is None:
            child.terminate()
            try:child.wait(timeout=45)
            except subprocess.TimeoutExpired:
                errors.append("子监管TERM收尾超过45秒，已尝试强制结束")
                child.kill();child.wait(timeout=5)
    except Exception as exc:errors.append("子监管收尾异常：" + str(exc))


def cleanup_project(runner, owned, runtime_lock, errors):
    if not owned:
        return runtime_lock
    if runtime_lock is None:
        try:runtime_lock = control.RuntimeLock()
        except Exception as exc:
            errors.append("未取得运行锁，不越权清理项目：" + str(exc))
            return None
    for label, args, timeout in [("cleanup-stop", lib.BASE + ["stop", "market"], 30), ("cleanup-logs", lib.BASE + ["logs", "--no-color"], 30), ("cleanup-down", lib.BASE + ["down"], 40), ("retained-volume", ["docker", "volume", "inspect", "market-simulator-r10_db-data"], 10)]:
        try:runner.command(label, args, timeout=timeout)
        except Exception as exc:errors.append(str(exc))
    try:
        _, left = runner.command("after-down", ["docker", "ps", "-aq", "--filter", "label=com.docker.compose.project=market-simulator-r10"])
        lib.require(not left.strip(), "自检后有实验容器残留")
    except Exception as exc:errors.append(str(exc))
    return runtime_lock


def run(run_id, output, suffix):
    output.mkdir(parents=True, exist_ok=False)
    runner = control.LongRunner(output)
    _, existing = runner.command("pre-running", ["docker", "ps", "-q", "--filter", "label=com.docker.compose.project=market-simulator-r10"])
    lib.require(not existing.strip(), "R10已有运行资源，不做自检")
    child_output = output / "controller"
    summary = {"success": False, "scope": "监管SIGKILL独立超时负例，不算真实首段成功", "run_id": run_id}
    child = None;owned = False;runtime_lock = None
    with (output / "controller.log").open("w") as log:
        try:
            env = os.environ.copy();env["PYTHONDONTWRITEBYTECODE"] = "1"
            child = subprocess.Popen([sys.executable, str(lib.REPOSITORY / "scripts/r10_accumulate.py"), "--run-id", run_id, "--output-dir", str(child_output), "--identity-suffix", suffix, "--self-test"], cwd=lib.REPOSITORY, env=env, stdout=log, stderr=subprocess.STDOUT)
            deadline = time.monotonic() + 70
            checkpoint = None
            while time.monotonic() < deadline:
                candidate = child_output / "checkpoint.json"
                if candidate.exists():
                    checkpoint = json.loads(candidate.read_text());break
                lib.require(child.poll() is None, "自检监管先失败，未取得运行检查点")
                time.sleep(.2)
            lib.require(checkpoint is not None and child.poll() is None, "自检未取得运行检查点")
            manifest = checkpoint["manifest"];identity = manifest["identity"];cid = identity["id"]
            lib.require(manifest["controller_pid"] == child.pid and manifest["self_test"], "子进程身份不符")
            # 仅取得由本次子进程创建且已通过身份守卫的容器后接管清理。
            owned = True
            _, raw = runner.command("actual-entrypoint", ["docker", "inspect", "--format", '{{json .Config.Entrypoint}}', cid]);entrypoint = json.loads(raw)
            lib.require(entrypoint == ["/usr/bin/timeout", "--signal=TERM", "--kill-after=20s", "30s", "/app/market-simulator"], "30秒独立上限入口不符")
            _, raw = runner.command("actual-policy", ["docker", "inspect", "--format", '{{json .HostConfig.RestartPolicy}}', cid]);policy = json.loads(raw)
            lib.require(policy["Name"] == "no", "自检存在自动重启")
            _, raw = runner.command("before-kill-state", ["docker", "inspect", "--format", '{{json .State}}', cid]);before = json.loads(raw)
            lib.require(before["Running"] and not before["Paused"], "子进程终止前容器未运行")
            child.kill();child.wait(timeout=5)
            lib.require(child.returncode == -9, "未真正SIGKILL监管")
            runtime_lock = control.RuntimeLock()
            summary["monitor_sigkill"] = True
            exit_deadline = time.monotonic() + 55
            while time.monotonic() < exit_deadline:
                _, raw = runner.command("wait-runtime-state", ["docker", "inspect", "--format", '{{json .State}}', cid]);state = json.loads(raw)
                if not state["Running"]:break
                time.sleep(1)
            lib.require(not state["Running"] and not state["Paused"] and not state["OOMKilled"], "独立上限未停止容器")
            elapsed = stamp(state["FinishedAt"]) - stamp(state["StartedAt"])
            lib.require(state["ExitCode"] == 124 and 29 <= elapsed <= 55, "超时退出码/时限不符")
            _, raw = runner.command("restart-count", ["docker", "inspect", "--format", '{{.RestartCount}}', cid]);restarts = int(raw)
            lib.require(restarts == 0, "独立超时后重启")
            _, raw = runner.command("image-id", ["docker", "inspect", "--format", '{{.Image}}', cid]);image = raw.strip()
            lib.require(image == manifest["image_id"], "自检镜像改变")
            environment = manifest["environment"]
            _, raw = runner.psql("partial-snapshot", environment["database"], lib.sql_text("r10_capacity_snapshot.sql", 60), lib.variables(environment), timeout=75)
            snapshot = json.loads(raw);lib.validate_snapshot(snapshot, environment)
            control.atomic_json(output / "partial-snapshot.json", snapshot)
            current = control.old_database_heads(runner, "old-after")
            lib.require(all(current.get(database) == heads for database, heads in manifest["old_heads"].items()), "自检改变旧库")
            summary.update(success=True, image_id=image, sources=manifest["sources"], old_heads_unchanged=True,
                           entrypoint=entrypoint, restart_policy=policy, restart_count=restarts, exit_code=state["ExitCode"],
                           container_elapsed_seconds=elapsed, controller_exit_code=child.returncode,
                           environment=environment, identity=identity, final_state=state)
        except BaseException as exc:
            summary["error"] = f"{type(exc).__name__}: {exc}"
            raise
        finally:
            errors = []
            stop_child(child, errors)
            if not owned and child is not None and (child_output / "ownership.json").exists():
                try:
                    ownership = json.loads((child_output / "ownership.json").read_text())
                    expected_database, _ = lib.names(run_id, "scale")
                    lib.require(ownership["controller_pid"] == child.pid and ownership["run_id"] == run_id and ownership["environment"]["database"] == expected_database and ownership["project"] == "market-simulator-r10" and ownership["previous_running_empty"], "子监管所有权标记不可信")
                    if runtime_lock is None:runtime_lock = control.RuntimeLock()
                    owned = True
                except Exception as exc:errors.append("无法接管本次自检收尾：" + str(exc))
            runtime_lock = cleanup_project(runner, owned, runtime_lock, errors)
            if runtime_lock:
                try:runtime_lock.close()
                except Exception as exc:errors.append(str(exc))
            summary["cleanup_errors"] = errors
            if errors:summary["success"] = False
            control.atomic_json(output / "watchdog-proof.json", summary)
    lib.require(summary["success"], "独立上限自检未通过")
    return summary


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--run-id", required=True)
    parser.add_argument("--output-dir", required=True, type=Path)
    parser.add_argument("--identity-suffix", default="a")
    args = parser.parse_args()
    try:
        summary = run(args.run_id, args.output_dir.resolve(), args.identity_suffix)
    except (ValueError, OSError, KeyError, TypeError) as exc:
        print("独立上限自检失败：" + str(exc), file=sys.stderr);return 1
    print(json.dumps({"success": True, "container_elapsed_seconds": summary["container_elapsed_seconds"], "exit_code": summary["exit_code"]}))
    return 0


if __name__ == "__main__":
    signal.signal(signal.SIGTERM, control.termination_requested)
    sys.exit(main())
