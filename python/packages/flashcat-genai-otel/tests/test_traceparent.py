"""traceparent on model requests (contract §4.4)."""

from __future__ import annotations

import importlib.util
import json
import threading
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer

import pytest

ENV = {"FLASHCAT_API_KEY": "k:s"}
CHAT = {
    "id": "chatcmpl-tp", "object": "chat.completion", "created": 1761620000, "model": "gpt-4o",
    "choices": [{"index": 0, "finish_reason": "stop", "message": {"role": "assistant", "content": "ok"}}],
    "usage": {"prompt_tokens": 10, "completion_tokens": 2, "total_tokens": 12},
}


class HeaderServer:
    """A fake model service that answers every request with a chat completion and keeps each request's headers."""

    def __init__(self) -> None:
        self.requests: list[dict] = []
        self.lock = threading.Lock()
        server = self

        class H(BaseHTTPRequestHandler):
            def log_message(self, *a):
                pass

            def _answer(self):
                n = int(self.headers.get("Content-Length", 0) or 0)
                if n:
                    self.rfile.read(n)
                with server.lock:
                    server.requests.append({"path": self.path, "headers": {k.lower(): v for k, v in self.headers.items()}})
                b = json.dumps(CHAT).encode()
                self.send_response(200)
                self.send_header("Content-Type", "application/json")
                self.send_header("Content-Length", str(len(b)))
                self.end_headers()
                self.wfile.write(b)

            do_POST = _answer
            do_GET = _answer

        self.srv = ThreadingHTTPServer(("127.0.0.1", 0), H)
        self.srv.daemon_threads = True
        threading.Thread(target=self.srv.serve_forever, daemon=True).start()
        self.url = f"http://127.0.0.1:{self.srv.server_address[1]}"

    def by_path(self, path: str) -> list[dict]:
        return [r["headers"] for r in self.requests if r["path"].startswith(path)]


@pytest.fixture
def model_server():
    s = HeaderServer()
    yield s
    s.srv.shutdown()


def env(collector, **extra) -> dict:
    return {**ENV, "FLASHCAT_ENDPOINT": collector.url + "/v1/traces", **extra}


def parse(tp: str) -> tuple[str, str]:
    version, trace_id, span_id, flags = tp.split("-")
    assert version == "00" and int(flags, 16) & 1  # sampled (the SDK may also set the random trace ID flag)
    return trace_id, span_id


OPENAI_APP = """
import asyncio, json, httpx, openai
from flashcat import genai
genai.init(service_name="svc", metrics=False INIT_ARGS)
URL = SERVER
client = openai.OpenAI(base_url=URL + "/openai/v1", api_key="sk-test", max_retries=0)
aclient = openai.AsyncOpenAI(base_url=URL + "/async/v1", api_key="sk-test", max_retries=0)
pinned = openai.OpenAI(base_url=URL + "/pinned/v1", api_key="sk-test", max_retries=0,
                       default_headers={"traceparent": "00-0123456789abcdef0123456789abcdef-0123456789abcdef-01"})

@genai.agent("agent")
def agent():
    httpx.get(URL + "/plain-in-agent")  # not a model request
    client.chat.completions.create(model="gpt-4o", messages=[{"role": "user", "content": "hi"}])
    asyncio.run(aclient.chat.completions.create(model="gpt-4o", messages=[{"role": "user", "content": "hi"}]))
    pinned.chat.completions.create(model="gpt-4o", messages=[{"role": "user", "content": "hi"}])

with genai.session(conversation_id="c-1", user_id="u-1", propagate=True):  # puts baggage in the context
    agent()
httpx.get(URL + "/plain-outside")
genai.flush()
print("RESULT:" + json.dumps(genai.diagnostics()["propagate_traceparent"]))
"""


def _openai_app(server, init_args=""):
    return OPENAI_APP.replace("SERVER", repr(server.url)).replace(" INIT_ARGS", init_args)


