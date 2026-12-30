"""Experiment marks from outside the process (contract §11.8): the FLASHCAT_ACCEPT_EXPERIMENT switch, marks in baggage,
the WSGI and ASGI middleware, and experiment_mark()."""

from __future__ import annotations

import logging

import pytest
from opentelemetry import baggage, trace
from opentelemetry import context as otel_context
from opentelemetry.sdk.trace import TracerProvider
from opentelemetry.sdk.trace.export import SimpleSpanProcessor
from opentelemetry.sdk.trace.export.in_memory_span_exporter import InMemorySpanExporter

from flashcat import genai
from flashcat.genai import _config, _semantics
from flashcat.genai._processors import ContextEnricher
from flashcat.genai._semantics import experiment_scope

EXP, ITEM, EXEC = "flashcat.experiment.id", "flashcat.dataset.item_id", "flashcat.experiment.exec"
KEY = "it_000000000001"
TRACE_ID = "0af7651916cd43dd8448eb211c80319c"
TRACEPARENT = f"00-{TRACE_ID}-b7ad6b7169203331-01"
MARKS = f"{EXP}=12,{ITEM}={KEY},{EXEC}=2.1"


class Recorder:
    def __init__(self, accept: bool) -> None:
        self.mem = InMemorySpanExporter()
        self.provider = TracerProvider()
        self.provider.add_span_processor(ContextEnricher(accept_experiment=accept))
        self.provider.add_span_processor(SimpleSpanProcessor(self.mem))
        self.tracer = self.provider.get_tracer("other.lib")

    def span(self, name: str, ctx=None, attributes=None) -> None:
        self.tracer.start_span(name, context=ctx, attributes=attributes).end()

    def get(self, name: str):
        return next(s for s in self.mem.get_finished_spans() if s.name == name)

    def marks(self, name: str) -> tuple:
        a = self.get(name).attributes
        return tuple(a.get(k) for k in (EXP, ITEM, EXEC))


@pytest.fixture
def on():
    return Recorder(accept=True)


@pytest.fixture
def off():
    return Recorder(accept=False)


def with_baggage(**values):
    ctx = otel_context.Context()
    for k, v in values.items():
        ctx = baggage.set_baggage({"exp": EXP, "item": ITEM, "exec_no": EXEC}.get(k, k), v, ctx)
    return ctx


# ---------------------------------------------------------------------------
# The switch and marks in baggage
# ---------------------------------------------------------------------------


def test_baggage_is_not_read_with_the_switch_off(off, monkeypatch):
    def fail(*_a, **_k):
        raise AssertionError("baggage was read")

    ctx = with_baggage(exp="12", item=KEY, exec_no="2.1")
    monkeypatch.setattr("flashcat.genai._processors.baggage_marks", fail)
    monkeypatch.setattr(baggage, "get_baggage", fail)
    off.span("s", ctx)
    assert off.marks("s") == (None, None, None)


@pytest.mark.parametrize("values,want", [
    ({"exp": "12", "item": KEY, "exec_no": "2.1"}, ("12", KEY, "2.1")),
    ({"exp": "12", "item": KEY}, ("12", KEY, None)),
    # A malformed execution number is dropped, the other two are kept.
    *[({"exp": "12", "item": KEY, "exec_no": v}, ("12", KEY, None))
      for v in ("0.1", "1.0", "1.01", "2", "1.1.1", "10000.1", "1.1\n", "٢.1", "a.b", "")],
    # The experiment ID and the item key count only together.
    ({"exp": "12", "exec_no": "2.1"}, (None, None, None)),
    ({"item": KEY, "exec_no": "2.1"}, (None, None, None)),
    ({"exp": "exp-1", "item": KEY}, (None, None, None)),
    ({"exp": "12", "item": "a" * 65}, (None, None, None)),
    ({"tenant": "a"}, (None, None, None)),
])
def test_marks_from_baggage(on, values, want):
    with on.tracer.start_as_current_span("root", context=with_baggage(**values)):
        on.span("child")  # Inherits from the parent span: the current context holds no baggage here.
    assert on.marks("root") == want and on.marks("child") == want


