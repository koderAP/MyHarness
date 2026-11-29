#!/usr/bin/env python3
"""Run MyHarness's uncontaminated private repo eval suite and report pass@1, speed, tokens, and USD."""

import argparse
import json
import re
import sqlite3
import subprocess
import time
from pathlib import Path

ROOT = Path(__file__).resolve().parent.parent
SUITE_PATH = Path(__file__).resolve().parent / "private_suite.json"
HARNESS_BIN = ROOT / "bin" / "harness"
DB_PATH = ROOT / ".harness" / "harness.db"


def get_final_text(run_id: str) -> str:
    con = sqlite3.connect(DB_PATH)
    rows = con.execute(
        "SELECT payload FROM events WHERE run_id=? AND kind='msg.final' ORDER BY seq DESC LIMIT 1",
        (run_id,),
    ).fetchall()
    con.close()
    if not rows:
        return ""
    try:
        return json.loads(rows[0][0]).get("text", "")
    except Exception:
        return ""


def get_run_metrics(run_id: str) -> dict:
    con = sqlite3.connect(DB_PATH)
    row = con.execute(
        "SELECT status, input_tokens, cached_input_tokens, output_tokens, cost_usd FROM runs WHERE run_id=?",
        (run_id,),
    ).fetchone()
    con.close()
    if not row:
        return {"status": "unknown", "in": 0, "cached": 0, "out": 0, "cost": 0.0}
    return {"status": row[0], "in": row[1], "cached": row[2], "out": row[3], "cost": row[4]}


def main():
    ap = argparse.ArgumentParser()
    ap.add_argument("--backend", default="native")
    ap.add_argument("--model", default="local/myharness-sys1")
    ap.add_argument("--repomap", action="store_true", default=True)
    ap.add_argument("--no-repomap", dest="repomap", action="store_false")
    ap.add_argument("--max-usd", default="0.25")
    args = ap.parse_args()

    tasks = json.loads(SUITE_PATH.read_text())
    passed = 0
    total_wall = 0.0
    total_in = 0
    total_cached = 0
    total_out = 0
    total_cost = 0.0

    print(f"Suite: {len(tasks)} tasks | backend={args.backend} | model={args.model} | repomap={args.repomap}\n")
    print(f"{'TASK':<24} {'PASS':<6} {'WALL':>6} {'IN':>7} {'CACHE%':>7} {'OUT':>5} {'COST':>8}")
    print("-" * 70)

    for t in tasks:
        cmd = [
            str(HARNESS_BIN), "run",
            "--backend", args.backend,
            "--model", args.model,
            "--sandbox", "read-only",
            "--max-usd", args.max_usd,
            "--quiet",
            "--prompt", t["prompt"],
        ]
        if args.repomap:
            cmd.append("--repomap")

        t0 = time.time()
        p = subprocess.run(cmd, cwd=ROOT, text=True, capture_output=True)
        wall = time.time() - t0

        m = re.search(r"(run-[a-f0-9]{8})", p.stdout + p.stderr)
        rid = m.group(1) if m else ""
        metrics = get_run_metrics(rid) if rid else {"status": "err", "in": 0, "cached": 0, "out": 0, "cost": 0.0}
        text = get_final_text(rid).lower() if rid else ""

        ok = metrics["status"] == "completed" and any(k.lower() in text for k in t["must_contain_any"])
        if ok:
            passed += 1
        total_wall += wall
        total_in += metrics["in"]
        total_cached += metrics["cached"]
        total_out += metrics["out"]
        total_cost += metrics["cost"]

        hit = (100.0 * metrics["cached"] / metrics["in"]) if metrics["in"] > 0 else 0.0
        print(f"{t['id']:<24} {'PASS' if ok else 'FAIL':<6} {wall:>5.1f}s {metrics['in']:>7} {hit:>6.1f}% {metrics['out']:>5} ${metrics['cost']:>7.4f}")

    avg_hit = (100.0 * total_cached / total_in) if total_in > 0 else 0.0
    print("-" * 70)
    print(f"SUMMARY: pass@1={passed}/{len(tasks)} ({100*passed/len(tasks):.0f}%) | wall={total_wall:.1f}s | in={total_in} ({avg_hit:.1f}% cached) | out={total_out} | total=${total_cost:.4f}")


if __name__ == "__main__":
    main()