def test_openai_chat_request_carries_traceparent(collector, model_server, run_script):
    diag = run_script(_openai_app(model_server), env(collector))
    assert diag["enabled"] is True
    assert {"httpx.Client.send", "httpx.AsyncClient.send", "httpx2.Client.send", "httpx2.AsyncClient.send",
            "requests.Session.send"} <= set(diag["hooks"])
    chats = [s for s in collector.spans() if s["attrs"].get("gen_ai.operation.name") == "chat"]
    assert len(chats) == 3
    by_id = {s["span_id"]: s for s in chats}

    for path in ("/openai/", "/async/"):
        (h,) = model_server.by_path(path)
        trace_id, span_id = parse(h["traceparent"])
        assert span_id in by_id, "the traceparent's span ID is the instrumented chat span"
        assert by_id[span_id]["trace_id"] == trace_id
        assert "baggage" not in h
    (pinned,) = model_server.by_path("/pinned/")
    assert pinned["traceparent"] == "00-0123456789abcdef0123456789abcdef-0123456789abcdef-01"
    assert "baggage" not in pinned
    for path in ("/plain-in-agent", "/plain-outside"):
        (h,) = model_server.by_path(path)
        assert "traceparent" not in h and "baggage" not in h
    # The SDK's own export requests never carry it.
    assert not any("traceparent" in {k.lower() for k in r["headers"]} for r in collector.requests)


@pytest.mark.parametrize("how", ["env", "arg"])
def test_switch_off(collector, model_server, run_script, how):
    if how == "env":
        diag = run_script(_openai_app(model_server), env(collector, FLASHCAT_PROPAGATE_TRACEPARENT="false"))
    else:
        diag = run_script(_openai_app(model_server, ", propagate_traceparent=False"), env(collector))
    assert diag == {"enabled": False, "hooks": [], "pending": []}
    for path in ("/openai/", "/async/", "/plain-in-agent", "/plain-outside"):
        for h in model_server.by_path(path):
            assert "traceparent" not in h and "baggage" not in h


def test_requests_and_httpx_inside_manual_llm_and_embedding(collector, model_server, run_script):
    run_script(
        """
        import asyncio, json, httpx, requests
        from flashcat import genai
        genai.init(service_name="svc", metrics=False)
        URL = SERVER

        async def async_httpx():
            async with httpx.AsyncClient() as c:
                await c.post(URL + "/llm-httpx-async", json={})

        @genai.llm("gateway-model")
        def ask():
            requests.post(URL + "/llm", json={})
            httpx.post(URL + "/llm-httpx", json={})
            asyncio.run(async_httpx())
            requests.post(URL + "/llm-pinned", json={}, headers={"Traceparent": "00-11111111111111111111111111111111-2222222222222222-01"})

        @genai.embedding("embed-model")
        def embed():
            requests.post(URL + "/embed", json={})

        @genai.tool("t")
        def t():
            requests.post(URL + "/tool", json={})

        ask(); embed(); t()
        genai.flush()
        """.replace("SERVER", repr(model_server.url)),
        env(collector),
    )
    spans = {s["name"]: s for s in collector.spans()}
    (h,) = model_server.by_path("/llm-pinned")
    assert h["traceparent"] == "00-11111111111111111111111111111111-2222222222222222-01"
    for path, name in (("/llm", "chat gateway-model"), ("/llm-httpx", "chat gateway-model"),
                       ("/llm-httpx-async", "chat gateway-model"), ("/embed", "embeddings embed-model")):
        (h,) = [r["headers"] for r in model_server.requests if r["path"] == path]
        trace_id, span_id = parse(h["traceparent"])
        assert (trace_id, span_id) == (spans[name]["trace_id"], spans[name]["span_id"])
    (h,) = model_server.by_path("/tool")
    assert "traceparent" not in h


