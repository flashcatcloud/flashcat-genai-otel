"""The opt-in fake gateway (MOCK_LAB_GATEWAY_RATE): one gateway span per model request, in the caller's trace."""

from __future__ import annotations

import labkit  # noqa: F401  # first: puts the tool directory on sys.path (no conftest.py, see labkit)
import json
import random
from concurrent.futures import ThreadPoolExecutor

import mock_lab
import pytest
from labkit import Receiver, lab_env, label_lines, run_mock
from test_lab_scenarios import LEAK_WORDS, _strings, recount, without_scores

GATEWAY_APP = "llm-gateway-lab"
CONTENT_KEYS = ("gen_ai.input.messages", "gen_ai.output.messages", "gen_ai.system_instructions", "gen_ai.tool.definitions")

CASES = [
    # name, profile, force, seed, extra env
    ("kefu", "kefu", "scenario=normal", 1, {"MOCK_LAB_GATEWAY_RATE": "1"}),
    ("kefu-retry", "kefu", "scenario=retry_error", 1, {"MOCK_LAB_GATEWAY_RATE": "1"}),
    ("order", "order", "scenario=normal", 1, {"MOCK_LAB_GATEWAY_RATE": "1"}),
    ("rag", "rag", "scenario=normal", 1, {"MOCK_LAB_GATEWAY_RATE": "1"}),
    ("rag-no-usage", "rag", "scenario=big_return_no_usage", 1, {"MOCK_LAB_GATEWAY_RATE": "1"}),
    ("kefu-no-traceparent", "kefu", "scenario=normal", 1, {"MOCK_LAB_GATEWAY_RATE": "1", "FLASHCAT_PROPAGATE_TRACEPARENT": "false"}),
    ("kefu-rate-0", "kefu", "scenario=normal", 1, {"MOCK_LAB_GATEWAY_RATE": "0"}),
    ("kefu-custom-app", "kefu", "scenario=normal", 3, {"MOCK_LAB_GATEWAY_RATE": "1", "MOCK_LAB_GATEWAY_APP": "ai-gateway-x"}),
]
APPS = {"kefu": "cs-agent-lab", "order": "order-ops-agent-lab", "rag": "kb-qa-agent-lab"}


def _run(case, base):
    name, profile, force, seed, extra = case
    receiver = Receiver()
    try:
        proc = run_mock(["--profile", profile, "--once", "--lab-force", force], receiver=receiver,
                        env=lab_env(base / name / "labels", seed, MOCK_APP_SUFFIX="-lab", **extra))
        spans = receiver.spans()
    finally:
        receiver.close()
    return name, {"profile": profile, "proc": proc, "spans": spans, "labels": label_lines(proc.stdout)}


@pytest.fixture(scope="module")
def runs(tmp_path_factory):
    base = tmp_path_factory.mktemp("gateway-runs")
    with ThreadPoolExecutor(max_workers=6) as ex:
        return dict(ex.map(lambda c: _run(c, base), CASES))


def split(run, gateway_app=GATEWAY_APP):
    app = [s for s in run["spans"] if s["resource"].get("service.name") == APPS[run["profile"]]]
    gw = [s for s in run["spans"] if s["resource"].get("service.name") == gateway_app]
    assert len(app) + len(gw) == len(run["spans"])
    return app, gw


def label(run) -> dict:
    assert len(run["labels"]) == 1
    return json.loads(run["labels"][0])


@pytest.mark.parametrize("name", ["kefu", "kefu-retry", "order", "rag", "rag-no-usage"])
def test_one_gateway_span_per_model_call(runs, name):
    run = runs[name]
    assert run["proc"].returncode == 0, run["proc"].stderr[-3000:]
    lab = label(run)
    app, gw = split(run)
    exp = lab["expect"]
    assert lab["gateway"] is True
    assert exp["gateway_spans"] == len(gw) == exp["llm_calls"] > 0
    assert exp["spans"] == len(app), "expect.spans does not include gateway spans"
    assert {k: v for k, v in recount(app).items() if k != "gateway_spans"} == {k: v for k, v in without_scores(exp).items() if k != "gateway_spans"}
    assert f'"ok": {exp["spans"]},' in run["proc"].stderr  # the SDK's own export count is unchanged

    chats = {s["span_id"]: s for s in app if s["attrs"].get("gen_ai.operation.name") == "chat"}
    assert sorted(g["parent"] for g in gw) == sorted(chats), "each gateway span is a child of one instrumented chat span"
    trace_ids = {s["trace_id"] for s in run["spans"]}
    assert trace_ids == {lab["trace_id"]}
    for g in gw:
        c = chats[g["parent"]]
        ga, ca = g["attrs"], c["attrs"]
        assert g["name"] == c["name"] == f"chat {lab['model']}"
        assert ga["gen_ai.operation.name"] == "chat"
        assert ga["gen_ai.response.id"] == ca["gen_ai.response.id"]
        assert ga["gen_ai.request.model"] == ca["gen_ai.request.model"] == lab["model"]
        assert ga["gen_ai.response.model"] == ca["gen_ai.response.model"]
        assert ga["gen_ai.provider.name"] == ca["gen_ai.provider.name"]
        for key in ("gen_ai.usage.input_tokens", "gen_ai.usage.output_tokens", "gen_ai.usage.cache_read.input_tokens"):
            assert ga.get(key) == ca.get(key), (key, ga.get(key), ca.get(key))
        assert c["start"] <= g["start"] <= g["end"] <= c["end"]
        assert not set(CONTENT_KEYS) & set(ga) and "flashcat.genai.root" not in ga
        assert g["resource"]["deployment.environment.name"] == "prod"


