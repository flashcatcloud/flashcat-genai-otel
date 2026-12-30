"""WSGI and ASGI middleware that continue the caller's trace context and baggage (contract §11.8).

For applications without an OpenTelemetry HTTP server instrumentation. The middleware reads the request headers with the
global propagator (Trace Context and Baggage unless OTEL_PROPAGATORS says otherwise), so spans of the request join the
caller's trace and see its baggage. It creates no span and writes no attributes: whether experiment marks in the baggage
are used is decided by FLASHCAT_ACCEPT_EXPERIMENT alone.

Requests without these headers pass through unchanged.
"""

from __future__ import annotations

import logging
from typing import Any, Awaitable, Callable, Iterable, Iterator

from opentelemetry import context as otel_context
from opentelemetry import propagate
from opentelemetry import trace as trace_api
from opentelemetry.context import Context
from opentelemetry.propagators.textmap import Getter

logger = logging.getLogger("flashcat.genai")


class _WSGIGetter(Getter):
    def get(self, carrier: dict, key: str) -> list[str] | None:
        value = carrier.get("HTTP_" + key.upper().replace("-", "_"))
        return [value] if isinstance(value, str) else None

    def keys(self, carrier: dict) -> list[str]:
        return [k[5:].lower().replace("_", "-") for k in carrier if isinstance(k, str) and k.startswith("HTTP_")]


class _ASGIGetter(Getter):
    def get(self, carrier: Iterable, key: str) -> list[str] | None:
        name = key.lower().encode("latin-1")
        values = [v.decode("latin-1") for k, v in carrier if k.lower() == name]
        # A repeated header equals one header joined with commas. The baggage propagator reads only the first list entry.
        return [",".join(values)] if values else None

    def keys(self, carrier: Iterable) -> list[str]:
        return [k.decode("latin-1").lower() for k, _ in carrier]


_WSGI_GETTER = _WSGIGetter()
_ASGI_GETTER = _ASGIGetter()


def _request_context(carrier: Any, getter: Getter) -> Context | None:
    """Return the current context extended with the request's trace context and baggage, or None when there is nothing to add."""
    try:
        current = otel_context.get_current()
        ctx = propagate.extract(carrier, context=current, getter=getter)
        if ctx is current:
            return None
        # An active span means something else already continued the trace, such as a server instrumentation. Keep it as the parent.
        span = trace_api.get_current_span(current)
        if span.get_span_context().is_valid:
            ctx = trace_api.set_span_in_context(span, ctx)
        return ctx
    except Exception:  # noqa: BLE001  SDK failures must leave application code unaffected.
        logger.debug("flashcat-genai-otel: 读取请求头里的追踪上下文失败", exc_info=True)
        return None


class _LazyResponse:
    """A WSGI response produced while the server iterates over it. Every step runs in the request's context.

    The context is attached per step, not until close(), so a response the server drops cannot leak it into the next
    request on the same thread. The context is saved between steps because the application may hold its own scope, such
    as session() or a span, open across a yield.
    """

    def __init__(self, response: Iterable[bytes], ctx: Context) -> None:
        self._response = response
        self._iterator: Iterator[bytes] | None = None
        self._ctx = ctx

    def _run(self, fn: Callable, *args: Any) -> Any:
        token = otel_context.attach(self._ctx)
        try:
            return fn(*args)
        finally:
            self._ctx = otel_context.get_current()
            otel_context.detach(token)

    def __iter__(self) -> "_LazyResponse":
        return self

    def __next__(self) -> bytes:
        if self._iterator is None:
            self._iterator = self._run(iter, self._response)
        return self._run(next, self._iterator)

    def close(self) -> None:
        close = getattr(self._response, "close", None)
        if close is not None:
            self._run(close)


class WSGIMiddleware:
    """Continue the caller's trace context and baggage in a WSGI application (contract §11.8).

        app.wsgi_app = genai.WSGIMiddleware(app.wsgi_app)     # Flask
        application = genai.WSGIMiddleware(get_wsgi_application())  # Django
    """

    def __init__(self, app: Callable) -> None:
        self.app = app

    def __call__(self, environ: dict, start_response: Callable) -> Iterable[bytes]:
        ctx = _request_context(environ, _WSGI_GETTER)
        if ctx is None:
            return self.app(environ, start_response)
        token = otel_context.attach(ctx)
        try:
            response = self.app(environ, start_response)
        finally:
            otel_context.detach(token)
        # No application code runs while these are sent. Servers also recognize them (Content-Length, sendfile), so do not wrap them.
        file_wrapper = environ.get("wsgi.file_wrapper")
        if isinstance(response, (list, tuple)) or (isinstance(file_wrapper, type) and isinstance(response, file_wrapper)):
            return response
        return _LazyResponse(response, ctx)


class ASGIMiddleware:
    """Continue the caller's trace context and baggage in an ASGI application, for HTTP and WebSocket (contract §11.8).

        app.add_middleware(genai.ASGIMiddleware)              # FastAPI, Starlette
        application = genai.ASGIMiddleware(get_asgi_application())  # Django
    """

    def __init__(self, app: Callable) -> None:
        self.app = app

    async def __call__(self, scope: dict, receive: Callable[[], Awaitable], send: Callable[[Any], Awaitable]) -> None:
        ctx = _request_context(scope.get("headers") or (), _ASGI_GETTER) if scope.get("type") in ("http", "websocket") else None
        if ctx is None:
            await self.app(scope, receive, send)
            return
        token = otel_context.attach(ctx)
        try:
            await self.app(scope, receive, send)
        finally:
            otel_context.detach(token)
