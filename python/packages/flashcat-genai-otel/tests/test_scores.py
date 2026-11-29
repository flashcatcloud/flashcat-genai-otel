"""genai.score(): subject, event attributes, export, lifecycle and diagnostics (contract §10)."""

from __future__ import annotations

import datetime as dt
import json
import os
import subprocess
import sys
import textwrap
import time

import pytest

from conftest import basic

TRACE = "bcdf78d62b7df8e8edf8a177a3ea8c64"
SPAN = "9f2c41aa0b1c2d3e"
KEY = "fck_test:s3cret"


def env(collector, **extra) -> dict:
    return {"FLASHCAT_ENDPOINT": collector.url + "/v1/traces", "FLASHCAT_API_KEY": KEY, **extra}


HEAD = """
import json
from flashcat import genai
genai.init(service_name="score-app", metrics=False, instrumentations=[])
"""
TAIL = """
genai.flush()
print("RESULT:" + json.dumps({"r": r, "diag": genai.diagnostics()}, default=str))
"""


def script(body: str) -> str:
    return HEAD + textwrap.dedent(body) + TAIL


def only(records: list[dict]) -> dict:
    assert len(records) == 1, records
    return records[0]


# ---------------------------------------------------------------------------
# Subject (contract §10: span > run > active span's run > session)
# ---------------------------------------------------------------------------


def test_span_subject(collector, run_script):
    out = run_script(script(f'r = genai.score("tool_output_ok", label="irrelevant", trace_id="{TRACE}", span_id="{SPAN.upper()}")'),
                     env(collector))
    rec = only(collector.logs())
    assert out["r"] is True
    assert rec["trace_id"] == TRACE and rec["span_id"] == SPAN and rec["flags"] & 0x01 == 1  # sampled
    assert rec["attrs"]["flashcat.score.subject_type"] == "span"
    assert out["diag"]["scores"]["sent"] == 1


def test_run_subject_with_explicit_trace_id(collector, run_script):
    out = run_script(script(f'''
        @genai.agent("kefu")
        def other():
            # An explicit trace_id wins over the active span.
            return genai.score("user_feedback", value=False, comment="答非所问", trace_id="{TRACE}")
        r = other()
        '''), env(collector))
    rec = only(collector.logs())
    assert out["r"] is True
    assert rec["trace_id"] == TRACE and rec["span_id"] == "" and rec["flags"] & 0x01 == 1  # sampled
    assert rec["attrs"]["flashcat.score.subject_type"] == "run"


def test_active_span_scores_the_run_not_the_tool(collector, run_script):
    out = run_script(script('''
        from opentelemetry import trace
        ids = {}

        @genai.tool("lookup")
        def lookup():
            ctx = trace.get_current_span().get_span_context()
            ids["trace"], ids["span"] = format(ctx.trace_id, "032x"), format(ctx.span_id, "016x")
            return genai.score("ticket_resolved", value=True, source="outcome")

        @genai.agent("kefu")
        def run():
            return lookup()

        with genai.session(conversation_id="c-42"):
            ok = run()
        r = dict(ok=ok, **ids)
        '''), env(collector))
    rec = only(collector.logs())
    tool = [s for s in collector.spans() if s["attrs"].get("gen_ai.operation.name") == "execute_tool"][0]
    assert out["r"]["ok"] is True
    # The record carries the active (tool) span's context; the subject is still the whole run (contract §3.2, §5.2).
    assert rec["trace_id"] == out["r"]["trace"] == tool["trace_id"]
    assert rec["span_id"] == out["r"]["span"] == tool["span_id"]
    assert rec["flags"] & 0x01 == 1  # sampled
    assert rec["attrs"]["flashcat.score.subject_type"] == "run"
    assert rec["attrs"]["gen_ai.conversation.id"] == "c-42"  # from genai.session around the call