@pytest.mark.skipif(importlib.util.find_spec("aiohttp") is None, reason="aiohttp is not installed")
def test_aiohttp_inside_model_span(collector, model_server, run_script):
    diag = run_script(
        """
        import asyncio, json
        from flashcat import genai
        d0 = genai.init(service_name="svc", metrics=False)["propagate_traceparent"]
        import aiohttp
        URL = SERVER

        @genai.llm("m")
        async def ask():
            async with aiohttp.ClientSession() as s:
                async with s.post(URL + "/plain", json={}) as r:
                    await r.read()
                async with s.post(URL + "/tuples", json={}, headers=[("X-Extra", "1")]) as r:
                    await r.read()
                async with s.post(URL + "/given", json={}, headers={"TRACEPARENT": "00-33333333333333333333333333333333-4444444444444444-01"}) as r:
                    await r.read()
            async with aiohttp.ClientSession(headers={"traceparent": "00-55555555555555555555555555555555-6666666666666666-01"}) as s:
                async with s.post(URL + "/session-default", json={}) as r:
                    await r.read()

        async def outside():
            async with aiohttp.ClientSession() as s:
                async with s.get(URL + "/outside") as r:
                    await r.read()

        asyncio.run(ask())
        asyncio.run(outside())
        genai.flush()
        print("RESULT:" + json.dumps({"at_init": d0, "later": genai.diagnostics()["propagate_traceparent"]}))
        """.replace("SERVER", repr(model_server.url)),
        env(collector),
    )
    assert "aiohttp" in diag["at_init"]["pending"]
    assert "aiohttp.ClientSession._request" in diag["later"]["hooks"] and "aiohttp" not in diag["later"]["pending"]
    (chat,) = [s for s in collector.spans() if s["name"] == "chat m"]
    for path in ("/plain", "/tuples"):
        (h,) = model_server.by_path(path)
        assert parse(h["traceparent"]) == (chat["trace_id"], chat["span_id"]) and "baggage" not in h
    assert model_server.by_path("/tuples")[0]["x-extra"] == "1"
    assert model_server.by_path("/given")[0]["traceparent"] == "00-33333333333333333333333333333333-4444444444444444-01"
    assert model_server.by_path("/session-default")[0]["traceparent"] == "00-55555555555555555555555555555555-6666666666666666-01"
    assert "traceparent" not in model_server.by_path("/outside")[0]


def test_missing_client_libraries(collector, run_script):
    diag = run_script(
        """
        import json, sys
        for name in ("httpx", "httpx2", "aiohttp"):
            sys.modules[name] = None  # importing them now fails, as if they were not installed
        from flashcat import genai
        d = genai.init(service_name="svc", metrics=False)
        @genai.llm("m")
        def ask():
            return "ok"
        ask()
        genai.flush()
        print("RESULT:" + json.dumps(d["propagate_traceparent"]))
        """,
        env(collector),
    )
    assert diag == {"enabled": True, "hooks": ["requests.Session.send"], "pending": []}
    assert len(collector.spans()) == 1


def test_text_completion_and_generate_content_spans(collector, model_server, run_script):
    run_script(
        """
        import requests, httpx
        from opentelemetry import trace
        from flashcat import genai
        genai.init(service_name="svc", metrics=False)
        URL = SERVER
        tracer = trace.get_tracer("custom-instrumentation")
        for op in ("text_completion", "generate_content"):
            with tracer.start_as_current_span(f"{op} m", attributes={"gen_ai.operation.name": op}):
                requests.post(URL + "/" + op + "/requests", json={})
                httpx.post(URL + "/" + op + "/httpx", json={})
        genai.flush()
        """.replace("SERVER", repr(model_server.url)),
        env(collector),
    )
    spans = {s["name"]: s for s in collector.spans()}
    for op in ("text_completion", "generate_content"):
        span = spans[f"{op} m"]
        for client in ("requests", "httpx"):
            (h,) = model_server.by_path(f"/{op}/{client}")
            assert parse(h["traceparent"]) == (span["trace_id"], span["span_id"]), (op, client)


