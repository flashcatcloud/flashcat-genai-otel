"""lab_labels.py: stats counts exclude forced runs; ids filters by field."""

from __future__ import annotations

import labkit  # noqa: F401  # first: puts the tool directory on sys.path (no conftest.py, see labkit)
import json
import subprocess
import sys

import lab_labels
from labkit import LAB_LABELS, clean_env


def row(i: int, scenario: str, *, forced: bool = False, day: str = "2026-11-28", app: str = "order-ops-agent-lab", **extra) -> dict:
    r = {"v": 1, "ts": f"{day}T10:00:{i:02d}.000+08:00", "app": app, "env": "prod", "profile": "order",
         "trace_id": f"{i:032x}", "root_span_id": f"{i:016x}", "seq": i, "forced": forced, "scenario": scenario,
         "control": scenario.startswith("ctl_"), "intent": None, "tone": None, "paste": None, "gap": False, "gap_topic": None,
         "answer_kind": "normal", "kb_topic": None, "model": "deepseek-flash", "input": "…",
         "expect": {"max_steps_exit": scenario == "loop_max_steps"}}
    r.update(extra)
    return r


def write_fixture(tmp_path):
    rows = [row(1, "normal"), row(2, "normal"), row(3, "loop_max_steps"), row(4, "ctl_poll"),
            row(5, "loop_max_steps", forced=True), row(6, "normal", day="2026-11-29")]
    (tmp_path / "order-ops-agent-lab-20261128.jsonl").write_text("".join(json.dumps(r) + "\n" for r in rows[:5]) + "not json\n")
    (tmp_path / "order-ops-agent-lab-20261129.jsonl").write_text(json.dumps(rows[5]) + "\n")
    (tmp_path / "cs-agent-lab-20261128.jsonl").write_text(json.dumps(row(7, "retry_error", app="cs-agent-lab")) + "\n")
    return rows


def run_tool(*args) -> subprocess.CompletedProcess:
    return subprocess.run([sys.executable, str(LAB_LABELS), *args], env=clean_env(), capture_output=True, text=True, timeout=60)


def test_stats_counts_and_excludes_forced(tmp_path):
    write_fixture(tmp_path)
    p = run_tool("stats", "--dir", str(tmp_path), "--app", "order-ops-agent-lab")
    assert p.returncode == 0, p.stderr
    assert "skipped 1 malformed" in p.stderr
    days = [json.loads(line) for line in p.stdout.splitlines()]
    assert [d["day"] for d in days] == ["2026-11-28", "2026-11-29"]
    first = days[0]
    assert first["runs"] == 4 and first["forced_excluded"] == 1
    assert first["dims"]["scenario"] == {"ctl_poll": {"n": 1, "share": 0.25}, "loop_max_steps": {"n": 1, "share": 0.25},
                                         "normal": {"n": 2, "share": 0.5}}
    assert first["dims"]["control"] == {"false": {"n": 3, "share": 0.75}, "true": {"n": 1, "share": 0.25}}
    assert "intent" not in first["dims"]
    assert days[1]["runs"] == 1


def test_ids_filters(tmp_path):
    write_fixture(tmp_path)
    p = run_tool("ids", "--dir", str(tmp_path), "--where", "scenario=loop_max_steps")
    assert p.returncode == 0, p.stderr
    assert p.stdout.split() == [f"{3:032x}", f"{5:032x}"]
    p = run_tool("ids", "--dir", str(tmp_path), "--where", "scenario=loop_max_steps", "--exclude-forced")
    assert p.stdout.split() == [f"{3:032x}"]
    p = run_tool("ids", "--dir", str(tmp_path), "--where", "expect.max_steps_exit=true", "--where", "forced=false")
    assert p.stdout.split() == [f"{3:032x}"]
    p = run_tool("ids", "--dir", str(tmp_path), "--app", "cs-agent-lab", "--where", "scenario=retry_error")
    assert p.stdout.split() == [f"{7:032x}"]


def test_explicit_files_and_day_filter(tmp_path):
    write_fixture(tmp_path)
    p = run_tool("ids", "--dir", str(tmp_path), "--day", "20261129", "--where", "scenario=normal")
    assert p.stdout.split() == [f"{6:032x}"]
    p = run_tool("ids", str(tmp_path / "cs-agent-lab-20261128.jsonl"), "--where", "intent=null")
    assert p.stdout.split() == [f"{7:032x}"]


def test_stats_function_shares():
    rows = [row(1, "normal"), row(2, "ctl_poll"), row(3, "normal", forced=True)]
    out = lab_labels.stats(rows)
    assert out[0]["runs"] == 2 and out[0]["dims"]["scenario"]["normal"] == {"n": 1, "share": 0.5}
