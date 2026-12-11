"""Scores after lab runs: user feedback through genai.score() (OTLP logs) and ticket outcomes through POST /v1/scores."""

from __future__ import annotations

import labkit  # noqa: F401  # first: puts the tool directory on sys.path (no conftest.py, see labkit)
import base64
import json
import random
from concurrent.futures import ThreadPoolExecutor

import lab_labels
import mock_lab
import pytest
from labkit import LAB_LABELS, Receiver, _any, clean_env, lab_env, label_lines, run_mock
from test_lab_scenarios import LEAK_WORDS

APPS = {"kefu": "cs-agent-lab", "order": "order-ops-agent-lab"}

# Seeds picked so that the 80% / 50% / 30% draws come out as named (the draw follows the whole run's use of the rng).
CASES = [
    # name, profile, force, seed, extra env
    ("kefu-angry", "kefu", "tone=angry", 1, {}),
    ("kefu-angry-off", "kefu", "tone=angry", 1, {"MOCK_LAB_SCORE_RATE": "0"}),
    ("kefu-satisfied", "kefu", "tone=satisfied", 2, {}),
    ("kefu-satisfied-miss", "kefu", "tone=satisfied", 1, {}),
    ("kefu-neutral", "kefu", "tone=neutral", 1, {}),
    ("order-loop", "order", "scenario=loop_max_steps", 5, {}),
    ("order-loop-miss", "order", "scenario=loop_max_steps", 1, {}),
    ("order-loop-off", "order", "scenario=loop_max_steps", 5, {"MOCK_LAB_SCORE_RATE": "0"}),
    ("order-normal", "order", "scenario=normal", 5, {}),
]


def _run(case, base):
    name, profile, force, seed, extra = case
    receiver = Receiver()
    try:
        proc = run_mock(["--profile", profile, "--once", "--lab-force", force], receiver=receiver,
                        env=lab_env(base / name / "labels", seed, MOCK_APP_SUFFIX="-lab", **extra))
        with receiver.lock:
            requests = list(receiver.requests)
    finally:
        receiver.close()
    return name, {"profile": profile, "proc": proc, "requests": requests, "labels": label_lines(proc.stdout)}


@pytest.fixture(scope="module")
def runs(tmp_path_factory):
    base = tmp_path_factory.mktemp("score-runs")
    with ThreadPoolExecutor(max_workers=6) as ex:
        return dict(ex.map(lambda c: _run(c, base), CASES))


def label(run) -> dict:
    assert run["proc"].returncode == 0, run["proc"].stderr[-3000:]
    assert len(run["labels"]) == 1
    return json.loads(run["labels"][0])


def log_records(run) -> list[dict]:
    from opentelemetry.proto.collector.logs.v1.logs_service_pb2 import ExportLogsServiceRequest

    out = []
    for r in run["requests"]:
        if r["path"] != "/v1/logs":
            continue
        req = ExportLogsServiceRequest()
        req.ParseFromString(r["body"])
        for rl in req.resource_logs:
            res = {kv.key: _any(kv.value) for kv in rl.resource.attributes}
            for sl in rl.scope_logs:
                for lr in sl.log_records:
                    out.append({"resource": res, "event_name": lr.event_name, "trace_id": lr.trace_id.hex(),
                                "span_id": lr.span_id.hex(), "attrs": {kv.key: _any(kv.value) for kv in lr.attributes},
                                "kinds": {kv.key: kv.value.WhichOneof("value") for kv in lr.attributes}})
    return out


def score_posts(run) -> list[dict]:
    return [r for r in run["requests"] if r["path"] == "/v1/scores"]


# ---------------------------------------------------------------------------
# cs-agent-lab: user_feedback through genai.score()
# ---------------------------------------------------------------------------