def test_embeddings_have_no_gateway_span(runs):
    app, gw = split(runs["rag"])
    (emb,) = [s for s in app if s["attrs"].get("gen_ai.operation.name") == "embeddings"]
    assert all(g["parent"] != emb["span_id"] for g in gw)


def test_gateway_spans_without_usage(runs):
    app, gw = split(runs["rag-no-usage"])
    assert gw and all(not any(k.startswith("gen_ai.usage.") for k in g["attrs"]) for g in gw)


def test_no_traceparent_no_gateway_span(runs):
    run = runs["kefu-no-traceparent"]
    assert run["proc"].returncode == 0, run["proc"].stderr[-2000:]
    app, gw = split(run)
    lab = label(run)
    assert gw == [] and lab["gateway"] is True and lab["expect"]["gateway_spans"] == 0
    assert len(app) == lab["expect"]["spans"] == 4


def test_rate_zero_and_one_draw_the_same_run(runs):
    """The gateway draw has its own random generator: turning it on does not change the designed run."""
    off, on = label(runs["kefu-rate-0"]), label(runs["kefu"])
    assert off["gateway"] is False and off["expect"]["gateway_spans"] == 0 and split(runs["kefu-rate-0"])[1] == []
    keys = ("scenario", "intent", "tone", "paste", "model", "input")
    assert {k: off[k] for k in keys} == {k: on[k] for k in keys}
    assert {k: v for k, v in off["expect"].items() if k != "gateway_spans"} == {k: v for k, v in on["expect"].items() if k != "gateway_spans"}


def test_custom_gateway_app(runs):
    run = runs["kefu-custom-app"]
    app, gw = split(run, "ai-gateway-x")
    assert len(gw) == label(run)["expect"]["gateway_spans"] == 2


def test_gateway_spans_reveal_nothing(runs):
    for name, run in runs.items():
        for span in run["spans"]:
            if span["resource"].get("service.name") == APPS[run["profile"]]:
                continue
            resource = {k: v for k, v in span["resource"].items() if k != "service.name"}
            for text in [span["name"], *_strings(span["attrs"]), *_strings(resource)]:
                low = text.lower()
                assert "mock" not in low and "lab" not in low, (name, text[:120])
                for word in LEAK_WORDS:
                    assert word.lower() not in low, (name, word, text[:120])


def test_lab_spans_have_no_code_location(runs):
    """Lab mode defaults FLASHCAT_CODE_LOCATION to false: code.* would reveal mock_lab.py."""
    for run in runs.values():
        for s in run["spans"]:
            assert not any(k.startswith("code.") for k in s["attrs"])


@pytest.mark.parametrize("raw", ["2", "-0.1", "abc", "nan"])
def test_bad_gateway_rate_exits(raw, tmp_path):
    receiver = Receiver()
    try:
        proc = run_mock(["--profile", "kefu", "--app", "cs-agent-lab", "--once"], receiver=receiver,
                        env=lab_env(tmp_path / "labels", MOCK_LAB_GATEWAY_RATE=raw))
        requests = list(receiver.requests)
    finally:
        receiver.close()
    assert proc.returncode == 2 and "MOCK_LAB_GATEWAY_RATE" in proc.stderr
    assert requests == []


