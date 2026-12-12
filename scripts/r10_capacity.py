#!/usr/bin/env python3
"""R-10 离线容量外推；只读取显式样本，不查询数据库、不改变策略。"""
import argparse
import json
import math
import sys


def number(value, name, low=0, high=math.inf, exclusive=False):
    if isinstance(value, bool) or not isinstance(value, (int, float)):
        raise ValueError(f"{name} 必须为数字")
    try:
        finite = math.isfinite(value)
    except OverflowError:
        finite = False
    if not finite or value < low or value > high or (exclusive and value == low):
        raise ValueError(f"{name} 超出范围")
    return value


def count(value, name, low=0, high=math.inf):
    value = number(value, name, low, high)
    if int(value) != value:
        raise ValueError(f"{name} 必须为整数")
    return value


def estimate(data):
    if not isinstance(data, dict):
        raise ValueError("顶层输入必须为对象")
    disk = number(data["available_disk_bytes"], "available_disk_bytes", exclusive=True)
    environments = data["environments"]
    if not isinstance(environments, list) or not environments:
        raise ValueError("environments 必须为非空列表")
    result = []
    names = set()
    for env in environments:
        if not isinstance(env, dict):
            raise ValueError("每个环境必须为对象")
        name = env["name"]
        if not isinstance(name, str) or not name or name in names:
            raise ValueError("环境名称必须非空且不重复")
        names.add(name)
        symbols = count(env["symbols"], "symbols", 1)
        probability = count(env["trade_probability_bps"], "trade_probability_bps", 0, 10000) / 10000
        interval = count(env["tick_interval_ms"], "tick_interval_ms", 10)
        observed = env.get("observed")
        fill = None
        event_bytes = bar_bytes = speed = None
        if observed is not None:
            if not isinstance(observed, dict) or not isinstance(observed.get("source"), str) or not observed["source"].strip():
                raise ValueError("实测样本必须有source")
            event_rows = count(observed["event_rows"], "event_rows", 1)
            bar_rows = count(observed["bar_rows"], "bar_rows", 1)
            event_bytes = count(observed["event_total_bytes"], "event_total_bytes", 1) / event_rows
            bar_bytes = count(observed["bar_total_bytes"], "bar_total_bytes", 1) / bar_rows
            complete = count(observed["complete_minutes"], "complete_minutes", 1)
            complete_bars = count(observed["complete_bar_rows"], "complete_bar_rows", 0, min(bar_rows, symbols * complete))
            fill = complete_bars / (symbols * complete)
            speed = number(observed["ticks_per_second"], "ticks_per_second", exclusive=True)
        theoretical_fill = -math.expm1(60 * math.log1p(-probability)) if probability < 1 else 1.0
        rows = []
        # 每日约一条market_day_open。按最多七日保留的活行估算，不代表文件封顶。
        daily_events = symbols * probability * 86400 + 1
        for days in (1, 7, 30, 90, 365):
            events = daily_events * min(days, 7)
            theory_bars = symbols * 1440 * theoretical_fill * days
            bars = symbols * 1440 * fill * days if fill is not None else None
            event_size = events * event_bytes if event_bytes is not None else None
            bar_size = bars * bar_bytes if bars is not None else None
            total = event_size + bar_size if event_size is not None else None
            rows.append({"simulated_days": days, "theoretical_trade_and_day_event_rows": events,
                         "theoretical_bar_rows": theory_bars, "observed_fill_projected_bar_rows": bars,
                         "projected_event_bytes": event_size, "projected_bar_bytes": bar_size,
                         "projected_total_bytes": total, "fraction_of_available_disk": total / disk if total is not None else None,
                         "configured_ideal_wall_seconds": days * 86400 * interval / 1000,
                         "observed_rate_wall_seconds": days * 86400 / speed if speed is not None else None})
        result.append({"name": name, "symbols": symbols, "theoretical_fill_ratio": theoretical_fill,
                       "observed_fill_ratio": fill, "source": observed["source"] if observed else None,
                       "event_bytes_per_row_with_indexes": event_bytes,
                       "bar_bytes_per_row_with_indexes": bar_bytes, "rows": rows})
    return {"available_disk_bytes": disk,
            "limitations": ["字节为样本外推，非长期实测；短样本不形成保留建议。", "逐笔七日封顶仅指估算活行，不包括膨胀、WAL、备份、其他表及空闲页。", "每日含约一条市场日切事件；边界误差未计，参数来自各环境显式输入。"],
            "environments": result}


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--input", required=True, help="样本JSON路径；无observed时只输出理论行数")
    args = parser.parse_args()
    try:
        with open(args.input, encoding="utf-8") as stream:
            output = estimate(json.load(stream))
    except (OSError, KeyError, TypeError, ValueError) as exc:
        print(f"容量输入无效：{exc}", file=sys.stderr)
        return 2
    print(json.dumps(output, ensure_ascii=False, indent=2, allow_nan=False))
    return 0


if __name__ == "__main__":
    sys.exit(main())