def test_angry_run_sends_negative_feedback_through_the_sdk(runs):
    run = runs["kefu-angry"]
    lab = label(run)
    assert lab["v"] == 2
    assert lab["expect"]["scores"] == [{"name": "user_feedback", "label": "false", "source": "feedback", "entry": "otlp", "delay_s": 0}]
    (rec,) = log_records(run)
    assert rec["event_name"] == "gen_ai.evaluation.result"
    assert rec["resource"]["service.name"] == APPS["kefu"]
    # Sent after the run with the saved trace ID, outside any span: a run-level score without a span ID.
    assert rec["trace_id"] == lab["trace_id"] and rec["span_id"] == ""
    a = rec["attrs"]
    assert a["gen_ai.evaluation.name"] == "user_feedback"
    assert rec["kinds"]["gen_ai.evaluation.score.value"] == "bool_value" and a["gen_ai.evaluation.score.value"] is False
    assert a["flashcat.score.subject_type"] == "run" and a["flashcat.score.source"] == "feedback"
    assert a["gen_ai.conversation.id"] == lab["session_id"]
    assert score_posts(run) == []


def test_satisfied_run_sends_positive_feedback(runs):
    lab = label(runs["kefu-satisfied"])
    assert lab["expect"]["scores"] == [{"name": "user_feedback", "label": "true", "source": "feedback", "entry": "otlp", "delay_s": 0}]
    (rec,) = log_records(runs["kefu-satisfied"])
    assert rec["attrs"]["gen_ai.evaluation.score.value"] is True and rec["trace_id"] == lab["trace_id"]


@pytest.mark.parametrize("name", ["kefu-satisfied-miss", "kefu-neutral", "kefu-angry-off"])
def test_runs_without_feedback_send_nothing(runs, name):
    run = runs[name]
    assert label(run)["expect"]["scores"] == []
    assert not [r for r in run["requests"] if r["path"] in ("/v1/logs", "/v1/scores")]


def test_score_rate_zero_keeps_the_design(runs):
    on, off = label(runs["kefu-angry"]), label(runs["kefu-angry-off"])
    keys = ("scenario", "intent", "tone", "paste", "model", "input")
    assert {k: on[k] for k in keys} == {k: off[k] for k in keys}
    assert {k: v for k, v in on["expect"].items() if k != "scores"} == {k: v for k, v in off["expect"].items() if k != "scores"}


# ---------------------------------------------------------------------------
# order-ops-agent-lab: ticket_resolved through POST /v1/scores
# ---------------------------------------------------------------------------


def test_loop_run_posts_unresolved_ticket(runs):
    run = runs["order-loop"]
    lab = label(run)
    (sc,) = lab["expect"]["scores"]
    assert {k: sc[k] for k in ("name", "label", "source", "entry")} == \
        {"name": "ticket_resolved", "label": "false", "source": "outcome", "entry": "http"}
    assert 5 <= sc["delay_s"] <= 20
    assert lab["expect"]["max_steps_exit"] is True  # the run raised; the score was still sent
    (post,) = score_posts(run)
    h = post["headers"]
    assert h["authorization"] == "Basic " + base64.b64encode(b"test:test").decode()
    assert h["content-type"] == "application/json" and "traceparent" not in h
    body = json.loads(post["body"])
    assert body == {"scores": [{"trace_id": lab["trace_id"], "session_id": lab["session_id"], "app": APPS["order"], "env": "prod",
                                "name": "ticket_resolved", "value": False, "source": "outcome", "author": "ticket-system"}]}
    assert log_records(run) == []


def test_normal_run_posts_resolved_ticket(runs):
    run = runs["order-normal"]
    lab = label(run)
    (sc,) = lab["expect"]["scores"]
    assert sc["label"] == "true" and 5 <= sc["delay_s"] <= 20
    (post,) = score_posts(run)
    assert json.loads(post["body"])["scores"][0]["value"] is True


@pytest.mark.parametrize("name", ["order-loop-miss", "order-loop-off"])
def test_order_runs_without_outcome(runs, name):
    run = runs[name]
    assert label(run)["expect"]["scores"] == [] and score_posts(run) == []


def test_scores_reveal_no_design(runs):
    texts = []
    for run in runs.values():
        texts += [json.dumps(r["attrs"], ensure_ascii=False) for r in log_records(run)]
        texts += [p["body"].decode() for p in score_posts(run)]
    assert texts
    for t in texts:
        for word in LEAK_WORDS:
            assert word not in t, (word, t)


# ---------------------------------------------------------------------------
# Draws (pure)
# ---------------------------------------------------------------------------


