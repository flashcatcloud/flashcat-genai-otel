"""Label files: daily rotation with an injected clock, retention, appending after a restart, unwritable directories."""

from __future__ import annotations

import labkit  # noqa: F401  # first: puts the tool directory on sys.path (no conftest.py, see labkit)
import datetime as dt
import json
import logging

import mock_lab

TZ = dt.timezone(dt.timedelta(hours=8))


class Clock:
    def __init__(self, t: dt.datetime) -> None:
        self.t = t

    def __call__(self) -> dt.datetime:
        return self.t


def test_rotates_daily_and_appends_after_restart(tmp_path):
    clock = Clock(dt.datetime(2026, 11, 28, 23, 59, 58, tzinfo=TZ))
    w = mock_lab.LabelWriter(tmp_path, "cs-agent-lab", 30, clock)
    assert w.write(json.dumps({"seq": 1}), clock().date())
    clock.t = dt.datetime(2026, 11, 29, 0, 0, 1, tzinfo=TZ)
    assert w.write(json.dumps({"seq": 2}), clock().date())
    assert (tmp_path / "cs-agent-lab-20261128.jsonl").read_text().splitlines() == ['{"seq": 1}']
    assert (tmp_path / "cs-agent-lab-20261129.jsonl").read_text().splitlines() == ['{"seq": 2}']

    restarted = mock_lab.LabelWriter(tmp_path, "cs-agent-lab", 30, clock)
    restarted.write(json.dumps({"seq": 1}), clock().date())
    assert (tmp_path / "cs-agent-lab-20261129.jsonl").read_text().splitlines() == ['{"seq": 2}', '{"seq": 1}']


def test_deletes_only_this_apps_expired_files(tmp_path):
    keep = {
        "cs-agent-lab-20261029.jsonl",  # 30 days old: kept
        "cs-agent-lab-20261128.jsonl",
        "cs-agent-lab-old-20200101.jsonl",  # another app whose name starts with ours
        "kb-qa-agent-lab-20200101.jsonl",  # another app
        "cs-agent-lab-20200101.jsonl.bak",  # not a label file name
        "notes.txt",
    }
    expired = {"cs-agent-lab-20261028.jsonl", "cs-agent-lab-20200101.jsonl"}
    for name in keep | expired:
        (tmp_path / name).write_text("x\n")
    mock_lab.LabelWriter(tmp_path, "cs-agent-lab", 30, Clock(dt.datetime(2026, 11, 28, 10, tzinfo=TZ)))
    assert {p.name for p in tmp_path.iterdir()} == keep


def test_cleanup_runs_again_when_the_day_changes(tmp_path):
    (tmp_path / "order-ops-agent-lab-20261027.jsonl").write_text("x\n")
    clock = Clock(dt.datetime(2026, 11, 26, 10, tzinfo=TZ))
    w = mock_lab.LabelWriter(tmp_path, "order-ops-agent-lab", 30, clock)
    assert (tmp_path / "order-ops-agent-lab-20261027.jsonl").exists()
    clock.t = dt.datetime(2026, 11, 28, 0, 0, 5, tzinfo=TZ)
    w.write("{}", clock().date())
    assert not (tmp_path / "order-ops-agent-lab-20261027.jsonl").exists()


def test_unwritable_directory_is_logged_not_raised(tmp_path, caplog):
    blocker = tmp_path / "file"
    blocker.write_text("not a directory")
    caplog.set_level(logging.ERROR, logger="mock.lab")
    w = mock_lab.LabelWriter(blocker / "labels", "kb-qa-agent-lab", 30)
    assert w.write("{}", dt.date.today()) is False
    assert any("lab labels: cannot" in r.getMessage() for r in caplog.records)