def test_gateway_variables_ignored_without_lab(tmp_path):
    receiver = Receiver()
    try:
        proc = run_mock(["--profile", "kefu", "--once"], receiver=receiver,
                        env={"MOCK_FAULT_RATE": "0", "MOCK_LAB_GATEWAY_RATE": "1"})
        spans = receiver.spans()
    finally:
        receiver.close()
    assert proc.returncode == 0, proc.stderr[-2000:]
    assert len(spans) == 3 and {s["resource"]["service.name"] for s in spans} == {"cs-agent"}


def test_fractional_rate_draws_from_its_own_generator():
    cfg = mock_lab.load_config("kefu", {"MOCK_LAB_GATEWAY_RATE": "0.25", "MOCK_LAB_SEED": "7"})
    lab = mock_lab.Lab("kefu", "cs-agent-lab", cfg, {})
    lab.gateway = object()  # stands in for the exporter; only the draw is tested here
    before = lab.rng.getstate()
    share = sum(lab._draw_gateway() for _ in range(4000)) / 4000
    assert abs(share - 0.25) < 0.03
    assert lab.rng.getstate() == before, "design draws are not affected"
    expected = random.Random("7/gateway")
    lab2 = mock_lab.Lab("kefu", "cs-agent-lab", cfg, {})
    lab2.gateway = object()
    assert [lab2._draw_gateway() for _ in range(50)] == [expected.random() < 0.25 for _ in range(50)]


def test_gateway_export_settings_follow_the_sdk_order():
    f = mock_lab.gateway_export_settings
    assert f({}) == (None, None)
    assert f({"OTEL_EXPORTER_OTLP_ENDPOINT": "http://h:4318/"}) == ("http://h:4318/v1/traces", None)
    assert f({"OTEL_EXPORTER_OTLP_ENDPOINT": "http://h:4318", "OTEL_EXPORTER_OTLP_TRACES_ENDPOINT": "http://t/v1/traces"}) == \
        ("http://t/v1/traces", None)
    assert f({"FLASHCAT_ENDPOINT": "http://f/v1/traces", "OTEL_EXPORTER_OTLP_TRACES_ENDPOINT": "http://t/v1/traces",
              "FLASHCAT_API_KEY": "k:s"}) == ("http://f/v1/traces", "k:s")


def test_gateway_exports_with_otel_endpoint_only(tmp_path):
    receiver = Receiver()
    try:
        proc = run_mock(["--profile", "kefu", "--once", "--lab-force", "scenario=normal"],
                        env=lab_env(tmp_path / "labels", 1, MOCK_APP_SUFFIX="-lab", MOCK_LAB_GATEWAY_RATE="1",
                                    OTEL_EXPORTER_OTLP_ENDPOINT=receiver.url, FLASHCAT_API_KEY="test:test"))
        spans = receiver.spans()
    finally:
        receiver.close()
    assert proc.returncode == 0, proc.stderr[-2000:]
    assert "gateway spans are not exported" not in proc.stderr
    gw = [s for s in spans if s["resource"]["service.name"] == GATEWAY_APP]
    assert len(gw) == 2 and len(spans) == 6



def test_gateway_uses_otel_exporter_headers(tmp_path):
    """No FLASHCAT_* at all: the endpoint and the Authorization header come from the OTEL_EXPORTER_OTLP_* variables."""
    from opentelemetry.proto.collector.trace.v1.trace_service_pb2 import ExportTraceServiceRequest

    receiver = Receiver()
    try:
        proc = run_mock(["--profile", "kefu", "--app", "cs-agent-lab", "--once", "--lab-force", "scenario=normal"],
                        env=lab_env(tmp_path / "labels", 1, MOCK_LAB_GATEWAY_RATE="1", OTEL_EXPORTER_OTLP_ENDPOINT=receiver.url,
                                    OTEL_EXPORTER_OTLP_HEADERS="Authorization=Basic%20Z3c6c2VjcmV0"))
        requests = [r for r in receiver.requests if r["path"] == "/v1/traces"]
    finally:
        receiver.close()
    assert proc.returncode == 0, proc.stderr[-2000:]
    by_service: dict = {}
    for r in requests:
        req = ExportTraceServiceRequest()
        req.ParseFromString(r["body"])
        for rs in req.resource_spans:
            name = next(kv.value.string_value for kv in rs.resource.attributes if kv.key == "service.name")
            by_service.setdefault(name, []).append((r["headers"].get("authorization"), sum(len(ss.spans) for ss in rs.scope_spans)))
    assert sum(n for _, n in by_service[GATEWAY_APP]) == 2
    assert {auth for auth, _ in by_service[GATEWAY_APP]} == {"Basic Z3c6c2VjcmV0"}
    assert {auth for auth, _ in by_service["cs-agent-lab"]} == {"Basic Z3c6c2VjcmV0"}
