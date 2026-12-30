"""Experiment runner and experiment marks (contract §11): protocol against a fake platform, marks under concurrency,
task errors, content on the experiment span, datasets, return value mapping, the HTTP retry rules, deferred platform
evaluators and experiments on a running service."""

from __future__ import annotations

import json
import os
import socket
import subprocess
import sys
import textwrap
import threading
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer

import pytest

from flashcat.genai.version import __version__

PREFIX = "/api/n9e-plus/agentobs/"
TOKEN = "fct_test_token_value"
KEY = "fck_test:s3cret"
URL = "https://platform.example/agentobs/experiments/12"


class FakePlatform:
    """Answers the experiment API like the platform does and records every request."""

    def __init__(self) -> None:
        self.requests: list[dict] = []
        self.lock = threading.Lock()
        self.items = [{"item_key": f"it_{i:012x}", "input": {"question": f"q{i}"}, "expected_output": f"a{i}",
                       "expected_from": "", "expected_reviewed": True, "metadata": {"tags": [], "note": ""},
                       "version_added": 1} for i in range(1, 4)]
        self.created: dict[str, list] = {}
        self.page_cap = 1000
        self.queued: dict[str, list] = {}
        self.hints: list[str] = []
        self.deferred: set[str] = set()  # Platform evaluators that come back with mode deferred.
        self.tasks: list[dict] = []  # Deferred tasks created by record/add.
        self.eval_list_calls = 0
        self.on_eval_list = None  # Called with (platform, n) before the n-th eval/list answer.
        self.eval_list_status = 0  # Non-zero: eval/list answers with this HTTP status.
        self.skipped = 0  # Samples of the version that dataset/pull leaves out, such as expired ones.
        self.max_output = 262144  # max_item_bytes: record/add rejects a longer output.

    def finish_tasks(self, status: str, *ids: int) -> None:
        for t in self.tasks:
            if t["id"] in ids:
                t["status"] = status

    def queue(self, path: str, payload=None, status: int = 200, error: dict | None = None, err: str = "") -> None:
        if error is not None:
            payload = {"error": error}
        self.queued.setdefault(path, []).append((status, {"dat": payload, "err": err}))

    def paths(self) -> list[str]:
        return [r["path"] for r in self.requests]

    def bodies(self, path: str) -> list[dict]:
        return [r["body"] for r in self.requests if r["path"] == path]

    def handle(self, path: str, body: dict):
        if self.queued.get(path):
            return self.queued[path].pop(0)
        if path == "dataset/pull":
            items = self.created.get(body["name"], self.items)
            version = 1 if body["name"] in self.created else 3
            if body.get("version") not in (0, version):
                return 200, {"dat": {"error": {"code": "version_not_found", "message": "no such version"}}, "err": ""}
            limit = min(body["limit"], self.page_cap)
            start = (body["page"] - 1) * limit
            return 200, {"dat": {"dataset": {"id": 9 if body["name"] in self.created else 3, "app": body["app"],
                                             "name": body["name"], "unit": "run", "version": version,
                                             "items": len(items) + self.skipped, "description": "d"},
                                 "items": items[start:start + limit], "total": len(items),
                                 "has_more": start + limit < len(items)}, "err": ""}
        if path == "dataset/create":
            items = [{"item_key": f"it_{0xa00 + i:012x}", **it} for i, it in enumerate(body["items"])]
            self.created[body["name"]] = items
            return 200, {"dat": {"dataset": {"id": 9, "app": body["app"], "name": body["name"], "unit": body["unit"],
                                             "version": 1, "items": len(items), "description": body["description"]},
                                 "added": len(items), "skipped_duplicate": 0, "skipped_too_large": 0}, "err": ""}
        if path == "experiment/create":
            evs = [{"name": e["name"], "kind": e["kind"], "evaluator_id": 7 if e["kind"] == "platform" else 0,
                    "version": 3 if e["kind"] == "platform" else 0,
                    "mode": ("deferred" if e["name"] in self.deferred else "sync") if e["kind"] == "platform" else "local",
                    "data_type": ""} for e in body["evaluators"]]
            return 200, {"dat": {"experiment": {"id": 12, "status": "running", "app": body["app"]}, "url": URL,
                                 "evaluators": evs, "hints": self.hints}, "err": ""}
        if path == "experiment/evaluate":
            return 200, {"dat": {"score": {"name": body["evaluator"], "evaluator_id": 7, "version": 3,
                                           "data_type": "categorical", "value": None, "label": "relevant",
                                           "assessment": "pass", "explanation": "on topic", "status": "ok",
                                           "status_reason": "", "score_id": "s1"}}, "err": ""}
        if path == "experiment/record/add":
            rejected = []
            for i, r in enumerate(body["records"]):
                if len(json.dumps(r.get("output"), ensure_ascii=False).encode()) > self.max_output:
                    rejected.append({"index": i, "code": "output_too_large", "message": f"at most {self.max_output} bytes"})
                    continue
                if r["status"] == "ok":
                    for n in sorted(self.deferred):
                        self.tasks.append({"id": len(self.tasks) + 1, "item_key": r["item_key"], "run_index": r["run_index"],
                                           "evaluator": n, "status": "pending"})
            return 200, {"dat": {"accepted": len(body["records"]) - len(rejected), "duplicates": 0, "rejected": rejected,
                                 "scores_accepted": sum(len(r["evaluations"]) for r in body["records"]),
                                 "scores_rejected": []}, "err": ""}
        if path == "experiment/eval/list":
            self.eval_list_calls += 1
            if self.on_eval_list:
                self.on_eval_list(self, self.eval_list_calls)
            if self.eval_list_status:
                return self.eval_list_status, {"dat": None, "err": "not found"}
            counts = {k: sum(1 for t in self.tasks if t["status"] == k) for k in ("pending", "queued", "ok", "error", "skipped")}
            rows = [t for t in self.tasks if t["id"] > body["after_id"]
                    and (body["status"] != "done" or t["status"] in ("ok", "error", "skipped"))]
            items = []
            for t in rows[:body["limit"]]:
                item = {**t, "trace_id": "", "evaluator_id": 9, "version": 2, "status_reason": "", "data_type": "",
                        "value": None, "label": "", "assessment": "", "explanation": "", "score_id": "", "done_at": 0}
                if t["status"] == "ok":
                    item.update(data_type="boolean", value=1, label="true", assessment="pass", explanation="right tool")
                if t["status"] == "skipped":
                    item["status_reason"] = "experiment_only_span"
                items.append(item)
            return 200, {"dat": {"items": items, "counts": counts, "has_more": len(rows) > body["limit"],
                                 "server_time": 1764400035}, "err": ""}
        if path == "experiment/finish":
            return 200, {"dat": {"experiment": {"id": 12, "status": body["status"]},
                                 "summary": {"computed_at": 1, "final": False, "records": {"total": 6}}}, "err": ""}
        return 404, {"dat": None, "err": "not found"}


@pytest.fixture
def platform():
    fp = FakePlatform()

    class H(BaseHTTPRequestHandler):
        def log_message(self, *a):
            pass

        def do_POST(self):
            raw = self.rfile.read(int(self.headers.get("Content-Length", 0)))
            path = self.path[len(PREFIX):] if self.path.startswith(PREFIX) else self.path
            body = json.loads(raw.decode("utf-8"))
            with fp.lock:
                fp.requests.append({"path": path, "headers": {k.lower(): v for k, v in self.headers.items()}, "body": body})
                status, reply = fp.handle(path, body)
            data = json.dumps(reply).encode()
            self.send_response(status)
            self.send_header("Content-Type", "application/json")
            self.send_header("Content-Length", str(len(data)))
            self.end_headers()
            self.wfile.write(data)

    srv = ThreadingHTTPServer(("127.0.0.1", 0), H)
    threading.Thread(target=srv.serve_forever, daemon=True).start()
    fp.url = f"http://127.0.0.1:{srv.server_address[1]}"
    yield fp
    srv.shutdown()


@pytest.fixture
def no_proxy(monkeypatch):
    for k in list(os.environ):
        if "proxy" in k.lower() or k.startswith(("FLASHCAT_", "OTEL_")):
            monkeypatch.delenv(k, raising=False)


def run_py(code: str, env: dict) -> tuple[dict, str]:
    full_env = {k: v for k, v in os.environ.items() if not k.startswith(("OTEL_", "FLASHCAT_")) and "proxy" not in k.lower()}
    full_env.update(env)
    p = subprocess.run([sys.executable, "-c", textwrap.dedent(code)], env=full_env, capture_output=True, text=True, timeout=120)
    if p.returncode != 0:
        raise AssertionError(f"script failed:\nSTDOUT:{p.stdout}\nSTDERR:{p.stderr}")
    last = [line for line in p.stdout.splitlines() if line.startswith("RESULT:")]
    return (json.loads(last[-1][len("RESULT:"):]) if last else {}), p.stderr


def env_for(platform, collector=None, **extra) -> dict:
    env = {"FLASHCAT_PLATFORM_URL": platform.url, "FLASHCAT_USER_TOKEN": TOKEN, "FLASHCAT_ENVIRONMENT": "exp-test"}
    if collector is not None:
        env.update(FLASHCAT_ENDPOINT=collector.url + "/v1/traces", FLASHCAT_API_KEY=KEY)
    env.update(extra)
    return env