def test_session_subject(collector, run_script):
    out = run_script(script('r = genai.score("csat", value=4, session_id="order-3f9a1c2b7d")'), env(collector))
    rec = only(collector.logs())
    assert out["r"] is True
    assert rec["trace_id"] == "" and rec["span_id"] == ""
    assert rec["attrs"]["flashcat.score.subject_type"] == "session"
    assert rec["attrs"]["gen_ai.conversation.id"] == "order-3f9a1c2b7d"


def test_no_subject_returns_false_and_warns_once(collector):
    code = HEAD + textwrap.dedent('''
        r = [genai.score("csat", value=4), genai.score("csat", value=5)]
        ''') + TAIL
    p = subprocess.run([sys.executable, "-c", code], env=_clean(env(collector)), capture_output=True, text=True, timeout=60)
    assert p.returncode == 0, p.stderr
    out = json.loads(p.stdout.split("RESULT:")[-1])
    assert out["r"] == [False, False]
    assert out["diag"]["scores"]["dropped_no_subject"] == 2 and out["diag"]["scores"]["sent"] == 0
    assert p.stderr.count("score() 没有对象") == 1
    assert collector.logs() == []


def _clean(extra: dict) -> dict:
    e = {k: v for k, v in os.environ.items() if not k.startswith(("OTEL_", "FLASHCAT_")) and "proxy" not in k.lower()}
    e.update(extra)
    return e


@pytest.mark.parametrize("call, reason", [
    ('genai.score("x", value=1, trace_id="xyz")', "invalid_trace_id"),
    (f'genai.score("x", value=1, trace_id="0x{TRACE[2:]}")', "invalid_trace_id"),
    ('genai.score("x", value=1, trace_id="' + "0" * 32 + '")', "invalid_trace_id"),
    (f'genai.score("x", value=1, span_id="{SPAN}")', "span_id_without_trace_id"),
    (f'genai.score("x", value=1, trace_id="{TRACE}", span_id="12")', "invalid_span_id"),
    (f'genai.score("x", trace_id="{TRACE}")', "missing_value"),
    (f'genai.score("x", value=float("nan"), trace_id="{TRACE}")', "invalid_value"),
    (f'genai.score("x", value="good", trace_id="{TRACE}")', "invalid_value"),
    (f'genai.score("x", label=3, trace_id="{TRACE}")', "invalid_label"),
    (f'genai.score("", value=1, trace_id="{TRACE}")', "invalid_name"),
    (f'genai.score("x", value=1, assessment="ok", trace_id="{TRACE}")', "invalid_assessment"),
    (f'genai.score("x", value=1, timestamp="now", trace_id="{TRACE}")', "invalid_timestamp"),
])
def test_invalid_arguments(collector, run_script, call, reason):
    out = run_script(script(f"r = {call}"), env(collector))
    assert out["r"] is False
    assert out["diag"]["scores"]["dropped_invalid"] == 1 and out["diag"]["scores"]["sent"] == 0
    assert collector.logs() == []


def test_errors_never_reach_the_application(collector, run_script):
    out = run_script(script(f'''
        genai._scores._get_pipeline = lambda: (_ for _ in ()).throw(RuntimeError("boom"))
        r = genai.score("x", value=1, trace_id="{TRACE}")
        '''), env(collector))
    assert out["r"] is False and out["diag"]["scores"]["dropped_invalid"] == 1


# ---------------------------------------------------------------------------
# Event attributes (contract §3.2, §5.2)
# ---------------------------------------------------------------------------