def test_existing_marks_win_over_baggage(on):
    other = with_baggage(exp="99", item="it_other", exec_no="9.9")
    token = otel_context.attach(other)
    try:
        with genai.experiment_mark("12", KEY, "2.1"):
            on.span("explicit")
        # A span that starts with its own mark is not completed from baggage.
        on.span("own", attributes={EXP: "5"})
        # Marks without an execution number, as the runner sets them, must not get one from baggage.
        ctx = otel_context.set_value(_semantics.EXPERIMENT_KEY, "12", other)
        on.span("runner", otel_context.set_value(_semantics.ITEM_KEY, KEY, ctx))
        on.span("summary", ctx)
    finally:
        otel_context.detach(token)
    parent = on.tracer.start_span("parent", context=otel_context.Context(), attributes={EXP: "7", ITEM: "it_x"})
    on.span("inherited", trace.set_span_in_context(parent, other))
    parent.end()
    assert on.marks("explicit") == ("12", KEY, "2.1")
    assert on.marks("own") == ("5", None, None)
    assert on.marks("runner") == ("12", KEY, None)
    assert on.marks("summary") == ("12", None, None)
    assert on.marks("inherited") == ("7", "it_x", None)


def test_execution_number_is_inherited_with_its_marks(off):
    with genai.experiment_mark("12", KEY, "2.1"):
        parent = off.tracer.start_span("parent")
    bare = trace.set_span_in_context(parent, otel_context.Context())
    off.span("child", bare)
    # Marks in the context without an execution number are not mixed with the parent's.
    ctx = otel_context.set_value(_semantics.ITEM_KEY, "it_x", otel_context.set_value(_semantics.EXPERIMENT_KEY, "13", bare))
    off.span("runner", ctx)
    parent.end()
    assert off.marks("parent") == off.marks("child") == ("12", KEY, "2.1")
    assert off.marks("runner") == ("13", "it_x", None)


@pytest.mark.parametrize("value,enabled,problem", [(None, False, False), ("false", False, False), ("true", True, False),
                                                   ("ON", True, False), ("1", True, False), ("maybe", False, True)])
def test_switch_from_the_environment(monkeypatch, value, enabled, problem):
    monkeypatch.delenv("FLASHCAT_ACCEPT_EXPERIMENT", raising=False)
    if value is not None:
        monkeypatch.setenv("FLASHCAT_ACCEPT_EXPERIMENT", value)
    s = _config.resolve("svc", None, None, None, "none", False, [], [], True, None, 10, 5, False)
    assert s.accept_experiment is enabled
    assert any("FLASHCAT_ACCEPT_EXPERIMENT" in p for p in s.problems) is problem


@pytest.mark.parametrize("env,accepted", [({}, False), ({"FLASHCAT_ACCEPT_EXPERIMENT": "true"}, True)])
def test_service_end_to_end(collector, run_script, env, accepted):
    """A service with init() and the WSGI middleware, called with the request headers of an experiment."""
    diag = run_script(f"""
        import json
        from flashcat import genai
        genai.init(service_name="kefu-agent", metrics=False, instrumentations=[])

        @genai.tool("search_kb")
        def search_kb(q):
            return q

        @genai.agent("kefu")
        def answer(q):
            return search_kb(q)

        def app(environ, start_response):
            answer("hi")
            start_response("200 OK", [])
            return [b"ok"]

        environ = {{"HTTP_TRACEPARENT": "{TRACEPARENT}", "HTTP_BAGGAGE": "{MARKS}"}}
        genai.WSGIMiddleware(app)(environ, lambda *a: None)
        answer("later")  # Outside the request.
        genai.flush()
        print("RESULT:" + json.dumps(genai.diagnostics()))
        """, {"FLASHCAT_ENDPOINT": collector.url + "/v1/traces", "FLASHCAT_API_KEY": "k:s", **env})
    assert diag["accept_experiment"] is accepted
    spans = collector.spans()
    inside = [s for s in spans if s["trace_id"] == TRACE_ID]
    assert sorted(s["name"] for s in inside) == ["execute_tool search_kb", "invoke_agent kefu"] and len(spans) == 4
    for s in spans:
        want = ("12", KEY, "2.1") if accepted and s in inside else (None, None, None)
        assert tuple(s["attrs"].get(k) for k in (EXP, ITEM, EXEC)) == want


# ---------------------------------------------------------------------------
# WSGI middleware
# ---------------------------------------------------------------------------


def wsgi(app, environ):
    return genai.WSGIMiddleware(app)(environ, lambda *_a: None)


def in_trace(rec: Recorder, name: str) -> bool:
    return format(rec.get(name).context.trace_id, "032x") == TRACE_ID