def test_ended_model_span_still_current_gets_no_traceparent(collector, model_server, run_script):
    run_script(
        """
        import requests, httpx
        from opentelemetry import trace
        from flashcat import genai
        genai.init(service_name="svc", metrics=False)
        URL = SERVER
        with trace.get_tracer("x").start_as_current_span("chat m", attributes={"gen_ai.operation.name": "chat"}) as span:
            requests.post(URL + "/live", json={})
            span.end()  # ended, but still the current span until the block exits
            requests.post(URL + "/ended-requests", json={})
            httpx.post(URL + "/ended-httpx", json={})
        genai.flush()
        """.replace("SERVER", repr(model_server.url)),
        env(collector),
    )
    assert "traceparent" in model_server.by_path("/live")[0]
    for path in ("/ended-requests", "/ended-httpx"):
        (h,) = model_server.by_path(path)
        assert "traceparent" not in h, path


def test_sdk_export_inside_model_span_carries_no_traceparent(collector, run_script):
    # BatchSpanProcessor.force_flush exports in the calling thread, so here the SDK's own export request is sent while the
    # model span is the current span.
    run_script(
        """
        from opentelemetry import trace
        from flashcat import genai
        genai.init(service_name="svc", metrics=False)

        @genai.llm("m")
        def ask():
            with trace.get_tracer("x").start_as_current_span("work"):
                pass
            trace.get_tracer_provider().force_flush()

        ask()
        genai.flush()
        """,
        env(collector),
    )
    exports = [r for r in collector.requests if r["path"] == "/v1/traces"]
    assert len(exports) >= 2  # one from force_flush inside the model span, one for the model span itself
    assert {s["name"] for s in collector.spans()} == {"work", "chat m"}
    for r in exports:
        assert "traceparent" not in {k.lower() for k in r["headers"]}


def test_hook_errors_are_counted(collector, model_server, run_script):
    diag = run_script(
        """
        import json, requests
        from flashcat import genai
        from flashcat.genai import _propagation
        genai.init(service_name="svc", metrics=False)
        URL = SERVER

        def broken(carrier, context=None, setter=None):
            raise RuntimeError("propagator failed")

        _propagation._PROPAGATOR.inject = broken

        @genai.llm("m")
        def ask():
            return requests.post(URL + "/llm", json={}).status_code

        status = ask()
        genai.flush()
        print("RESULT:" + json.dumps({"status": status, "diag": genai.diagnostics()["propagate_traceparent"]}))
        """.replace("SERVER", repr(model_server.url)),
        env(collector),
    )
    assert diag["status"] == 200  # the request is still sent
    assert "traceparent" not in model_server.by_path("/llm")[0]
    assert diag["diag"]["errors"] == {"count": 1, "last": "RuntimeError"}


@pytest.mark.skipif(importlib.util.find_spec("aiohttp") is None, reason="aiohttp is not installed")
def test_aiohttp_hook_errors_are_counted(collector, model_server, run_script):
    out = run_script(
        """
        import asyncio, json
        from flashcat import genai
        from flashcat.genai import _propagation
        genai.init(service_name="svc", metrics=False)
        import aiohttp
        URL = SERVER

        def broken(carrier, context=None, setter=None):
            raise RuntimeError("propagator failed")

        _propagation._PROPAGATOR.inject = broken

        @genai.llm("m")
        async def ask():
            async with aiohttp.ClientSession() as s:
                async with s.post(URL + "/aiohttp", json={}) as r:
                    await r.read()
                    return r.status

        status = asyncio.run(ask())
        genai.flush()
        print("RESULT:" + json.dumps({"status": status, "diag": genai.diagnostics()["propagate_traceparent"]}))
        """.replace("SERVER", repr(model_server.url)),
        env(collector),
    )
    assert out["status"] == 200
    assert "aiohttp.ClientSession._request" in out["diag"]["hooks"]
    assert "traceparent" not in model_server.by_path("/aiohttp")[0]
    assert out["diag"]["errors"] == {"count": 1, "last": "RuntimeError"}