HEAD = """
import json, sys, threading
from flashcat import genai
genai.init(service_name="order-ops-agent", metrics=False, instrumentations=[])
from flashcat.genai import experiments as fx
from flashcat.genai.experiments import _client, _runner
_client.BACKOFF_S = (0, 0, 0)
_runner.REPORT_INTERVAL_S = 1e9
"""


def rows_out() -> str:
    return """
def rows(res):
    return [{"item_key": r.item_key, "run_index": r.run_index, "trace_id": r.trace_id, "span_id": r.span_id,
             "output": r.output, "error": r.error, "duration_ms": r.duration_ms,
             "evals": {k: {"assessment": v.assessment, "status": v.status, "status_reason": v.status_reason,
                           "label": v.label, "value": v.value, "data_type": v.data_type, "error": v.error}
                       for k, v in r.evaluations.items()}} for r in res.rows]
"""


def experiment_spans(collector) -> list[dict]:
    return [s for s in collector.spans() if s["attrs"].get("flashcat.span.kind") == "experiment"]


# ---------------------------------------------------------------------------
# Protocol: order of calls and the fields of every request (contract §11, the five steps)
# ---------------------------------------------------------------------------


def test_protocol_order_and_fields(platform, collector):
    platform.page_cap = 2  # Two pull pages; the second must pin the version the first returned.
    platform.hints = ["this app also has production traffic under exp-test"]
    out, err = run_py(HEAD + rows_out() + """
_runner.RECORD_BATCH = 4
ds = fx.pull_dataset("order-regression")

def task(input_data, config):
    q = input_data["question"]
    return "wrong" if q == "q3" else "a" + q[1:]

def exact_match(input_data, output_data, expected_output):
    return output_data == expected_output

def overall(inputs, outputs, expected_outputs, evaluations):
    assert len(inputs) == 6 and len(evaluations["exact_match"]) == 6
    return 0.5

exp = fx.experiment(name="retry-fix", task=task, dataset=ds,
                    evaluators=[exact_match, fx.RemoteEvaluator("answer_relevance")],
                    summary_evaluators=[overall], config={"prompt": "v2"})
from opentelemetry import trace
with genai.session(conversation_id="c-outer"), trace.get_tracer("app").start_as_current_span("caller"):
    res = exp.run(runs=2)  # jobs=1 runs on this thread: the caller's span and session must not leak in.
genai.flush()
print("RESULT:" + json.dumps({"rows": rows(res), "url": exp.url, "id": exp.id, "summary": res.summary,
                              "ds": [ds.id, ds.version, len(ds.records)],
                              "sum": {k: v.value for k, v in res.summary_evaluations.items()}}))
""", env_for(platform, collector))

    ev, rec = "experiment/evaluate", "experiment/record/add"
    assert platform.paths() == ["dataset/pull", "dataset/pull", "experiment/create",
                                ev, ev, ev, ev, rec, ev, ev, rec, "experiment/finish"]
    for r in platform.requests:
        assert r["headers"]["x-user-token"] == TOKEN
        assert r["headers"]["content-type"] == "application/json"
        assert r["headers"]["user-agent"].startswith("flashcat-genai-otel-python/")

    pulls = platform.bodies("dataset/pull")
    assert pulls[0] == {"app": "order-ops-agent", "name": "order-regression", "version": 0, "page": 1, "limit": 500}
    assert pulls[1] == {"app": "order-ops-agent", "name": "order-regression", "version": 3, "page": 2, "limit": 500}
    assert out["ds"] == [3, 3, 3]

    create = platform.bodies("experiment/create")[0]
    code_ref = create.pop("code_ref")
    assert isinstance(code_ref, str)
    assert create == {"app": "order-ops-agent", "env": "exp-test", "dataset_id": 3, "dataset_version": 3,
                      "name": "retry-fix", "description": "", "config": {"prompt": "v2"}, "sdk": f"python/{__version__}",
                      "runs": 2, "items": 3,
                      "evaluators": [{"name": "exact_match", "kind": "local"}, {"name": "answer_relevance", "kind": "platform"}]}

    # Records run in dataset order, each sample `runs` times, and every record is a new trace rooted at the experiment span.
    spans = experiment_spans(collector)
    assert len(spans) == 6 and all(s["parent"] == "" for s in spans)
    assert len({s["trace_id"] for s in spans}) == 6
    by_key = {(s["attrs"]["flashcat.dataset.item_id"], s["attrs"]["flashcat.experiment.run_index"]): s for s in spans}
    keys = [(f"it_{i:012x}", n) for i in range(1, 4) for n in (1, 2)]
    assert [(r["item_key"], r["run_index"]) for r in out["rows"]] == keys
    for r in out["rows"]:
        s = by_key[(r["item_key"], r["run_index"])]
        assert (r["trace_id"], r["span_id"]) == (s["trace_id"], s["span_id"])
        a = s["attrs"]
        assert a["flashcat.experiment.id"] == "12" and a["flashcat.experiment.name"] == "retry-fix"
        assert a["flashcat.dataset.name"] == "order-regression" and a["flashcat.genai.root"] is True
        assert "gen_ai.conversation.id" not in a
        assert json.loads(a["gen_ai.input.messages"])[0]["parts"][0]["content"] == json.dumps({"question": "q" + r["item_key"][-1]})
        assert json.loads(a["gen_ai.output.messages"])[0]["parts"][0]["content"] == r["output"]

    evals = platform.bodies(ev)
    assert [(b["item_key"], b["run_index"]) for b in evals] == keys
    for b, r in zip(evals, out["rows"]):
        assert b == {"experiment_id": 12, "item_key": r["item_key"], "run_index": r["run_index"], "trace_id": r["trace_id"],
                     "span_id": r["span_id"], "evaluator": "answer_relevance",
                     "input": {"question": "q" + r["item_key"][-1]}, "output": r["output"]}

    batches = platform.bodies(rec)
    assert [len(b["records"]) for b in batches] == [4, 2] and all(b["experiment_id"] == 12 for b in batches)
    records = [x for b in batches for x in b["records"]]
    for x, r in zip(records, out["rows"]):
        assert set(x) == {"item_key", "run_index", "trace_id", "span_id", "status", "error", "duration_ms", "evaluations"}
        assert (x["item_key"], x["run_index"], x["trace_id"], x["span_id"]) == (r["item_key"], r["run_index"], r["trace_id"], r["span_id"])
        assert x["status"] == "ok" and x["error"] == "" and isinstance(x["duration_ms"], int) and x["duration_ms"] >= 0
        passed = r["output"] != "wrong"
        # Local results only: the platform writes the remote ones itself.
        assert x["evaluations"] == [{"name": "exact_match", "data_type": "boolean", "value": passed, "label": "",
                                     "assessment": "pass" if passed else "fail", "explanation": "", "error": ""}]
        assert r["evals"]["answer_relevance"]["label"] == "relevant" and r["evals"]["answer_relevance"]["status"] == "ok"

    # No deferred evaluator: the finish body has no wait_seconds and unevaluated.
    assert platform.bodies("experiment/finish") == [{"experiment_id": 12, "status": "finished", "error": "",
                                                     "summary_evaluations": [{"name": "overall", "value": 0.5, "label": "",
                                                                              "assessment": "", "explanation": ""}]}]
    assert out["url"] == URL and out["id"] == 12 and out["summary"]["records"]["total"] == 6 and out["sum"] == {"overall": 0.5}
    assert "this app also has production traffic under exp-test" in err
    assert "content capture is off" in err
    assert "exact_match (local): pass 4/6 (66.7%), errors 0" in err
    assert "answer_relevance (platform): pass 6/6 (100.0%)" in err and URL in err
    assert TOKEN not in err and "deferred" not in err and "experiment/eval/list" not in platform.paths()


# ---------------------------------------------------------------------------
# Marks under concurrency: with jobs=4, every span carries only its own record's marks
# ---------------------------------------------------------------------------