def test_wsgi_continues_trace_and_baggage(on):
    seen = {}

    def app(environ, start_response):
        seen["tenant"] = baggage.get_baggage("tenant")
        on.span("handler")
        return [b"ok"]

    body = wsgi(app, {"HTTP_TRACEPARENT": TRACEPARENT, "HTTP_BAGGAGE": MARKS + ",tenant=a"})
    assert body == [b"ok"] and seen == {"tenant": "a"}  # A finished body is returned as it is.
    assert in_trace(on, "handler") and on.marks("handler") == ("12", KEY, "2.1")
    assert on.get("handler").parent.is_remote
    on.span("after")
    assert not in_trace(on, "after") and on.marks("after") == (None, None, None)


def test_wsgi_does_not_mark_with_the_switch_off(off):
    wsgi(lambda *_a: off.span("handler") or [], {"HTTP_TRACEPARENT": TRACEPARENT, "HTTP_BAGGAGE": MARKS})
    assert in_trace(off, "handler") and off.marks("handler") == (None, None, None)


def test_wsgi_streaming_body_runs_in_the_request_context(on):
    closed = []

    def app(environ, start_response):
        try:
            on.span("first")
            with genai.session(conversation_id="c-1"):  # Held open across a yield.
                yield b"1"
                on.span("second")
                yield b"2"
            on.span("third")
        finally:
            on.span("closing")
            closed.append(True)

    before = otel_context.get_current()
    body = wsgi(app, {"HTTP_TRACEPARENT": TRACEPARENT, "HTTP_BAGGAGE": MARKS})
    chunks = []
    for chunk in body:
        assert otel_context.get_current() == before  # Nothing leaks into the server between chunks.
        chunks.append(chunk)
    body.close()
    assert chunks == [b"1", b"2"] and closed == [True] and otel_context.get_current() == before
    for name in ("first", "second", "third", "closing"):
        assert in_trace(on, name) and on.marks(name) == ("12", KEY, "2.1")
    assert on.get("second").attributes["gen_ai.conversation.id"] == "c-1"
    assert "gen_ai.conversation.id" not in on.get("third").attributes


def test_wsgi_closes_an_abandoned_body_in_the_request_context(on):
    def app(environ, start_response):
        try:
            yield b"1"
            yield b"2"
        finally:
            on.span("closing")

    before = otel_context.get_current()
    body = wsgi(app, {"HTTP_TRACEPARENT": TRACEPARENT, "HTTP_BAGGAGE": MARKS})
    assert next(body) == b"1"
    body.close()
    assert in_trace(on, "closing") and otel_context.get_current() == before


def test_wsgi_leaves_other_requests_and_file_responses_alone():
    def stream(environ, start_response):
        yield b"1"

    assert type(wsgi(stream, {"HTTP_X_REQUEST_ID": "r-1"})).__name__ == "generator"

    class FileWrapper:
        def __iter__(self):
            return iter([b"file"])

    body = FileWrapper()
    environ = {"HTTP_TRACEPARENT": TRACEPARENT, "wsgi.file_wrapper": FileWrapper}
    assert wsgi(lambda *_a: body, environ) is body


def test_wsgi_detaches_after_an_exception(on):
    def app(environ, start_response):
        raise RuntimeError("boom")

    before = otel_context.get_current()
    with pytest.raises(RuntimeError, match="boom"):
        wsgi(app, {"HTTP_TRACEPARENT": TRACEPARENT})
    assert otel_context.get_current() == before


def test_an_active_server_span_stays_the_parent(on):
    def app(environ, start_response):
        on.span("handler")
        return []

    with on.tracer.start_as_current_span("server") as server:
        wsgi(app, {"HTTP_TRACEPARENT": TRACEPARENT, "HTTP_BAGGAGE": "tenant=a"})
    assert on.get("handler").parent.span_id == server.get_span_context().span_id


# ---------------------------------------------------------------------------
# ASGI middleware
# ---------------------------------------------------------------------------


@pytest.mark.parametrize("kind", ["http", "websocket"])
async def test_asgi_continues_trace_and_baggage(on, kind):
    sent = []

    async def app(scope, receive, send):
        on.span("handler")
        await send({"type": "first"})
        on.span("later")

    async def send(message):
        sent.append(message)

    # A repeated baggage header is one list.
    headers = [(b"traceparent", TRACEPARENT.encode()), (b"baggage", b"tenant=a"), (b"baggage", MARKS.encode())]
    before = otel_context.get_current()
    await genai.ASGIMiddleware(app)({"type": kind, "headers": headers}, None, send)
    assert sent == [{"type": "first"}] and otel_context.get_current() == before
    for name in ("handler", "later"):
        assert in_trace(on, name) and on.marks(name) == ("12", KEY, "2.1")