def test_event_format_and_attributes(collector, run_script):
    out = run_script(script(f'''
        import datetime as dt
        r = [
            genai.score("user_feedback", value=True, trace_id="{TRACE}"),
            genai.score("csat", value=3, label="x", comment="ok", source="external", author="crm", score_id="s-1",
                        assessment="pass", timestamp=dt.datetime(2026, 11, 29, 8, 0, 0, 250000, tzinfo=dt.timezone.utc),
                        metadata={{"ticket": "T-1", "n": 2}}, trace_id="{TRACE}"),
            genai.score("csat", value=2.5, timestamp=1764403200.5, metadata={{"bad": {{1, 2}}}}, source="annotation",
                        trace_id="{TRACE}"),
        ]
        '''), env(collector))
    assert out["r"] == [True, True, True]
    recs = sorted(collector.logs(), key=lambda r: (r["attrs"]["gen_ai.evaluation.name"], r["attrs"].get("flashcat.score.id", "")))
    replaced, full, boolean = recs
    for rec in recs:
        assert rec["event_name"] == "gen_ai.evaluation.result" and rec["attrs"]["event.name"] == "gen_ai.evaluation.result"
        assert rec["severity_number"] == 9 and rec["body"] is None  # INFO, no body
        assert rec["scope"] == "flashcat.genai"
        assert rec["resource"]["service.name"] == "score-app"
        assert "flashcat.score.data_type" not in rec["attrs"]  # never written by score()

    # value=True stays a boolean (bool is checked before int); the ingest endpoint infers data_type boolean from it.
    assert boolean["kinds"]["gen_ai.evaluation.score.value"] == "bool_value"
    assert boolean["attrs"]["gen_ai.evaluation.score.value"] is True
    assert boolean["attrs"]["flashcat.score.source"] == "feedback"
    assert {"gen_ai.evaluation.score.label", "gen_ai.evaluation.explanation", "flashcat.score.author",
            "flashcat.score.assessment", "flashcat.score.id", "flashcat.score.metadata"}.isdisjoint(boolean["attrs"])
    assert abs(boolean["time_unix_nano"] - time.time_ns()) < 120 * 10**9  # no timestamp: now

    a = full["attrs"]
    assert full["kinds"]["gen_ai.evaluation.score.value"] == "double_value" and a["gen_ai.evaluation.score.value"] == 3.0
    assert a["gen_ai.evaluation.score.label"] == "x" and a["gen_ai.evaluation.explanation"] == "ok"
    assert a["flashcat.score.source"] == "external" and a["flashcat.score.author"] == "crm"
    assert a["flashcat.score.id"] == "s-1" and a["flashcat.score.assessment"] == "pass"
    assert json.loads(a["flashcat.score.metadata"]) == {"ticket": "T-1", "n": 2}
    assert full["kinds"]["flashcat.score.metadata"] == "string_value"
    assert full["time_unix_nano"] == int(dt.datetime(2026, 11, 29, 8, 0, 0, 250000, tzinfo=dt.timezone.utc).timestamp() * 10**6) * 1000

    assert replaced["attrs"]["flashcat.score.source"] == "feedback"  # annotation is a platform source
    assert "flashcat.score.metadata" not in replaced["attrs"]  # sets are not JSON: metadata dropped, score sent
    assert replaced["time_unix_nano"] == 1764403200500000000
    s = out["diag"]["scores"]
    assert s["sent"] == 3 and s["source_replaced"] == 1 and s["metadata_dropped"] == 1


