"""Read the lab label files written by mock_traffic.py (MOCK_LAB=1). Standard library only.

    python lab_labels.py stats [--dir DIR] [--app APP] [--day YYYYMMDD]... [FILE...]
        One JSON line per application and day: number of runs and, for each design dimension, the count and share of
        each value. Runs pinned with --lab-force (forced=true) are excluded and reported as `forced_excluded`.
        The `scores` dimension counts the scores of each run as `<name>=<label>` (`none` for a run without scores),
        over the runs whose labels have expect.scores (format v2).

    python lab_labels.py ids --where KEY=VALUE [--where ...] [--dir DIR] [--app APP] [--day YYYYMMDD]... [FILE...]
        Print the trace_id of every matching run, one per line. KEY is a label field or expect.<field>; values compare
        as text, with true/false/null for booleans and empty values. A key that goes through a list matches when any
        element matches, e.g. expect.scores.name=user_feedback. --exclude-forced drops forced runs.

Without FILE arguments the files are `<app>-<YYYYMMDD>.jsonl` under --dir (default: labels/ next to this script).
"""

from __future__ import annotations

import argparse
import json
import re
import sys
from collections import Counter, defaultdict
from pathlib import Path

DIMENSIONS = ("scenario", "control", "intent", "tone", "paste", "gap", "gap_topic", "answer_kind", "kb_topic", "model")
_NAME = re.compile(r"^(?P<app>.+)-(?P<day>\d{8})\.jsonl$")


def _text(v) -> str:
    if v is None:
        return "null"
    if isinstance(v, bool):
        return "true" if v else "false"
    if isinstance(v, (list, dict)):
        return json.dumps(v, ensure_ascii=False)
    return str(v)


def label_files(directory: Path, app: str | None, days: list[str] | None) -> list[Path]:
    out = []
    for p in sorted(directory.glob("*.jsonl")):
        m = _NAME.match(p.name)
        if not m or (app and m.group("app") != app) or (days and m.group("day") not in days):
            continue
        out.append(p)
    return out


def read_rows(files: list[Path]) -> list[dict]:
    rows, bad = [], 0
    for p in files:
        with open(p, encoding="utf-8") as f:
            for line in f:
                line = line.strip()
                if not line:
                    continue
                try:
                    row = json.loads(line)
                except ValueError:
                    bad += 1
                    continue
                if isinstance(row, dict):
                    rows.append(row)
                else:
                    bad += 1
    if bad:
        print(f"skipped {bad} malformed line(s)", file=sys.stderr)
    return rows


def _scores(row: dict) -> list[str] | None:
    """`<name>=<label>` for each score of a run, ["none"] without scores, None for labels without expect.scores."""
    expect = row.get("expect")
    scores = expect.get("scores") if isinstance(expect, dict) else None
    if not isinstance(scores, list):
        return None
    keys = [f"{_text(s.get('name'))}={_text(s.get('label'))}" for s in scores if isinstance(s, dict)]
    return keys or ["none"]


def stats(rows: list[dict]) -> list[dict]:
    groups: dict[tuple, list[dict]] = defaultdict(list)
    for r in rows:
        groups[(r.get("app"), str(r.get("ts", ""))[:10])].append(r)
    out = []
    for (app, day), items in sorted(groups.items(), key=lambda kv: (str(kv[0][0]), kv[0][1])):
        kept = [r for r in items if not r.get("forced")]
        n = len(kept)
        dims = {}
        for d in DIMENSIONS:
            c = Counter(_text(r.get(d)) for r in kept if r.get(d) is not None)
            if c:
                dims[d] = {v: {"n": k, "share": round(k / n, 4)} for v, k in sorted(c.items())}
        scored = [keys for keys in map(_scores, kept) if keys is not None]
        if scored:
            c = Counter(k for keys in scored for k in keys)
            dims["scores"] = {v: {"n": k, "share": round(k / len(scored), 4)} for v, k in sorted(c.items())}
        out.append({"app": app, "day": day, "runs": n, "forced_excluded": len(items) - n, "dims": dims})
    return out


def _values(row: dict, key: str) -> list:
    """Every value at `key`. A list on the way fans out over its elements; a list at the end is also one value."""
    values: list = [row]
    for part in key.split("."):
        nxt: list = []
        for v in values:
            if isinstance(v, dict):
                nxt.append(v.get(part))
            elif isinstance(v, list):
                nxt.extend(x.get(part) for x in v if isinstance(x, dict))
            else:
                nxt.append(None)
        values = nxt
    out = []
    for v in values:
        out.append(v)
        if isinstance(v, list):
            out.extend(v)
    return out or [None]


def ids(rows: list[dict], where: list[tuple[str, str]], exclude_forced: bool = False) -> list[str]:
    out = []
    for r in rows:
        if exclude_forced and r.get("forced"):
            continue
        if all(any(_text(x) == v for x in _values(r, k)) for k, v in where):
            out.append(str(r.get("trace_id")))
    return out


def main(argv: list[str] | None = None) -> int:
    ap = argparse.ArgumentParser(description=__doc__, formatter_class=argparse.RawDescriptionHelpFormatter)
    sub = ap.add_subparsers(dest="cmd", required=True)
    for name in ("stats", "ids"):
        p = sub.add_parser(name)
        p.add_argument("files", nargs="*", type=Path, help="label files; default: the files under --dir")
        p.add_argument("--dir", type=Path, default=Path(__file__).resolve().parent / "labels")
        p.add_argument("--app", help="only this application")
        p.add_argument("--day", action="append", help="only this day (YYYYMMDD); repeatable")
        if name == "ids":
            p.add_argument("--where", action="append", default=[], metavar="KEY=VALUE", help="filter; repeatable, all must match")
            p.add_argument("--exclude-forced", action="store_true", help="drop runs pinned with --lab-force")
    args = ap.parse_args(argv)
    files = args.files or label_files(args.dir, args.app, args.day)
    rows = read_rows(files)
    if args.files and args.app:
        rows = [r for r in rows if r.get("app") == args.app]
    if args.cmd == "stats":
        for item in stats(rows):
            print(json.dumps(item, ensure_ascii=False))
        return 0
    where = []
    for w in args.where:
        k, sep, v = w.partition("=")
        if not sep or not k:
            ap.error(f"--where expects KEY=VALUE, got {w!r}")
        where.append((k.strip(), v.strip()))
    for trace_id in ids(rows, where, args.exclude_forced):
        print(trace_id)
    return 0


if __name__ == "__main__":
    raise SystemExit(main())