async def test_asgi_lifespan_and_other_requests_pass_through():
    seen = []

    async def app(scope, receive, send):
        seen.append(otel_context.get_current())

    before = otel_context.get_current()
    await genai.ASGIMiddleware(app)({"type": "lifespan"}, None, None)
    await genai.ASGIMiddleware(app)({"type": "http", "headers": [(b"x-request-id", b"r-1")]}, None, None)
    assert all(c is before for c in seen) and len(seen) == 2


async def test_asgi_with_starlette(on):
    """Added the usual way, with a streaming body and a synchronous endpoint in the thread pool."""
    pytest.importorskip("starlette")
    httpx = pytest.importorskip("httpx")
    from starlette.applications import Starlette
    from starlette.responses import PlainTextResponse, StreamingResponse
    from starlette.routing import Route

    def chat(request):
        on.span("sync")
        return PlainTextResponse("ok")

    async def stream(request):
        async def body():
            on.span("streaming")
            yield b"1"

        return StreamingResponse(body())

    app = Starlette(routes=[Route("/chat", chat), Route("/stream", stream)])
    app.add_middleware(genai.ASGIMiddleware)
    headers = {"traceparent": TRACEPARENT, "baggage": MARKS}
    async with httpx.AsyncClient(transport=httpx.ASGITransport(app=app), base_url="http://test") as client:
        assert (await client.get("/chat", headers=headers)).text == "ok"
        assert (await client.get("/stream", headers=headers)).text == "1"
    for name in ("sync", "streaming"):
        assert in_trace(on, name) and on.marks(name) == ("12", KEY, "2.1")


# ---------------------------------------------------------------------------
# experiment_mark()
# ---------------------------------------------------------------------------


@pytest.fixture
def fresh_warnings():
    _semantics._mark_warned.clear()
    yield
    _semantics._mark_warned.clear()


def test_experiment_mark(off):
    """Works with the switch off, keeps the session and the parent span around it, and nests."""
    with genai.session(conversation_id="c-1"), off.tracer.start_as_current_span("server") as server:
        with genai.experiment_mark(12, KEY, "1.1"):  # The platform returns the experiment ID as a number.
            off.span("marked")
            with genai.experiment_mark(experiment_id="12", item_key=KEY, exec="1.2"):
                off.span("nested")
        off.span("outside")
    assert off.marks("marked") == ("12", KEY, "1.1") and off.marks("nested") == ("12", KEY, "1.2")
    assert off.marks("outside") == off.marks("server") == (None, None, None)
    assert off.get("marked").parent.span_id == server.get_span_context().span_id
    assert off.get("marked").attributes["gen_ai.conversation.id"] == "c-1"


def test_experiment_mark_inside_the_runner_scope(off):
    with experiment_scope("12", KEY):
        off.span("runner")
        with genai.experiment_mark("13", "it_x", "1.1"):
            off.span("explicit")
        off.span("runner-again")
    assert off.marks("runner") == off.marks("runner-again") == ("12", KEY, None)
    assert off.marks("explicit") == ("13", "it_x", "1.1")


def test_experiment_mark_rejects_invalid_arguments(off, caplog, fresh_warnings):
    ran = []
    with caplog.at_level(logging.WARNING, logger="flashcat.genai"):
        for args in [("", KEY, "1.1"), (0, KEY, "1.1"), (True, KEY, "1.1"), ("exp-1", KEY, "1.1"), ("12\n", KEY, "1.1"), (None, KEY, "1.1"),
                     ("12", "", "1.1"), ("12", None, "1.1"), ("12", "a b", "1.1"),
                     ("12", KEY, ""), ("12", KEY, 1.1), ("12", KEY, "1"), ("12", KEY, "1.0"), ("12", KEY, None)]:
            with genai.experiment_mark(*args):
                off.span("invalid")
                ran.append(args)
        with genai.experiment_mark("12", KEY, "1.1"), genai.experiment_mark("12", KEY, "bad"):
            off.span("kept")  # Invalid arguments leave the marks around the call in place.
    assert len(ran) == 14
    for s in off.mem.get_finished_spans():
        assert s.name == "kept" or not {EXP, ITEM, EXEC} & set(s.attributes)
    assert off.marks("kept") == ("12", KEY, "1.1")
    assert [r.args[0] for r in caplog.records] == ["experiment_id", "item_key", "exec"]  # One warning per argument.
    with pytest.raises(KeyError), genai.experiment_mark("12", KEY, "bad"):
        raise KeyError("application errors pass through")