def test_marks_stay_with_their_record_with_jobs_4(platform):
    platform.items.append({"item_key": "it_000000000004", "input": {"question": "q4"}, "expected_output": None})
    out, _ = run_py("""
import json, threading
from opentelemetry import trace
from opentelemetry.sdk.trace import TracerProvider
from opentelemetry.sdk.trace.export import SimpleSpanProcessor
from opentelemetry.sdk.trace.export.in_memory_span_exporter import InMemorySpanExporter
from opentelemetry.sdk.resources import Resource
mem = InMemorySpanExporter()
tp = TracerProvider(resource=Resource.create({"service.name": "order-ops-agent"}))
tp.add_span_processor(SimpleSpanProcessor(mem))
trace.set_tracer_provider(tp)
from flashcat import genai
genai.init(service_name="order-ops-agent", metrics=False, instrumentations=[], exporter="none")
from flashcat.genai import experiments as fx
from flashcat.genai.experiments import _runner
_runner.REPORT_INTERVAL_S = 1e9
tr = trace.get_tracer("app")
barrier = threading.Barrier(4, timeout=20)

@genai.tool("lookup")
def lookup(q):
    with tr.start_as_current_span("db"):
        barrier.wait()  # All four records have open spans at the same time.
    return q

@genai.agent("kefu")
def answer(q):
    with tr.start_as_current_span("app-step"):
        barrier.wait()
        return lookup(q)

ds = fx.pull_dataset("order-regression")
exp = fx.experiment(name="concurrency", task=lambda inp, cfg: answer(inp["question"]), dataset=ds)
with genai.session(conversation_id="c-outer"), tr.start_as_current_span("caller"):
    res = exp.run(jobs=4)
with tr.start_as_current_span("after"):
    pass
spans = [{"name": s.name, "trace": format(s.context.trace_id, "032x"), "span": format(s.context.span_id, "016x"),
          "parent": format(s.parent.span_id, "016x") if s.parent else "", "attrs": dict(s.attributes)}
         for s in mem.get_finished_spans()]
print("RESULT:" + json.dumps({"spans": spans, "errors": [r.error for r in res.rows]}, default=str))
""", env_for(platform))
    assert out["errors"] == ["", "", "", ""]
    spans = out["spans"]
    traces: dict[str, list] = {}
    for s in spans:
        traces.setdefault(s["trace"], []).append(s)
    exp_traces = {t: ss for t, ss in traces.items() if any(s["attrs"].get("flashcat.span.kind") == "experiment" for s in ss)}
    assert len(exp_traces) == 4
    seen = set()
    for ss in exp_traces.values():
        root = [s for s in ss if s["attrs"].get("flashcat.span.kind") == "experiment"]
        assert len(root) == 1 and root[0]["parent"] == ""  # The caller's span is not the parent: empty context.
        item = root[0]["attrs"]["flashcat.dataset.item_id"]
        seen.add(item)
        assert sorted(s["name"] for s in ss) == sorted(["experiment concurrency", "invoke_agent kefu", "app-step",
                                                        "execute_tool lookup", "db"])
        for s in ss:
            assert s["attrs"]["flashcat.experiment.id"] == "12"
            assert s["attrs"]["flashcat.dataset.item_id"] == item
            assert "gen_ai.conversation.id" not in s["attrs"]  # session() around run() does not leak in.
            if s is not root[0]:
                assert "flashcat.span.kind" not in s["attrs"] or s["attrs"]["flashcat.span.kind"] != "experiment"
                assert "flashcat.experiment.run_index" not in s["attrs"]
    assert seen == {f"it_{i:012x}" for i in range(1, 5)}
    others = [s for s in spans if s["trace"] not in exp_traces]
    assert sorted(s["name"] for s in others) == ["after", "caller"]
    for s in others:
        assert "flashcat.experiment.id" not in s["attrs"] and "flashcat.dataset.item_id" not in s["attrs"]


def test_runner_spans_carry_no_execution_number(platform, collector):
    """Records of an in-process experiment are found by trace ID, so their spans keep two marks, whatever marks surround the
    run and with FLASHCAT_ACCEPT_EXPERIMENT on."""
    run_py("""
from flashcat import genai
genai.init(service_name="order-ops-agent", metrics=False, instrumentations=[])
from flashcat.genai import experiments as fx

@genai.tool("lookup")
def lookup(q):
    return q

exp = fx.experiment(name="no-exec", task=lambda inp, cfg: lookup(inp["question"]), dataset=fx.pull_dataset("order-regression"))
with genai.experiment_mark("99", "it_caller", "3.1"):
    exp.run()
genai.flush()
""", env_for(platform, collector, FLASHCAT_ACCEPT_EXPERIMENT="true"))
    spans = collector.spans()
    assert len(spans) == 6  # Three samples, each with an experiment span and a tool span.
    for s in spans:
        assert s["attrs"]["flashcat.experiment.id"] == "12"
        assert s["attrs"]["flashcat.dataset.item_id"].startswith("it_00000000000")
        assert "flashcat.experiment.exec" not in s["attrs"]


# ---------------------------------------------------------------------------
# Task errors: the record is marked as failed and the run goes on; raise_errors stops the run
# ---------------------------------------------------------------------------


def test_task_error_is_recorded_and_the_run_goes_on(platform, collector):
    out, err = run_py(HEAD + rows_out() + """
ds = fx.pull_dataset("order-regression")

def task(input_data, config):
    if input_data["question"] == "q2":
        raise ValueError("boom")
    return "a" + input_data["question"][1:]

calls = []
def exact_match(input_data, output_data, expected_output):
    calls.append(input_data["question"])
    return output_data == expected_output

res = fx.experiment(name="errs", task=task, dataset=ds, evaluators=[exact_match, fx.RemoteEvaluator("answer_relevance")]).run(jobs=2)
genai.flush()
print("RESULT:" + json.dumps({"rows": rows(res), "calls": sorted(calls)}))
""", env_for(platform, collector))
    rows = {r["item_key"]: r for r in out["rows"]}
    bad = rows["it_000000000002"]
    assert bad["error"] == "ValueError: boom" and bad["output"] is None
    assert bad["evals"]["exact_match"]["status"] == "skipped" and bad["evals"]["exact_match"]["status_reason"] == "task_error"
    assert out["calls"] == ["q1", "q3"]  # Evaluators do not run on a failed record.
    assert all(b["item_key"] != "it_000000000002" for b in platform.bodies("experiment/evaluate"))
    records = {x["item_key"]: x for b in platform.bodies("experiment/record/add") for x in b["records"]}
    assert len(records) == 3
    assert records["it_000000000002"]["status"] == "error" and records["it_000000000002"]["error"] == "ValueError: boom"
    assert records["it_000000000002"]["evaluations"] == []
    assert records["it_000000000001"]["status"] == "ok"
    assert platform.bodies("experiment/finish")[0]["status"] == "finished"

    span = {s["attrs"]["flashcat.dataset.item_id"]: s for s in experiment_spans(collector)}["it_000000000002"]
    assert span["status"] == 2  # ERROR
    assert any(e["name"] == "exception" and e["attrs"]["exception.message"] == "boom" for e in span["events"])
    assert "gen_ai.output.messages" not in span["attrs"] and "gen_ai.input.messages" in span["attrs"]
    assert "3 record(s), 1 task error(s)" in err and "exact_match (local): pass 2/2" in err


def test_raise_errors_stops_and_finishes_failed(platform, collector):
    out, _ = run_py(HEAD + """
ds = fx.pull_dataset("order-regression")
ran = []
def task(input_data, config):
    ran.append(input_data["question"])
    if input_data["question"] == "q2":
        raise ValueError("boom")
    return "ok"
exp = fx.experiment(name="abort", task=task, dataset=ds)
try:
    exp.run(raise_errors=True)
    raised = None
except ValueError as e:
    raised = str(e)
genai.flush()
print("RESULT:" + json.dumps({"raised": raised, "ran": ran, "rows": len(exp.results.rows)}))
""", env_for(platform, collector))
    assert out == {"raised": "boom", "ran": ["q1", "q2"], "rows": 2}
    records = [x for b in platform.bodies("experiment/record/add") for x in b["records"]]
    assert [(x["item_key"], x["status"]) for x in records] == [("it_000000000001", "ok"), ("it_000000000002", "error")]
    fin = platform.bodies("experiment/finish")
    assert len(fin) == 1 and fin[0]["status"] == "failed" and "ValueError: boom" in fin[0]["error"]
    assert len(experiment_spans(collector)) == 2


# ---------------------------------------------------------------------------
# Missing token or platform address, platform refusals, disabled SDK: nothing runs
# ---------------------------------------------------------------------------


def _local_dataset():
    from flashcat.genai.experiments import Dataset, Record

    return Dataset(id=3, app="order-ops-agent", name="order-regression", unit="run", version=3,
                   records=[Record(item_key="it_000000000001", input={"question": "q1"})])


@pytest.mark.parametrize("missing", ["FLASHCAT_USER_TOKEN", "FLASHCAT_PLATFORM_URL"])
def test_missing_env_creates_nothing(platform, no_proxy, monkeypatch, missing):
    from flashcat.genai import experiments as fx

    monkeypatch.setenv("FLASHCAT_PLATFORM_URL", platform.url)
    monkeypatch.setenv("FLASHCAT_USER_TOKEN", TOKEN)
    monkeypatch.delenv(missing)
    called = []
    exp = fx.experiment(name="x", task=lambda i, c: called.append(i), dataset=_local_dataset())
    with pytest.raises(fx.ExperimentError, match=missing):
        exp.run()
    with pytest.raises(fx.ExperimentError, match=missing):
        fx.pull_dataset("order-regression", app="order-ops-agent")
    assert platform.requests == [] and called == [] and exp.id is None


@pytest.mark.parametrize("switch", ["FLASHCAT_DISABLED", "OTEL_SDK_DISABLED"])
def test_disabled_sdk_creates_nothing(platform, switch):
    out, _ = run_py("""
import json
from flashcat import genai
from flashcat.genai import experiments as fx
ds = fx.Dataset(id=3, app="order-ops-agent", name="order-regression", unit="run", version=3,
                records=[fx.Record(item_key="it_000000000001", input={"question": "q1"})])
called = []
try:
    fx.experiment(name="x", task=lambda i, c: called.append(i), dataset=ds).run()
    got = None
except fx.ExperimentError as e:
    got = str(e)
print("RESULT:" + json.dumps({"got": got, "called": called}))
""", env_for(platform, FLASHCAT_SERVICE_NAME="order-ops-agent", **{switch: "true"}))
    assert out["got"] and "disabled" in out["got"] and out["called"] == []
    assert platform.requests == []


def test_no_op_tracer_fails_the_experiment_instead_of_reporting_zero_ids(platform, collector):
    out, _ = run_py(HEAD + """
from opentelemetry import trace
_runner.trace_api.get_tracer = lambda *a, **k: trace.NoOpTracer()
ds = fx.pull_dataset("order-regression")
called = []
try:
    fx.experiment(name="x", task=lambda i, c: called.append(i), dataset=ds).run()
    got = None
except fx.ExperimentError as e:
    got = str(e)
print("RESULT:" + json.dumps({"got": got, "called": called}))
""", env_for(platform, collector))
    assert "tracing is not active" in out["got"] and out["called"] == []
    assert platform.paths() == ["dataset/pull", "experiment/create", "experiment/finish"]
    assert platform.bodies("experiment/finish")[0]["status"] == "failed"