def test_explanation_masked_and_truncated(collector, run_script):
    out = run_script(script(f'''
        big = "长" * 200_000  # 600,000 UTF-8 bytes, above the 512 KiB L3 limit
        r = [genai.score("a", comment="请回电 13812345678 或写信 li@corp.com", trace_id="{TRACE}"),
             genai.score("b", value=1, comment=big, trace_id="{TRACE}")]
        '''), env(collector))  # content capture is off: the explanation is masked anyway
    assert out["r"] == [True, True]
    recs = {r["attrs"]["gen_ai.evaluation.name"]: r for r in collector.logs()}
    masked = recs["a"]["attrs"]
    assert masked["gen_ai.evaluation.explanation"] == "请回电 [REDACTED:phone] 或写信 [REDACTED:email]"
    assert "flashcat.content_truncated" not in masked
    cut = recs["b"]["attrs"]
    assert len(cut["gen_ai.evaluation.explanation"].encode()) <= 512 * 1024
    assert cut["gen_ai.evaluation.explanation"] == "长" * (512 * 1024 // 3)
    assert cut["flashcat.content_truncated"] is True


def test_custom_masking_rules_apply_to_explanations(collector, run_script):
    run_script(f'''
        import json
        from flashcat import genai
        genai.init(service_name="score-app", metrics=False, instrumentations=[],
                   masking=genai.MaskingConfig(extra_patterns=[("order", r"ORD-\\d+", "[ORDER]")]))
        r = genai.score("a", comment="ORD-123 没到", trace_id="{TRACE}")
        genai.flush()
        ''', env(collector))
    assert only(collector.logs())["attrs"]["gen_ai.evaluation.explanation"] == "[ORDER] 没到"


# ---------------------------------------------------------------------------
# Export
# ---------------------------------------------------------------------------


def test_export_request_auth_gzip_and_resource(collector, run_script):
    out = run_script(script(f'r = genai.score("user_feedback", value=False, trace_id="{TRACE}")'),
                     env(collector, FLASHCAT_ENVIRONMENT="staging"))
    reqs = [r for r in collector.requests if r["path"] == "/v1/logs"]
    assert len(reqs) == 1
    hdrs = {k.lower(): v for k, v in reqs[0]["headers"].items()}
    assert hdrs["authorization"] == basic(KEY)
    assert hdrs["content-encoding"] == "gzip" and hdrs["content-type"] == "application/x-protobuf"
    assert "traceparent" not in hdrs
    rec = only(collector.logs())
    assert rec["resource"]["deployment.environment.name"] == "staging"
    assert rec["resource"]["telemetry.distro.name"] == "flashcat-genai-otel"
    assert out["diag"]["scores"]["export"]["ok"] == 1
    assert out["diag"]["export"]["ok"] == 0  # span counts stay separate from log records


@pytest.mark.parametrize("variables, path", [
    ({"FLASHCAT_LOGS_ENDPOINT": "/custom/logs", "OTEL_EXPORTER_OTLP_LOGS_ENDPOINT": "/otel/logs"}, "/custom/logs"),
    ({"OTEL_EXPORTER_OTLP_LOGS_ENDPOINT": "/otel/logs"}, "/otel/logs"),
    ({}, "/v1/logs"),
])
def test_logs_endpoint_sources(collector, run_script, variables, path):
    extra = {k: collector.url + v for k, v in variables.items()}
    out = run_script(script(f'r = genai.score("x", value=1, trace_id="{TRACE}")'), env(collector, **extra))
    assert out["r"] is True
    assert [r["path"] for r in collector.requests if "logs" in r["path"]] == [path]


def test_logs_endpoint_from_otlp_base(collector, run_script):
    out = run_script(script(f'r = genai.score("x", value=1, trace_id="{TRACE}")'),
                     {"OTEL_EXPORTER_OTLP_ENDPOINT": collector.url, "FLASHCAT_API_KEY": KEY})
    assert out["r"] is True and [r["path"] for r in collector.requests if "logs" in r["path"]] == ["/v1/logs"]


def test_resolve_logs_endpoint(monkeypatch):
    from flashcat.genai import _config

    for k in list(os.environ):
        if k.startswith(("FLASHCAT_", "OTEL_")):
            monkeypatch.delenv(k)

    def resolve(endpoint=None):
        return _config.resolve("svc", None, endpoint, None, "auto", False, [], [], True, None, 10, 5, False).logs_endpoint

    assert resolve() is None
    assert resolve("https://in.example.com/v1/traces") == "https://in.example.com/v1/logs"
    assert resolve("https://in.example.com/otlp/traces") is None  # no /v1/traces suffix: nothing to derive
    monkeypatch.setenv("OTEL_EXPORTER_OTLP_LOGS_ENDPOINT", "https://otel.example.com/v1/logs")
    assert resolve("https://in.example.com/v1/traces") == "https://otel.example.com/v1/logs"
    monkeypatch.setenv("FLASHCAT_LOGS_ENDPOINT", "https://fc.example.com/v1/logs")
    assert resolve("https://in.example.com/v1/traces") == "https://fc.example.com/v1/logs"


@pytest.mark.parametrize("head, variables, reason", [
    ('genai.init(service_name="s", metrics=False, instrumentations=[])', {"FLASHCAT_ENDPOINT": None}, "no_endpoint"),
    ('genai.init(service_name="s", metrics=False, instrumentations=[])', {"FLASHCAT_API_KEY": None}, "no_api_key"),
    ('genai.init(service_name="s", metrics=False, instrumentations=[], exporter="none")', {}, "exporter_none"),
    ('genai.init(service_name="s", metrics=False, instrumentations=[])', {"FLASHCAT_DISABLED": "true"}, "disabled"),
    ('genai.init(metrics=False, instrumentations=[])', {}, "exporter_none"),  # no service name: export is off
    ("", {}, "not_initialized"),
])
def test_unavailable_pipeline_returns_false(collector, run_script, head, variables, reason):
    e = env(collector)
    for k, v in variables.items():
        if v is None:
            e.pop(k)
        else:
            e[k] = v
    out = run_script(f'''
        import json
        from flashcat import genai
        {head}
        r = [genai.score("x", value=1, trace_id="{TRACE}"), genai.score("x", value=2, trace_id="{TRACE}")]
        genai.flush()
        print("RESULT:" + json.dumps({{"r": r, "diag": genai.diagnostics()}}, default=str))
        ''', e)
    assert out["r"] == [False, False]
    s = out["diag"]["scores"]
    assert s["dropped_unavailable"] == 2 and s["sent"] == 0 and s["pipeline"] == reason
    assert s["export"]["ok"] == 0
    assert collector.logs() == []


def test_scenario_c_builds_its_own_logs_pipeline(collector, run_script):
    out = run_script(f'''
        import json
        from opentelemetry import trace
        from opentelemetry.sdk.resources import Resource
        from opentelemetry.sdk.trace import TracerProvider
        trace.set_tracer_provider(TracerProvider(resource=Resource.create({{"service.name": "apm-svc"}})))
        from flashcat import genai
        d = genai.init(service_name="apm-svc", metrics=False, instrumentations=[])
        r = genai.score("x", value=1, trace_id="{TRACE}")
        genai.flush()
        print("RESULT:" + json.dumps({{"r": r, "mode": d["provider"], "diag": genai.diagnostics()}}, default=str))
        ''', env(collector, OTEL_EXPORTER_OTLP_TRACES_ENDPOINT=collector.url + "/v1/traces"))
    assert out["mode"]["situation"] == "C" and out["mode"]["exporter_mode"] == "reuse"
    assert out["r"] is True and out["diag"]["scores"]["pipeline"] == "active"
    assert only(collector.logs())["resource"]["service.name"] == "apm-svc"


def test_global_logger_provider_untouched(collector, run_script):
    out = run_script(script(f'''
        from opentelemetry import _logs
        r = [genai.score("x", value=1, trace_id="{TRACE}"), type(_logs.get_logger_provider()).__name__,
             genai._scores.provider()._at_exit_handler]
        '''), env(collector))
    assert out["r"] == [True, "ProxyLoggerProvider", None]


# ---------------------------------------------------------------------------
# Lifecycle (contract §9)
# ---------------------------------------------------------------------------


def test_flush_sends_logs(collector, run_script):
    # A 60-second batch delay: only flush() can send the record before the check.
    out = run_script(f'''
        import json
        from flashcat import genai
        genai.init(service_name="s", metrics=False, instrumentations=[])
        r = genai.score("x", value=1, trace_id="{TRACE}")
        ok = genai.flush(5)
        print("RESULT:" + json.dumps({{"ok": ok, "export": genai.diagnostics()["scores"]["export"]}}), flush=True)
        import os
        os._exit(0)  # skip the exit hook: the record must already be out
        ''', env(collector, OTEL_BLRP_SCHEDULE_DELAY="60000"))
    assert out["ok"] is True and out["export"]["ok"] == 1
    assert len(collector.logs()) == 1


@pytest.mark.parametrize("how", ["explicit", "exit"])
def test_shutdown_keeps_deadline_against_blackhole(blackhole, how):
    url, held = blackhole
    stop = "t0 = time.monotonic(); genai.shutdown(); took = time.monotonic() - t0" if how == "explicit" else "took = None"
    code = textwrap.dedent(f'''
        import json, time
        from flashcat import genai
        genai.init(service_name="s", metrics=False, instrumentations=[])
        r = genai.score("x", value=1, trace_id="{TRACE}")
        {stop}
        print("RESULT:" + json.dumps({{"r": r, "took": took, "end": time.time()}}), flush=True)
        if took is not None:
            print("DIAG:" + json.dumps(genai.diagnostics()["scores"]), flush=True)
        ''')
    p = subprocess.run([sys.executable, "-c", code], env=_clean({"FLASHCAT_ENDPOINT": url + "/v1/traces", "FLASHCAT_API_KEY": KEY,
                                                               "FLASHCAT_SHUTDOWN_TIMEOUT": "1"}),
                       capture_output=True, text=True, timeout=30)
    exited = time.time()
    assert p.returncode == 0, p.stderr
    out = json.loads(p.stdout.split("RESULT:")[1].splitlines()[0])
    assert out["r"] is True
    assert exited - out["end"] <= 1 + 1  # shutdown_timeout + 1 second
    if how == "explicit":
        assert 0.8 <= out["took"] <= 1.5
        diag = json.loads(p.stdout.split("DIAG:")[1])
        # The last request times out right at the deadline (network) or is still running when it passes (dropped_timeout).
        assert diag["export"]["network"] + diag["export"].get("dropped_timeout", 0) == 1 and diag["export"]["ok"] == 0
    assert len(held) >= 1  # the record did reach the endpoint


def test_score_after_shutdown_returns_false(collector, run_script):
    out = run_script(f'''
        import json
        from flashcat import genai
        genai.init(service_name="s", metrics=False, instrumentations=[])
        first = genai.score("x", value=1, trace_id="{TRACE}")
        genai.shutdown(2)
        r = [first, genai.score("x", value=2, trace_id="{TRACE}")]
        print("RESULT:" + json.dumps({{"r": r, "diag": genai.diagnostics()["scores"]}}))
        ''', env(collector))
    assert out["r"] == [True, False]
    assert out["diag"]["dropped_unavailable"] == 1 and out["diag"]["pipeline"] == "shut_down"
    assert out["diag"]["export"]["ok"] == 1 and len(collector.logs()) == 1


def test_partial_success_counted(collector, run_script):
    from opentelemetry.proto.collector.logs.v1.logs_service_pb2 import ExportLogsPartialSuccess, ExportLogsServiceResponse

    collector.body = ExportLogsServiceResponse(partial_success=ExportLogsPartialSuccess(
        rejected_log_records=1, error_message="source_not_allowed")).SerializeToString()
    out = run_script(script(f'''
        r = [genai.score("a", value=1, trace_id="{TRACE}"), genai.score("b", value=2, trace_id="{TRACE}")]
        '''), env(collector))
    export = out["diag"]["scores"]["export"]
    assert export["rejected_log_records"] == 1 and export["ok"] == 1
    assert "source_not_allowed" in export["last_error"]


def test_log_stats_drop_pending_counts_records():
    from flashcat.genai._export import ExportStats

    stats = ExportStats("logs")
    stats.start_batch(3, "logs")
    stats.drop_pending()
    snap = stats.snapshot()
    assert snap["dropped_timeout"] == 3 and "metrics_dropped_timeout" not in snap and snap["rejected_log_records"] == 0


def test_expired_log_export_sends_nothing(monkeypatch):
    import requests
    from opentelemetry.sdk._logs.export import LogRecordExportResult

    from flashcat.genai._export import ExportStats, log_exporter
    from flashcat.genai._lifecycle import ExportControl

    monkeypatch.setattr(requests.Session, "request", lambda *a, **k: pytest.fail("expired exports must not send requests"))
    control, stats = ExportControl(), ExportStats("logs")
    control.begin(time.monotonic() - 1, shutdown=True)
    exporter = log_exporter("http://127.0.0.1:19119/v1/logs", None, 10, stats, control)
    assert exporter.export([None, None]) is LogRecordExportResult.FAILURE
    assert stats.snapshot()["dropped_timeout"] == 2
    exporter.shutdown()


@pytest.mark.parametrize("failure, retried", [(503, True), (400, False)])
def test_log_export_retries_like_spans_when_closing(monkeypatch, failure, retried):
    import requests
    from opentelemetry._logs import LogRecord
    from opentelemetry.sdk._logs import ReadWriteLogRecord
    from opentelemetry.sdk._logs.export import LogRecordExportResult

    from flashcat.genai._export import ExportStats, log_exporter
    from flashcat.genai._lifecycle import ExportControl

    calls = []

    def request(self, *args, **kwargs):
        calls.append(kwargs["timeout"])
        response = requests.Response()
        response.status_code, response._content = (failure if len(calls) == 1 else 200), b""
        return response

    monkeypatch.setattr(requests.Session, "request", request)
    control, stats = ExportControl(), ExportStats("logs")
    control.begin(time.monotonic() + 5, shutdown=True)
    exporter = log_exporter("http://127.0.0.1:19119/v1/logs", None, 10, stats, control)
    rec = ReadWriteLogRecord(LogRecord(timestamp=1, attributes={"a": 1}))
    result = exporter.export([rec])
    assert len(calls) == (2 if retried else 1) and all(0 < c.total <= 5 for c in calls)
    snap = stats.snapshot()
    if retried:
        assert result is LogRecordExportResult.SUCCESS and snap["ok"] == 1
    else:
        assert result is LogRecordExportResult.FAILURE and snap["http_400"] == 1 and snap["ok"] == 0
    exporter.shutdown()


def test_http_errors_counted(collector, run_script):
    collector.status = 401
    out = run_script(script(f'r = genai.score("a", value=1, trace_id="{TRACE}")'), env(collector))
    export = out["diag"]["scores"]["export"]
    assert out["r"] is True  # queued; the server's answer is only visible in diagnostics
    assert export["http_401"] == 1 and export["ok"] == 0 and "401" in export["last_error"]


# ---------------------------------------------------------------------------
# Diagnostics (contract §8, §10)
# ---------------------------------------------------------------------------


def test_diagnostics_field_only_after_score(collector, run_script):
    out = run_script(script('''
        before = "scores" in genai.diagnostics()
        r = genai.score("x", value=1, session_id="s-1")
        r = dict(before=before, r=r)
        '''), env(collector))
    assert out["r"] == {"before": False, "r": True}
    s = out["diag"]["scores"]
    assert set(s) == {"sent", "dropped_no_subject", "dropped_invalid", "dropped_unavailable", "source_replaced",
                      "metadata_dropped", "pipeline", "export"}
    assert s["pipeline"] == "active"
    assert set(s["export"]) >= {"ok", "network", "rejected_log_records", "last_error"}
    assert s["export"]["last_error"] is None


def test_init_without_score_has_no_scores_field(collector, run_script):
    out = run_script(script("r = None"), env(collector))
    assert "scores" not in out["diag"]


def test_score_is_exported():
    from flashcat import genai

    assert "score" in genai.__all__ and genai.score is genai._scores.score