def _design(profile, **kw):
    d = {"scenario": "normal", "tone": None}
    d.update(kw)
    return d


@pytest.mark.parametrize("profile, design, share, value", [
    ("kefu", {"tone": "angry"}, 0.8, False),
    ("kefu", {"tone": "frustrated"}, 0.8, False),
    ("kefu", {"tone": "satisfied"}, 0.5, True),
    ("kefu", {"tone": "neutral"}, 0.0, None),
    ("kefu", {"tone": "confused"}, 0.0, None),
    ("order", {"scenario": "normal"}, 0.3, True),
    ("order", {"scenario": "ctl_poll"}, 0.3, True),
    ("order", {"scenario": "loop_max_steps"}, 0.3, False),
])
@pytest.mark.parametrize("rate", [1.0, 0.5, 0.0])
def test_draw_shares_and_values(profile, design, share, value, rate):
    cfg = mock_lab.load_config(profile, env={"MOCK_LAB_SCORE_RATE": str(rate)})
    rng = random.Random(11)
    n = 20000
    drawn = [mock_lab.draw_scores(profile, _design(profile, **design), cfg, rng) for _ in range(n)]
    hits = [d[0] for d in drawn if d]
    assert abs(len(hits) / n - share * rate) <= 0.015
    for sc in hits:
        assert sc["value"] is value
        if profile == "order":
            assert 5 <= sc["delay_s"] <= 20 and sc["author"] == "ticket-system" and sc["entry"] == "http"
        else:
            assert sc["delay_s"] == 0 and sc["entry"] == "otlp"


@pytest.mark.parametrize("profile, design", [("kefu", {"tone": "angry"}), ("kefu", {"tone": "neutral"}), ("order", {})])
def test_draws_take_the_same_rng_steps_whatever_the_rate(profile, design):
    after = []
    for rate in ("0", "1"):
        cfg = mock_lab.load_config(profile, env={"MOCK_LAB_SCORE_RATE": rate})
        rng = random.Random(3)
        for _ in range(50):
            mock_lab.draw_scores(profile, _design(profile, **design), cfg, rng)
        after.append(rng.random())
    assert after[0] == after[1]


def test_rag_never_scores():
    cfg = mock_lab.load_config("rag", env={})
    rng = random.Random(1)
    state = rng.getstate()
    assert mock_lab.draw_scores("rag", {"scenario": "normal", "tone": None}, cfg, rng) == []
    assert rng.getstate() == state


def test_score_label_shape():
    assert mock_lab.score_label({"name": "ticket_resolved", "value": False, "source": "outcome", "entry": "http",
                                 "delay_s": 7.5, "author": "ticket-system"}) == \
        {"name": "ticket_resolved", "label": "false", "source": "outcome", "entry": "http", "delay_s": 7.5}


@pytest.mark.parametrize("raw, expected", [(None, 1.0), ("", 1.0), ("0", 0.0), ("0.25", 0.25), ("1", 1.0)])
def test_score_rate_setting(raw, expected):
    env = {} if raw is None else {"MOCK_LAB_SCORE_RATE": raw}
    assert mock_lab.load_config("kefu", env=env).score_rate == expected


@pytest.mark.parametrize("raw, message", [("1.5", "between 0 and 1"), ("-0.1", "between 0 and 1"), ("nan", "between 0 and 1"),
                                          ("x", "number")])
def test_bad_score_rate_rejected(raw, message):
    with pytest.raises(mock_lab.ConfigError, match=message):
        mock_lab.load_config("order", env={"MOCK_LAB_SCORE_RATE": raw})


def test_plan_counts_scores():
    cfg = mock_lab.load_config("kefu", env={})
    got = mock_lab.plan_counts("kefu", cfg, random.Random(5), 20000)["scores"]
    n = sum(got.values())
    assert n == 20000
    assert abs(got.get("user_feedback=false", 0) / n - 0.15 * 0.8) <= 0.015
    assert abs(got.get("user_feedback=true", 0) / n - 0.08 * 0.5) <= 0.015
    order = mock_lab.plan_counts("order", mock_lab.load_config("order", env={}), random.Random(5), 20000)["scores"]
    assert abs((order.get("ticket_resolved=true", 0) + order.get("ticket_resolved=false", 0)) / 20000 - 0.3) <= 0.015
    assert "scores" not in mock_lab.plan_counts("rag", mock_lab.load_config("rag", env={}), random.Random(5), 100)