def test_check_tracing_needs_an_sdk_provider(monkeypatch):
    from types import SimpleNamespace
    from opentelemetry import trace as trace_api
    from opentelemetry.sdk.trace import TracerProvider
    from flashcat.genai.experiments import ExperimentError
    from flashcat.genai.experiments._runner import _check_tracing

    monkeypatch.setattr(trace_api, "get_tracer_provider", lambda: trace_api.ProxyTracerProvider())
    with pytest.raises(ExperimentError, match="tracing is not active"):
        _check_tracing(SimpleNamespace(disabled=False))
    monkeypatch.setattr(trace_api, "get_tracer_provider", lambda: TracerProvider())
    _check_tracing(SimpleNamespace(disabled=False))
    with pytest.raises(ExperimentError, match="disabled"):
        _check_tracing(SimpleNamespace(disabled=True))


def test_create_refused_before_the_first_record(platform, collector):
    platform.queue("experiment/create", error={"code": "evaluator_not_supported", "hint": "",
                                               "message": "evaluator tool_selection looks at the run"})
    out, _ = run_py(HEAD + """
ds = fx.pull_dataset("order-regression")
called = []
exp = fx.experiment(name="x", task=lambda i, c: called.append(i), dataset=ds, evaluators=[fx.RemoteEvaluator("tool_selection")])
try:
    exp.run()
    got = None
except fx.ExperimentError as e:
    got = {"code": e.code, "message": e.message, "text": str(e)}
genai.flush()
print("RESULT:" + json.dumps({"got": got, "called": called}))
""", env_for(platform, collector))
    assert out["got"]["code"] == "evaluator_not_supported"
    assert out["got"]["message"] == "evaluator tool_selection looks at the run"
    assert "evaluator_not_supported" in out["got"]["text"]
    assert out["called"] == []
    assert platform.paths() == ["dataset/pull", "experiment/create"]
    assert experiment_spans(collector) == []


# ---------------------------------------------------------------------------
# Content on the experiment span (contract §11: independent of FLASHCAT_CAPTURE_CONTENT, masked, truncated)
# ---------------------------------------------------------------------------


def test_experiment_span_keeps_content_with_capture_off(platform, collector):
    platform.items = [{"item_key": "it_000000000001", "input": {"question": "call me at 13812345678"}, "expected_output": "x"},
                      {"item_key": "it_000000000002", "input": "y" * 40000, "expected_output": None}]
    run_py(HEAD + """
@genai.workflow("inner")
def inner(q):
    return "mail a@b.com"
ds = fx.pull_dataset("order-regression")
fx.experiment(name="content", task=lambda inp, cfg: inner(inp), dataset=ds).run()
genai.flush()
""", env_for(platform, collector))
    spans = {s["attrs"]["flashcat.dataset.item_id"]: s for s in experiment_spans(collector)}
    first = spans["it_000000000001"]["attrs"]
    assert "13812345678" not in first["gen_ai.input.messages"] and "[REDACTED:phone]" in first["gen_ai.input.messages"]
    assert "a@b.com" not in first["gen_ai.output.messages"] and "[REDACTED:email]" in first["gen_ai.output.messages"]
    inner = [s for s in collector.spans() if s["attrs"].get("gen_ai.operation.name") == "invoke_workflow"]
    assert len(inner) == 2
    for s in inner:  # Spans inside the task follow the content switch, and carry the marks.
        assert "gen_ai.input.messages" not in s["attrs"] and "gen_ai.output.messages" not in s["attrs"]
        assert s["attrs"]["flashcat.experiment.id"] == "12"
    long = spans["it_000000000002"]["attrs"]
    text = json.loads(long["gen_ai.input.messages"])[0]["parts"][0]["content"]
    assert len(text) == 32768 + len("…[truncated]") and long["flashcat.content.input_chars"] == 40000
    assert long["flashcat.content_truncated"] is True


def test_masking_wrapper_masks_experiment_content_with_capture_off():
    from opentelemetry.sdk.trace import ReadableSpan
    from flashcat.genai._processors import MaskingConfig, MaskingWrapper

    got = []

    class Sink:
        def on_end(self, s):
            got.append(s)

        def on_start(self, *a):
            pass

    w = MaskingWrapper(Sink(), MaskingConfig(), content_enabled=False)
    msg = '[{"role":"user","parts":[{"type":"text","content":"13812345678"}]}]'
    w.on_end(ReadableSpan(name="e", attributes={"flashcat.span.kind": "experiment", "gen_ai.input.messages": msg}))
    w.on_end(ReadableSpan(name="o", attributes={"gen_ai.input.messages": msg}))
    assert "[REDACTED:phone]" in got[0].attributes["gen_ai.input.messages"]
    assert got[1].attributes["gen_ai.input.messages"] == msg  # Unchanged for other spans while capture is off.


# ---------------------------------------------------------------------------
# Main package: marks in ContextEnricher, private scope, no import of the runner
# ---------------------------------------------------------------------------


def test_enricher_writes_and_inherits_marks():
    from opentelemetry import trace as trace_api
    from opentelemetry.sdk.trace import TracerProvider
    from opentelemetry.sdk.trace.export import SimpleSpanProcessor
    from opentelemetry.sdk.trace.export.in_memory_span_exporter import InMemorySpanExporter
    from flashcat.genai._processors import ContextEnricher
    from flashcat.genai._semantics import experiment_scope

    mem = InMemorySpanExporter()
    tp = TracerProvider()
    tp.add_span_processor(ContextEnricher())
    tp.add_span_processor(SimpleSpanProcessor(mem))
    tr = tp.get_tracer("t")
    with tr.start_as_current_span("outer"):
        with experiment_scope("12", "it_000000000001"):
            assert not trace_api.get_current_span().get_span_context().is_valid  # Empty context: no parent.
            with tr.start_as_current_span("root"):
                with tr.start_as_current_span("child"):
                    pass
            with tr.start_as_current_span("own", attributes={"flashcat.experiment.id": "99"}):
                pass
    # Inherited from an in-process parent that carries the marks, without the private keys.
    with tr.start_as_current_span("p", attributes={"flashcat.experiment.id": "7", "flashcat.dataset.item_id": "it_x"}):
        with tr.start_as_current_span("c"):
            pass
    a = {s.name: s.attributes for s in mem.get_finished_spans()}
    assert "flashcat.experiment.id" not in a["outer"]
    assert a["root"]["flashcat.experiment.id"] == "12" and a["root"]["flashcat.dataset.item_id"] == "it_000000000001"
    assert a["child"]["flashcat.experiment.id"] == "12" and a["child"]["flashcat.dataset.item_id"] == "it_000000000001"
    assert a["own"]["flashcat.experiment.id"] == "99"
    assert a["c"]["flashcat.experiment.id"] == "7" and a["c"]["flashcat.dataset.item_id"] == "it_x"


def test_main_package_does_not_import_the_runner():
    p = subprocess.run([sys.executable, "-c", "import sys; from flashcat import genai; "
                        "print('flashcat.genai.experiments' in sys.modules, 'urllib.request' in sys.modules)"],
                       capture_output=True, text=True, timeout=60)
    assert p.returncode == 0, p.stderr
    assert p.stdout.split()[0] == "False"


# ---------------------------------------------------------------------------
# Datasets
# ---------------------------------------------------------------------------


def test_create_dataset_from_csv(platform, no_proxy, monkeypatch, tmp_path):
    from flashcat.genai import experiments as fx

    monkeypatch.setenv("FLASHCAT_PLATFORM_URL", platform.url + "/")
    monkeypatch.setenv("FLASHCAT_USER_TOKEN", TOKEN)
    path = tmp_path / "cases.csv"
    path.write_text("question,answer,region,unused\n我的包裹到哪了,已到达派送站点,east,1\nrefund?,,west,2\n", encoding="utf-8")
    ds = fx.create_dataset_from_csv("cases", str(path), input_columns=["question"], expected_output_columns=["answer"],
                                    metadata_columns=["region"], app="order-ops-agent", description="from csv")
    assert platform.paths() == ["dataset/create", "dataset/pull"]
    create = platform.bodies("dataset/create")[0]
    assert create == {"app": "order-ops-agent", "name": "cases", "description": "from csv", "unit": "run", "items": [
        {"input": {"question": "我的包裹到哪了"}, "expected_output": "已到达派送站点", "metadata": {"region": "east"}},
        {"input": {"question": "refund?"}, "expected_output": None, "metadata": {"region": "west"}}]}
    assert platform.bodies("dataset/pull")[0]["version"] == 1  # The version create returned.
    assert (ds.id, ds.name, ds.version, len(ds)) == (9, "cases", 1, 2)
    assert ds.records[0].item_key == "it_000000000a00" and ds.records[0].input == {"question": "我的包裹到哪了"}
    assert ds.records[1].expected_output is None

    two = tmp_path / "two.csv"
    two.write_text("q,a,b\nx,1,\n", encoding="utf-8")
    fx.create_dataset_from_csv("two", str(two), input_columns=["q"], expected_output_columns=["a", "b"], app="order-ops-agent")
    assert platform.bodies("dataset/create")[1]["items"][0]["expected_output"] == {"a": "1", "b": ""}

    with pytest.raises(ValueError, match="nope"):
        fx.create_dataset_from_csv("bad", str(path), input_columns=["nope"], app="order-ops-agent")
    with pytest.raises(ValueError, match="needs an input"):
        fx.create_dataset("bad", [{"expected_output": "x"}], app="order-ops-agent")
    assert platform.paths().count("dataset/create") == 2


# ---------------------------------------------------------------------------
# Return values of local evaluators (contract §11, return values)
# ---------------------------------------------------------------------------


def test_return_value_mapping():
    from flashcat.genai.experiments import EvaluationResult
    from flashcat.genai.experiments._evaluators import to_result

    def m(v):
        r = to_result(v)
        return (r.data_type, r.value, r.label, r.assessment, r.status, r.error)

    assert m(True) == ("boolean", True, "", "pass", "ok", "")
    assert m(False) == ("boolean", False, "", "fail", "ok", "")
    assert m(3) == ("numeric", 3, "", "", "ok", "")
    assert m(0.25) == ("numeric", 0.25, "", "", "ok", "")
    assert m("polite") == ("categorical", None, "polite", "", "ok", "")
    assert m({"value": 0.9, "assessment": "pass", "explanation": "close"}) == ("numeric", 0.9, "", "pass", "ok", "")
    assert to_result({"value": 0.9, "explanation": "close"}).explanation == "close"
    assert m({"label": "partial", "assessment": "fail"}) == ("categorical", None, "partial", "fail", "ok", "")
    assert m({"assessment": "pass"}) == ("boolean", 1, "", "pass", "ok", "")
    assert m({"assessment": "FAIL"}) == ("boolean", 0, "", "fail", "ok", "")
    assert m(EvaluationResult(assessment="pass", value=2)) == ("numeric", 2, "", "pass", "ok", "")
    assert m(EvaluationResult(label="x")) == ("categorical", None, "x", "", "ok", "")
    assert m(None) == ("", None, "", "", "error", "unsupported return type")
    assert m(object()) == ("", None, "", "", "error", "unsupported return type")
    assert m([1]) == ("", None, "", "", "error", "unsupported return type")
    assert m(float("nan"))[4:] == ("error", "non-finite value")
    assert m({"assessment": "maybe"})[4] == "error"
    assert m({"explanation": "only text"})[4:] == ("error", "no value, label or assessment")
    assert m({"error": "judge failed"})[4:] == ("error", "judge failed")
    assert to_result(True).to_record("exact_match") == {"name": "exact_match", "data_type": "boolean", "value": True,
                                                        "label": "", "assessment": "pass", "explanation": "", "error": ""}


def test_evaluator_names():
    from flashcat.genai import experiments as fx
    from flashcat.genai.experiments._evaluators import local_name, normalize_name

    assert normalize_name("Exact Match-2") == "exact_match_2"
    assert normalize_name("_9check") == "check"
    assert len(normalize_name("a" * 80)) == 64
    with pytest.raises(ValueError):
        normalize_name("__1")

    @fx.evaluator("Answer Matches")
    def f(i, o, e):
        return o == e

    assert local_name(f) == "answer_matches" and f(1, 2, 2) is True and f.__name__ == "f"
    assert local_name(fx.evaluator(lambda i, o, e: True)) == "lambda"

    def exact_match(i, o, e):
        return True

    ds = _local_dataset()
    with pytest.raises(ValueError, match="exact_match"):
        fx.experiment(name="x", task=lambda i, c: i, dataset=ds,
                      evaluators=[exact_match, fx.evaluator("exact_match")(lambda i, o, e: True)])
    with pytest.raises(ValueError, match="exact_match"):
        fx.experiment(name="x", task=lambda i, c: i, dataset=ds, evaluators=[exact_match, fx.RemoteEvaluator("exact_match")])
    with pytest.raises(ValueError, match="128"):
        fx.experiment(name="x" * 129, task=lambda i, c: i, dataset=ds)
    with pytest.raises(ValueError, match="16384"):
        fx.experiment(name="x", task=lambda i, c: i, dataset=ds, config={"k": "v" * 17000})
    with pytest.raises(ValueError, match="runs"):
        fx.experiment(name="x", task=lambda i, c: i, dataset=ds).run(runs=21)


# ---------------------------------------------------------------------------
# HTTP rules: headers, retries on too_many_requests / backend_error / network / 5xx, no retry otherwise
# ---------------------------------------------------------------------------


def _client(platform, sleeps, monkeypatch, **env):
    from flashcat.genai.experiments._client import Client

    monkeypatch.setenv("FLASHCAT_PLATFORM_URL", platform.url)
    monkeypatch.setenv("FLASHCAT_USER_TOKEN", TOKEN)
    for k, v in env.items():
        monkeypatch.setenv(k, v)
    c = Client.from_env()
    c._sleep = sleeps.append
    return c


def test_client_retries_only_retryable_errors(platform, no_proxy, monkeypatch):
    from flashcat.genai.experiments import ExperimentError

    sleeps: list = []
    c = _client(platform, sleeps, monkeypatch, FLASHCAT_USER_TOKEN_HEADER="X-Custom-Token")
    platform.queue("experiment/finish", error={"code": "too_many_requests", "message": "slow down"})
    platform.queue("experiment/finish", status=503, payload=None)
    assert c.call("experiment/finish", {"experiment_id": 12, "status": "finished"})["experiment"]["status"] == "finished"
    assert sleeps == [2.0, 8.0] and len(platform.requests) == 3
    assert platform.requests[0]["headers"]["x-custom-token"] == TOKEN and "x-user-token" not in platform.requests[0]["headers"]

    platform.requests.clear()
    sleeps.clear()
    platform.queue("experiment/finish", error={"code": "forbidden", "message": "no write permission", "hint": "ask an admin"})
    with pytest.raises(ExperimentError) as ei:
        c.call("experiment/finish", {})
    assert (ei.value.code, ei.value.message, ei.value.hint) == ("forbidden", "no write permission", "ask an admin")
    assert len(platform.requests) == 1 and sleeps == []

    platform.requests.clear()
    platform.queue("experiment/finish", err="license expired")
    with pytest.raises(ExperimentError, match="license expired"):
        c.call("experiment/finish", {})
    platform.queue("experiment/finish", status=401, payload=None, err="unauthorized")
    with pytest.raises(ExperimentError, match="401") as ei:
        c.call("experiment/finish", {})
    assert TOKEN not in str(ei.value)
    assert len(platform.requests) == 2 and sleeps == []

    platform.requests.clear()
    for _ in range(4):
        platform.queue("experiment/evaluate", error={"code": "backend_error", "message": "model failed"})
    with pytest.raises(ExperimentError) as ei:
        c.call("experiment/evaluate", {})
    assert ei.value.code == "backend_error" and len(platform.requests) == 4 and sleeps == [2.0, 8.0, 30.0]


def test_client_retries_network_errors(no_proxy, monkeypatch):
    from flashcat.genai.experiments import ExperimentError
    from flashcat.genai.experiments._client import Client

    s = socket.socket()
    s.bind(("127.0.0.1", 0))
    port = s.getsockname()[1]
    s.close()  # Nothing listens on the port: connection refused.
    sleeps: list = []
    c = Client(f"http://127.0.0.1:{port}", TOKEN, sleep=sleeps.append)
    with pytest.raises(ExperimentError) as ei:
        c.call("dataset/pull", {})
    assert ei.value.code == "network_error" and sleeps == [2.0, 8.0, 30.0] and TOKEN not in str(ei.value)


def test_create_dataset_already_exists_pulls_it(platform, no_proxy, monkeypatch):
    from flashcat.genai import experiments as fx

    monkeypatch.setenv("FLASHCAT_PLATFORM_URL", platform.url)
    monkeypatch.setenv("FLASHCAT_USER_TOKEN", TOKEN)
    platform.queue("dataset/create", error={"code": "already_exists", "message": "dataset order-regression exists"})
    ds = fx.create_dataset("order-regression", [{"input": {"question": "q1"}}], app="order-ops-agent")
    assert platform.paths() == ["dataset/create", "dataset/pull"]
    assert platform.bodies("dataset/pull")[0]["version"] == 0  # The latest version.
    assert (ds.id, ds.version, len(ds)) == (3, 3, 3)

    platform.queue("dataset/create", error={"code": "forbidden", "message": "no write permission"})
    with pytest.raises(fx.ExperimentError, match="forbidden"):
        fx.create_dataset("other", [{"input": "x"}], app="order-ops-agent")


def test_record_batches_split_on_batch_too_large(platform, no_proxy, monkeypatch):
    from flashcat.genai.experiments import _runner
    from flashcat.genai.experiments._client import Client
    from flashcat.genai.experiments._evaluators import to_result

    monkeypatch.setattr(_runner, "REPORT_INTERVAL_S", 1e9)
    client = Client(platform.url, TOKEN, sleep=lambda s: None)

    def row(i):
        return _runner.Row(item_key=f"it_{i:012x}", run_index=1, trace_id=f"{i:032x}", span_id=f"{i:016x}", input={},
                           output="o", expected_output=None, evaluations={"exact_match": to_result(True)})

    rep = _runner._Reporter(client, 12, ["exact_match"])
    platform.queue("experiment/record/add", error={"code": "batch_too_large", "message": "at most 2", "max": 2})
    for i in range(1, 6):
        rep.add(row(i))
    rep.flush()
    sizes = [len(b["records"]) for b in platform.bodies("experiment/record/add")]
    assert sizes == [5, 2, 2, 1] and rep.failed == 0
    sent = [x["item_key"] for b in platform.bodies("experiment/record/add")[1:] for x in b["records"]]
    assert sent == [f"it_{i:012x}" for i in range(1, 6)]
    for i in range(6, 9):  # Later batches keep the smaller size.
        rep.add(row(i))
    rep.flush()
    assert [len(b["records"]) for b in platform.bodies("experiment/record/add")][4:] == [2, 1]

    platform.requests.clear()
    rep2 = _runner._Reporter(client, 12, [])
    platform.queue("experiment/record/add", error={"code": "batch_too_large", "message": "too many"})  # No max: halve.
    for i in range(1, 5):
        rep2.add(row(i))
    rep2.flush()
    assert [len(b["records"]) for b in platform.bodies("experiment/record/add")] == [4, 2, 2]