# ---------------------------------------------------------------------------
# ScoreSender
# ---------------------------------------------------------------------------


def test_sender_url_and_auth_follow_the_sdk_settings():
    s = mock_lab.ScoreSender(env={"FLASHCAT_ENDPOINT": "http://ingest:4320/v1/traces", "FLASHCAT_API_KEY": "k:s"})
    assert s.url == "http://ingest:4320/v1/scores" and s.authorization == "Basic " + base64.b64encode(b"k:s").decode()
    s = mock_lab.ScoreSender(env={"OTEL_EXPORTER_OTLP_ENDPOINT": "http://ingest:4320/",
                                  "OTEL_EXPORTER_OTLP_HEADERS": "Authorization=Basic%20abc"})
    assert s.url == "http://ingest:4320/v1/scores" and s.authorization == "Basic abc"
    assert not mock_lab.ScoreSender(env={"FLASHCAT_ENDPOINT": "http://ingest:4320/otlp"}).available()


def test_sender_close_posts_pending_scores_at_once():
    receiver = Receiver()
    try:
        s = mock_lab.ScoreSender(env={"FLASHCAT_ENDPOINT": receiver.url + "/v1/traces", "FLASHCAT_API_KEY": "k:s"})
        import time

        s.send_later({"name": "ticket_resolved", "value": True}, 30)
        t0 = time.monotonic()
        s.close()
        assert time.monotonic() - t0 < 5
        with receiver.lock:
            assert [r["path"] for r in receiver.requests] == ["/v1/scores"]
    finally:
        receiver.close()


# ---------------------------------------------------------------------------
# lab_labels.py
# ---------------------------------------------------------------------------


def _row(i, scores, *, forced=False, version=2):
    expect = {"spans": 4}
    if scores is not None:
        expect["scores"] = scores
    return {"v": version, "ts": f"2026-11-29T10:00:{i:02d}.000+08:00", "app": "cs-agent-lab", "trace_id": f"{i:032x}",
            "forced": forced, "scenario": "normal", "tone": "angry", "expect": expect}


FB_FALSE = {"name": "user_feedback", "label": "false", "source": "feedback", "entry": "otlp", "delay_s": 0}
FB_TRUE = dict(FB_FALSE, label="true")


def test_stats_scores_dimension():
    rows = [_row(1, [FB_FALSE]), _row(2, []), _row(3, [FB_TRUE]), _row(4, []), _row(5, [FB_FALSE], forced=True),
            _row(6, None, version=1)]
    (day,) = lab_labels.stats(rows)
    assert day["runs"] == 5 and day["forced_excluded"] == 1
    # v1 labels have no expect.scores and are left out of this dimension only.
    assert day["dims"]["scores"] == {"none": {"n": 2, "share": 0.5}, "user_feedback=false": {"n": 1, "share": 0.25},
                                     "user_feedback=true": {"n": 1, "share": 0.25}}
    assert "scores" not in lab_labels.stats([_row(1, None, version=1)])[0]["dims"]


def test_ids_where_scores(tmp_path):
    rows = [_row(1, [FB_FALSE]), _row(2, []), _row(3, [FB_TRUE])]
    (tmp_path / "cs-agent-lab-20261129.jsonl").write_text("".join(json.dumps(r) + "\n" for r in rows))

    def ids(*where):
        import subprocess
        import sys

        args = [x for w in where for x in ("--where", w)]
        p = subprocess.run([sys.executable, str(LAB_LABELS), "ids", "--dir", str(tmp_path), *args], env=clean_env(),
                           capture_output=True, text=True, timeout=60)
        assert p.returncode == 0, p.stderr
        return p.stdout.split()

    assert ids("expect.scores.name=user_feedback") == [f"{1:032x}", f"{3:032x}"]
    assert ids("expect.scores.name=user_feedback", "expect.scores.label=false") == [f"{1:032x}"]
    assert ids("expect.scores=[]") == [f"{2:032x}"]
    assert ids("expect.scores.entry=http") == []