def test_record_batches_split_on_body_size(platform, no_proxy, monkeypatch):
    from flashcat.genai.experiments import _runner
    from flashcat.genai.experiments._client import Client

    monkeypatch.setattr(_runner, "REPORT_INTERVAL_S", 1e9)

    def report(n, by_mark, output):
        platform.requests.clear()
        rep = _runner._Reporter(Client(platform.url, TOKEN, sleep=lambda s: None), 12, [], by_mark)
        for i in range(n):
            rep.add(_runner.Row(item_key=f"it_{i:012x}", run_index=1, trace_id=f"{i + 1:032x}", span_id=f"{i + 1:016x}", input={},
                                output=output, expected_output=None))
        rep.flush()
        bodies = platform.bodies("experiment/record/add")
        assert rep.failed == 0 and [r["item_key"] for b in bodies for r in b["records"]] == [f"it_{i:012x}" for i in range(n)]
        return [len(b["records"]) for b in bodies], max(len(json.dumps(b, ensure_ascii=False).encode()) for b in bodies)

    long = "\u4e2d" * 40000  # Reported as 32768 characters, about 96 KiB.
    sizes, largest = report(12, True, long)
    assert sizes == [5, 5, 2] and largest <= _runner.MAX_BODY_BYTES == 512 * 1024
    assert report(20, True, "short")[0] == [20]
    assert report(20, False, long)[0] == [20]  # In-process records have no output.
    monkeypatch.setattr(_runner, "MAX_BODY_BYTES", 1000)
    sizes, largest = report(3, True, long)
    assert sizes == [1, 1, 1] and largest > 1000  # A record over the limit still goes out, alone.


def test_evaluate_waits_longer_than_the_platform_timeout_limit():
    from flashcat.genai.experiments import _runner, RemoteEvaluator

    calls = []

    class FakeClient:
        def call(self, path, body, timeout=None):
            calls.append((path, timeout))
            return {"score": {"status": "ok", "assessment": "pass"}}

    exp = _runner.Experiment(name="x", task=lambda i, c: i, dataset=_local_dataset(), evaluators=[RemoteEvaluator("rel")])
    exp.id, exp._client = 12, FakeClient()
    r = _runner.Row(item_key="it_000000000001", run_index=1, trace_id="1" * 32, span_id="1" * 16, input={}, output="o",
                    expected_output=None)
    assert exp._evaluate(r)["rel"].assessment == "pass"
    assert calls == [("experiment/evaluate", 310.0)]  # The platform's maximum evaluate timeout (300 s) plus 10 s.


def test_async_task_and_evaluator_are_awaited():
    from flashcat.genai.experiments._runner import _accepts_one_arg, _resolve

    async def coro():
        return 5

    assert _resolve(coro()) == 5 and _resolve(3) == 3
    assert _accepts_one_arg(lambda x: x) and not _accepts_one_arg(lambda x, c: x) and not _accepts_one_arg(lambda *a: a)


# ---------------------------------------------------------------------------
# Deferred platform evaluators: no evaluate call, results from experiment/eval/list after the last record
# ---------------------------------------------------------------------------

DEFERRED_HEAD = HEAD + rows_out() + """
_runner.POLL_INTERVAL_S = 0.01
ds = fx.pull_dataset("order-regression")
"""


def test_deferred_evaluators_are_polled_not_evaluated(platform):
    platform.deferred = {"tool_selection"}
    platform.items += [{"item_key": "it_000000000004", "input": {"question": "q4"}},
                       {"item_key": "it_000000000005", "input": {"question": "q5"}}]

    # Tasks 1 to 4 belong to q1, q2, q4, q5 (q3 fails, so it has none). n is the n-th eval/list request.
    def progress(fp, n):
        if n == 1:  # First poll: 1 and 3 finish; the cursor can move past 1 only.
            fp.finish_tasks("ok", 1, 3)
        elif n == 3:  # Second poll: 4 finishes, 2 is still running.
            fp.finish_tasks("skipped", 4)
        elif n == 5:  # Third poll: 2 finishes last although its id is low.
            fp.finish_tasks("ok", 2)

    platform.on_eval_list = progress
    out, err = run_py(DEFERRED_HEAD + """
_runner.EVAL_LIST_PAGE = 2
seen = []
def overall(inputs, outputs, expected_outputs, evaluations):
    seen.extend(r.status for r in evaluations["tool_selection"])
    return True
def task(input_data, config):
    if input_data["question"] == "q3":
        raise ValueError("boom")
    return "ok"
def exact_match(i, o, e):
    return o == e
res = fx.experiment(name="deferred", task=task, dataset=ds, summary_evaluators=[overall],
                    evaluators=[exact_match, fx.RemoteEvaluator("answer_relevance"), fx.RemoteEvaluator("tool_selection")]).run()
print("RESULT:" + json.dumps({"rows": rows(res), "seen": seen, "wait": res.wait_seconds, "unevaluated": res.unevaluated}))
""", env_for(platform))
    evals = platform.bodies("experiment/evaluate")
    assert len(evals) == 4 and {b["evaluator"] for b in evals} == {"answer_relevance"}
    lists = platform.bodies("experiment/eval/list")
    assert all(b["experiment_id"] == 12 and b["limit"] == 2 and b["status"] == "" for b in lists)
    assert [b["after_id"] for b in lists] == [0, 2, 1, 3, 1, 3]
    assert platform.paths()[-2:] == ["experiment/eval/list", "experiment/finish"]
    got = {r["item_key"]: r["evals"]["tool_selection"] for r in out["rows"]}
    for key in ("it_000000000001", "it_000000000002", "it_000000000004"):
        assert got[key] == {"assessment": "pass", "status": "ok", "status_reason": "", "label": "true", "value": 1,
                            "data_type": "boolean", "error": ""}
    assert got["it_000000000003"]["status"] == "skipped" and got["it_000000000003"]["status_reason"] == "task_error"
    assert got["it_000000000005"]["status"] == "skipped" and got["it_000000000005"]["status_reason"] == "experiment_only_span"
    assert out["seen"] == ["ok", "ok", "skipped", "ok", "skipped"]  # Summary evaluators see the deferred results.
    fin = platform.bodies("experiment/finish")[0]
    assert fin["unevaluated"] == 0 and isinstance(fin["wait_seconds"], (int, float)) and fin["wait_seconds"] >= 0
    assert out["unevaluated"] == 0
    assert "tool_selection (platform, deferred): pass 3/3 (100.0%), errors 0, skipped 1" in err
    assert "deferred evaluators: waited" in err and "0 result(s) not evaluated in time" in err


def test_deferred_wait_timeout_leaves_pending(platform):
    platform.deferred = {"tool_selection"}
    out, err = run_py(DEFERRED_HEAD + """
_runner.POLL_INTERVAL_S = 0.02
import time
t0 = time.monotonic()
res = fx.experiment(name="slow", task=lambda i, c: "x", dataset=ds, evaluators=[fx.RemoteEvaluator("tool_selection")]).run(wait_timeout=0.15)
print("RESULT:" + json.dumps({"rows": rows(res), "took": time.monotonic() - t0, "wait": res.wait_seconds,
                              "unevaluated": res.unevaluated}))
""", env_for(platform))
    assert out["took"] >= 0.15 and len(platform.bodies("experiment/eval/list")) >= 3
    for r in out["rows"]:
        e = r["evals"]["tool_selection"]
        assert (e["status"], e["status_reason"], e["error"]) == ("pending", "wait_timeout", "")
    fin = platform.bodies("experiment/finish")[0]
    assert out["unevaluated"] == 3 and fin["unevaluated"] == 3 and fin["wait_seconds"] >= 0.1 and fin["status"] == "finished"
    assert "no results, errors 0, pending 3" in err and "3 result(s) not evaluated in time" in err


def test_deferred_zero_wait_timeout_does_not_poll(platform):
    platform.deferred = {"tool_selection"}
    out, _ = run_py(DEFERRED_HEAD + """
res = fx.experiment(name="nowait", task=lambda i, c: "x", dataset=ds, evaluators=[fx.RemoteEvaluator("tool_selection")]).run(wait_timeout=0)
print("RESULT:" + json.dumps({"unevaluated": res.unevaluated}))
""", env_for(platform))
    assert "experiment/eval/list" not in platform.paths()
    assert out["unevaluated"] == 3 and platform.bodies("experiment/finish")[0]["unevaluated"] == 3


def test_deferred_on_a_platform_without_eval_list(platform):
    platform.deferred = {"tool_selection"}
    platform.eval_list_status = 404
    out, err = run_py(DEFERRED_HEAD + """
import time
t0 = time.monotonic()
res = fx.experiment(name="old", task=lambda i, c: "x", dataset=ds, evaluators=[fx.RemoteEvaluator("tool_selection")]).run(wait_timeout=30)
print("RESULT:" + json.dumps({"rows": rows(res), "took": time.monotonic() - t0, "unevaluated": res.unevaluated}))
""", env_for(platform))
    assert out["took"] < 10 and len(platform.bodies("experiment/eval/list")) == 1
    assert out["unevaluated"] == 3 and out["rows"][0]["evals"]["tool_selection"]["status"] == "pending"
    assert "does not report deferred results" in err


def test_deferred_polling_survives_transient_errors(platform):
    platform.deferred = {"tool_selection"}
    platform.queue("experiment/eval/list", status=503, payload=None)
    platform.queue("experiment/eval/list", error={"code": "too_many_requests", "message": "slow down"})
    platform.on_eval_list = lambda fp, n: fp.finish_tasks("ok", 1, 2, 3)
    out, _ = run_py(DEFERRED_HEAD + """
res = fx.experiment(name="flaky", task=lambda i, c: "x", dataset=ds, evaluators=[fx.RemoteEvaluator("tool_selection")]).run(wait_timeout=10)
print("RESULT:" + json.dumps({"rows": rows(res), "unevaluated": res.unevaluated}))
""", env_for(platform))
    assert len(platform.bodies("experiment/eval/list")) == 3 and out["unevaluated"] == 0
    assert all(r["evals"]["tool_selection"]["status"] == "ok" for r in out["rows"])


def test_from_platform_keeps_pending():
    from flashcat.genai.experiments._evaluators import from_platform

    r = from_platform({"status": "pending"})
    assert (r.status, r.error) == ("pending", "")
    r = from_platform({"status": "error", "status_reason": "run_not_found"})
    assert (r.status, r.error, r.status_reason) == ("error", "run_not_found", "run_not_found")


# ---------------------------------------------------------------------------
# Experiments on a running service (contract §11.9): what each mode reports, the task's marks, evaluator declarations
# ---------------------------------------------------------------------------

EXEC = "flashcat.experiment.exec"
EXPERIMENT_SPAN_ATTRS = {"flashcat.span.kind", "flashcat.experiment.id", "flashcat.dataset.item_id", "flashcat.experiment.run_index",
                         "flashcat.experiment.name", "flashcat.dataset.name", "gen_ai.input.messages", "gen_ai.output.messages",
                         "flashcat.genai.root"}
TRACE_RECORD = {"item_key", "run_index", "trace_id", "span_id", "status", "error", "duration_ms", "evaluations"}
TRACE_EVALUATE = {"experiment_id", "item_key", "run_index", "trace_id", "span_id", "evaluator", "input", "output"}
CREATE = {"app", "env", "dataset_id", "dataset_version", "name", "description", "config", "code_ref", "sdk", "runs", "items",
          "evaluators"}

MODE_SCRIPT = HEAD + rows_out() + """
from opentelemetry import trace
tr = trace.get_tracer("app")
MODE = %r

def task(input_data, config):
    with tr.start_as_current_span("call-service"):
        if input_data["question"] == "q3":
            raise ValueError("boom")
        return "a" + input_data["question"][1:]

def judge(input_data, output_data, expected_output):
    with tr.start_as_current_span("judge-call"):
        return output_data == expected_output

exp = fx.experiment(name="modes", task=task, dataset=fx.pull_dataset("order-regression"),
                    evaluators=[judge, fx.RemoteEvaluator("answer_relevance"), fx.RemoteEvaluator("tool_selection")],
                    **({} if MODE is None else {"mode": MODE}))
_runner.POLL_INTERVAL_S = 0.01
res = exp.run(runs=2, jobs=2)
genai.flush()
print("RESULT:" + json.dumps({"rows": rows(res)}))
"""


@pytest.mark.parametrize("mode", [None, "inproc", "local", "remote"])
def test_what_each_mode_reports(platform, collector, mode):
    platform.deferred = {"tool_selection"}
    platform.on_eval_list = lambda fp, n: fp.finish_tasks("ok", *range(1, 10))
    out, err = run_py(MODE_SCRIPT % (mode,), env_for(platform, collector, FLASHCAT_ENVIRONMENT="prod"))
    by_mark = mode in ("local", "remote")

    create = platform.bodies("experiment/create")[0]
    assert set(create) == CREATE | (set() if mode is None else {"mode"}) and create.get("mode") == mode
    assert create["evaluators"] == [{"name": "judge", "kind": "local"}, {"name": "answer_relevance", "kind": "platform"},
                                    {"name": "tool_selection", "kind": "platform"}]

    records = [r for b in platform.bodies("experiment/record/add") for r in b["records"]]
    evaluates = platform.bodies("experiment/evaluate")
    assert len(records) == 6 and len(evaluates) == 4
    for r in records:
        if by_mark:
            assert set(r) == TRACE_RECORD - {"trace_id", "span_id"} | {"attempt", "link", "output"}
            assert (r["attempt"], r["link"]) == (1, "mark")
            assert r["output"] == {"it_000000000001": "a1", "it_000000000002": "a2", "it_000000000003": None}[r["item_key"]]
        else:
            assert set(r) == TRACE_RECORD
    for b in evaluates:
        if by_mark:
            assert set(b) == TRACE_EVALUATE - {"trace_id", "span_id"} | {"attempt"} and b["attempt"] == 1
        else:
            assert set(b) == TRACE_EVALUATE

    spans = experiment_spans(collector)
    traces = {s["trace_id"]: s for s in spans}
    assert len(spans) == 6 and {r["trace_id"] for r in out["rows"]} == set(traces)  # Rows keep the experiment span's IDs.
    for s in spans:
        a = s["attrs"]
        failed = a["flashcat.dataset.item_id"] == "it_000000000003"
        assert set(a) == EXPERIMENT_SPAN_ATTRS - ({"gen_ai.output.messages"} if failed else set()) | ({EXEC} if by_mark else set())
        assert a.get(EXEC) == (f"{a['flashcat.experiment.run_index']}.1" if by_mark else None)
    calls = [s for s in collector.spans() if s["name"] == "call-service"]
    judges = [s for s in collector.spans() if s["name"] == "judge-call"]
    assert len(calls) == 6 and len(judges) == 4
    for s in calls:
        root = traces[s["trace_id"]]
        want = {k: root["attrs"][k] for k in ("flashcat.experiment.id", "flashcat.dataset.item_id", EXEC) if k in root["attrs"]}
        assert s["attrs"] == want
    for s in judges:  # In every mode: marked, but not as part of the tested run.
        assert s["trace_id"] not in traces and set(s["attrs"]) == {"flashcat.experiment.id", "flashcat.dataset.item_id"}

    assert all(r["evals"]["tool_selection"]["status"] == "ok" for r in out["rows"] if not r["error"])  # Deferred still work.
    # The warnings about the application's own spans apply only when it runs in this process.
    assert ("content capture is off" in err, "FLASHCAT_ENVIRONMENT is prod" in err) == (not by_mark, not by_mark)


@pytest.mark.parametrize("mode", [None, "remote"])
def test_marks_inside_and_outside_the_task(platform, collector, mode):
    out, _ = run_py(HEAD + """
import asyncio, dataclasses
from opentelemetry import trace
tr = trace.get_tracer("app")
MODE = %r

def look():
    m = fx.current_mark()
    return {"mark": dataclasses.asdict(m) if m else None, "headers": fx.mark_headers()}

seen, outside = [], [look()]

async def task(input_data, config):
    with tr.start_as_current_span("nested"):  # The headers name the experiment span, whatever span is current.
        await asyncio.sleep(0.01)
        thread = []
        t = threading.Thread(target=lambda: thread.append(look()))
        t.start(); t.join()
        outside.extend(thread)
        seen.append({**look(), "trace": format(trace.get_current_span().get_span_context().trace_id, "032x")})
        with genai.experiment_mark("99", "it_other", "3.3"):
            assert fx.current_mark().experiment_id == "12"  # The runner's, not the one the task entered for its own spans.
    if input_data["question"] == "q3":
        raise ValueError("boom")
    return "ok"

def judge(input_data, output_data, expected_output):
    outside.append(look())
    return True

def overall(*args):
    outside.append(look())
    return True

fx.experiment(name="marks", task=task, dataset=fx.pull_dataset("order-regression"), evaluators=[judge],
              summary_evaluators=[overall], mode=MODE).run(runs=2, jobs=4)
outside.append(look())
genai.flush()
print("RESULT:" + json.dumps({"seen": seen, "outside": outside}))
""" % (mode,), env_for(platform, collector))
    # Before, in threads without the context (6), in evaluators (4), in the summary evaluator, after.
    assert out["outside"] == [{"mark": None, "headers": {}}] * 13
    spans = {s["trace_id"]: s for s in experiment_spans(collector)}
    assert len(out["seen"]) == 6
    for x in out["seen"]:
        s = spans[x["trace"]]
        item, run = s["attrs"]["flashcat.dataset.item_id"], s["attrs"]["flashcat.experiment.run_index"]
        assert x["mark"] == {"experiment_id": "12", "item_key": item, "exec": f"{run}.1", "run_index": run}
        # The same baggage value as `flashcat_exp.py mark --format baggage` prints.
        assert set(x["headers"]) == {"baggage", "traceparent"}
        assert x["headers"]["baggage"] == f"flashcat.experiment.id=12,flashcat.dataset.item_id={item},flashcat.experiment.exec={run}.1"
        parent, _, flags = x["headers"]["traceparent"].rpartition("-")
        assert parent == f"00-{s['trace_id']}-{s['span_id']}" and int(flags, 16) & 1  # Sampled.


def test_a_service_takes_the_marks_from_the_headers():
    from opentelemetry import context as otel_context
    from opentelemetry import propagate, trace
    from opentelemetry.trace import SpanContext, TraceFlags

    from flashcat.genai._processors import baggage_marks
    from flashcat.genai.experiments import _mark

    sc = SpanContext(trace_id=0xabc, span_id=0xdef, is_remote=False, trace_flags=TraceFlags(1))
    token = otel_context.attach(_mark.task_context(_mark.new_mark("12", "it_000000000001", 2), sc, True))
    try:
        headers = _mark.mark_headers()
    finally:
        otel_context.detach(token)
    ctx = propagate.extract(headers, context=otel_context.Context())
    assert baggage_marks(ctx) == ("12", "it_000000000001", "2.1")
    parent = trace.get_current_span(ctx).get_span_context()
    assert (parent.trace_id, parent.span_id, parent.is_remote, parent.trace_flags) == (0xabc, 0xdef, True, 1)


def test_registration_and_evaluator_declarations_go_to_create(platform):
    labels = [{"key": "wrong", "pass": False}, {"key": "partial"}, {"key": "correct", "pass": True}]
    run_py(HEAD + """
@fx.evaluator("Root Cause", data_type="categorical", labels=%r, revision="r1", judge_model="judge-1")
def root_cause(i, o, e):
    return "correct"

@fx.evaluator(data_type="numeric", higher_is_better=False, min_delta=0.05)
def steps(i, o, e):
    return 3

@fx.evaluator("plain")
def undeclared(i, o, e):
    return True

fx.experiment("prompt-v2", lambda i, c: "x", fx.pull_dataset("order-regression"), [root_cause, steps, undeclared],
              mode="remote", batch="1230-prompt-v2", baseline=True, declared={"prompt_version": "triage@v2", "model": "m1"},
              rule="correct up, no regressions").run()
""" % (labels,), env_for(platform))
    create = platform.bodies("experiment/create")[0]
    assert {k: v for k, v in create.items() if k not in CREATE} == {
        "mode": "remote", "batch": "1230-prompt-v2", "baseline": True, "rule": "correct up, no regressions",
        "declared": {"prompt_version": "triage@v2", "model": "m1"}}
    assert create["evaluators"] == [
        {"name": "root_cause", "kind": "local", "data_type": "categorical", "labels": labels, "revision": "r1", "judge_model": "judge-1"},
        {"name": "steps", "kind": "local", "data_type": "numeric", "higher_is_better": False, "min_delta": 0.05},
        {"name": "plain", "kind": "local"}]
    # Declarations do not change how results are reported.
    evaluations = platform.bodies("experiment/record/add")[0]["records"][0]["evaluations"]
    assert [(e["name"], e["data_type"], e["value"], e["label"], e["assessment"]) for e in evaluations] == [
        ("root_cause", "categorical", None, "correct", ""), ("steps", "numeric", 3, "", ""), ("plain", "boolean", True, "", "pass")]


def test_mode_and_declaration_validation():
    from flashcat.genai import experiments as fx

    def define(**kw):
        return fx.experiment(name="x", task=lambda i, c: i, dataset=_local_dataset(), **kw)

    assert define().mode == "inproc" and define(mode="local").mode == "local"
    for mode in ("linked", "online", ""):  # linked experiments have no runner: their runs are already done.
        with pytest.raises(ValueError, match="inproc, local, remote"):
            define(mode=mode)
    with pytest.raises(ValueError, match="service"):
        define(declared={"service": "v2"})
    with pytest.raises(TypeError, match="declared"):
        define(declared="v2")
    for labels in (["wrong"], [{"pass": True}], [{"key": "wrong", "passed": False}]):
        with pytest.raises(ValueError, match="labels"):
            fx.evaluator("judge", labels=labels)
    for name in ("", None, 3):
        with pytest.raises(ValueError, match="non-empty name"):
            fx.evaluator(name)


def test_reported_output_is_what_the_span_records(platform, collector):
    """The output of a record goes through the span's serialization, truncation and masking."""
    run_py("""
from flashcat import genai
genai.init(service_name="order-ops-agent", metrics=False, instrumentations=[],
           masking=genai.MaskingConfig(extra_patterns=[("order", r"ORD-[0-9]+", "[ORDER]")]))
from flashcat.genai import experiments as fx
outputs = {"q1": {"answer": "mail a@b.com about ORD-17", "steps": 3}, "q2": "\u4e2d" * 40000, "q3": "call 13800138000"}
fx.experiment("outputs", lambda i, c: outputs[i["question"]], fx.pull_dataset("order-regression"), mode="remote").run()
genai.flush()
""", env_for(platform, collector))
    got = {r["item_key"][-1]: r["output"] for r in platform.bodies("experiment/record/add")[0]["records"]}
    assert got == {"1": {"answer": "mail [REDACTED:email] about [ORDER]", "steps": 3}, "2": "\u4e2d" * 32768 + "…[truncated]",
                   "3": "call [REDACTED:phone]"}
    for s in experiment_spans(collector):
        text = json.loads(s["attrs"]["gen_ai.output.messages"])[0]["parts"][0]["content"]
        output = got[s["attrs"]["flashcat.dataset.item_id"][-1]]
        assert text == (output if isinstance(output, str) else json.dumps(output, ensure_ascii=False))


def test_reported_output_stays_valid_json(monkeypatch):
    from flashcat import genai
    from flashcat.genai.experiments._runner import _reported_output, _shorter_output

    class Broken:
        def __repr__(self):
            raise RuntimeError("no repr")

    monkeypatch.setitem(genai._state, "masking", None)
    for value, want in (
            (None, None), (5, 5), (False, False), (["a", {"b": 1.5}], ["a", {"b": 1.5}]), ('{"a": 1}', '{"a": 1}'),
            ({"phone": 13800138000}, '{"phone": [REDACTED:phone]}'),  # Masking broke the JSON: the text goes out.
            ({"score": float("nan")}, '{"score": NaN}'),
            ({"a@b.com": 1, "c@d.com": 2}, '{"[REDACTED:email]": 1, "[REDACTED:email]": 2}'),  # Parsing would drop one.
            ("half \ud83d", "half ?"), (Broken(), None)):
        assert _reported_output(value) == want and type(_reported_output(value)) is type(want)
    monkeypatch.setitem(genai._state, "masking", genai.MaskingConfig(truncate_bytes=4))
    assert _reported_output("\u4e2d\u6587") == "\u4e2d…[truncated]"

    assert _shorter_output("x" * 400 + "…[truncated]") == "x" * 200 + "…[truncated]"
    assert _shorter_output({"k": "y" * 392}) == '{"k": "' + "y" * 193 + "…[truncated]"
    assert _shorter_output("x" * 100) is None and _shorter_output(None) is None


def test_an_output_over_the_platform_limit_is_cut_not_lost(platform):
    platform.max_output = 1024
    out, err = run_py(HEAD + """
answers = {"q1": "short", "q2": "\u4e2d" * 5000, "q3": {"k": "y" * 3000}}
res = fx.experiment("limits", lambda i, c: answers[i["question"]], fx.pull_dataset("order-regression"), mode="local").run()
print("RESULT:" + json.dumps({"outputs": [r.output for r in res.rows]}))
""", env_for(platform))
    batches = [b["records"] for b in platform.bodies("experiment/record/add")]
    assert [r["item_key"][-1] for r in batches[0]] == ["1", "2", "3"] and batches[0][0]["output"] == "short"
    final = {r["item_key"][-1]: r for b in batches for r in b}
    for key, head in (("2", "\u4e2d"), ("3", '{"k": "yyy')):
        output = final[key]["output"]
        assert output.startswith(head) and output.endswith("…[truncated]") and output.count("[truncated]") == 1
        assert 512 < len(json.dumps(output, ensure_ascii=False).encode()) <= 1024
    assert "1" not in [r["item_key"][-1] for b in batches[1:] for r in b]  # Only the rejected ones are sent again.
    assert "rejected" not in err and "could not be reported" not in err
    assert out["outputs"] == ["short", "\u4e2d" * 5000, {"k": "y" * 3000}]  # Rows keep the task's return value.


@pytest.mark.parametrize("mode", [None, "inproc", "remote"])
def test_a_partial_run_names_its_samples(platform, mode):
    script = HEAD + """
ds = fx.pull_dataset("order-regression")
kw = {} if %r is None else {"mode": %r}
def run(**args):
    fx.experiment("part", lambda i, c: "x", ds, **kw).run(**args)
run()
run(sample_size=3)
run(sample_size=2)
ds.records = ds.records[1:]
run()
""" % (mode, mode)
    run_py(script, env_for(platform))
    keys = [f"it_{i:012x}" for i in range(1, 4)]
    creates = platform.bodies("experiment/create")
    assert ["item_keys" in c for c in creates] == [False, False, True, True]
    assert [c["items"] for c in creates] == [3, 3, 2, 2]
    assert creates[2]["item_keys"] == keys[:2] and creates[3]["item_keys"] == keys[1:]

    platform.requests.clear()
    platform.skipped = 1  # The platform left a sample out of the pull: a full run of what was pulled is partial too.
    run_py(script, env_for(platform))
    assert platform.bodies("experiment/create")[0]["item_keys"] == keys
