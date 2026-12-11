"""Add a W3C traceparent header to model requests (contract §4.4).

While an instrumented model span is active (the current span is recording and its gen_ai.operation.name is chat,
text_completion, generate_content or embeddings), HTTP requests sent through httpx (sync and async), requests or
aiohttp carry that span's traceparent. A gateway that reports its own span can then join the caller's trace.
httpx2 (sync and async) is patched the same way as httpx: the OpenAI Python SDK 3.x sends its requests with it.

- Only the Trace Context propagator is used, never baggage, so nothing else travels to model providers.
- A request that already has a traceparent header is left unchanged.
- Hooks are registered with wrapt post-import hooks, so a client library that is not installed is never imported and
  one imported after init is still patched. Hook failures are recorded in diagnostics only.
"""

from __future__ import annotations

import importlib.util
import logging
import threading
from typing import Any, Callable

import wrapt
from opentelemetry import trace
from opentelemetry.trace.propagation.tracecontext import TraceContextTextMapPropagator

logger = logging.getLogger("flashcat.genai")

INFERENCE_OPS = frozenset(("chat", "text_completion", "generate_content", "embeddings"))
HEADER = "traceparent"
_PROPAGATOR = TraceContextTextMapPropagator()

_lock = threading.Lock()
_enabled = False
_registered: set[str] = set()
_diag: dict[str, Any] = {"enabled": False, "hooks": [], "pending": [], "failed": {}}
# Errors raised inside a hook while handling a request (the request is still sent, without the header).
_errors = {"count": 0, "last": None}


def _record_error(e: BaseException) -> None:
    with _lock:
        _errors["count"] += 1
        _errors["last"] = type(e).__name__
    logger.debug("flashcat-genai-otel: 添加 traceparent 失败", exc_info=True)


def _carrier() -> dict[str, str] | None:
    """Return the Trace Context headers of the current span if it is an active model span, else None."""
    span = trace.get_current_span()
    if not span.is_recording():
        return None
    attrs = getattr(span, "attributes", None)
    if not attrs or attrs.get("gen_ai.operation.name") not in INFERENCE_OPS:
        return None
    carrier: dict[str, str] = {}
    _PROPAGATOR.inject(carrier)
    return carrier if HEADER in carrier else None


def _has(headers: Any, name: str) -> bool:
    """Case-insensitive header lookup for dicts, case-insensitive mappings and lists of pairs."""
    if not headers:
        return False
    try:
        keys = headers.keys() if hasattr(headers, "keys") else (k for k, _ in headers)
        return any(str(k).lower() == name for k in keys)
    except Exception:  # noqa: BLE001  Unknown shape: report "present" so the request is left alone.
        return True


def _set_on(headers: Any) -> None:
    """Add the headers to a mutable, case-insensitive header object (httpx.Headers, requests' CaseInsensitiveDict)."""
    if headers is None or HEADER in headers:
        return
    carrier = _carrier()
    if not carrier:
        return
    for k, v in carrier.items():
        if k not in headers:
            headers[k] = v


def _send_wrapper(wrapped: Callable, instance: Any, args: tuple, kwargs: dict):
    """httpx/httpx2 Client.send and AsyncClient.send and requests.Session.send take the prepared request first."""
    if _enabled:
        try:
            if not getattr(instance, "_flashcat_no_traceparent", False):
                request = args[0] if args else kwargs.get("request")
                _set_on(getattr(request, "headers", None))
        except Exception as e:  # noqa: BLE001  SDK failures must leave application code unaffected.
            _record_error(e)
    return wrapped(*args, **kwargs)


def _aiohttp_wrapper(wrapped: Callable, instance: Any, args: tuple, kwargs: dict):
    """aiohttp.ClientSession._request(method, url, *, headers=None, ...). Called synchronously, so the caller's context applies."""
    if _enabled:
        try:
            headers = kwargs.get("headers")
            defaults = getattr(instance, "_default_headers", None)
            if not _has(headers, HEADER) and not _has(defaults, HEADER):
                carrier = _carrier()
                if carrier:
                    from multidict import CIMultiDict  # noqa: PLC0415  aiohttp's own dependency.

                    merged = CIMultiDict(headers or {})
                    for k, v in carrier.items():
                        if k not in merged and not _has(defaults, k):
                            merged[k] = v
                    kwargs["headers"] = merged
        except Exception as e:  # noqa: BLE001
            _record_error(e)
    return wrapped(*args, **kwargs)


# (module, attribute path, wrapper)
TARGETS: tuple[tuple[str, str, Callable], ...] = (
    ("httpx", "Client.send", _send_wrapper),
    ("httpx", "AsyncClient.send", _send_wrapper),
    ("httpx2", "Client.send", _send_wrapper),
    ("httpx2", "AsyncClient.send", _send_wrapper),
    ("requests", "Session.send", _send_wrapper),
    ("aiohttp", "ClientSession._request", _aiohttp_wrapper),
)


def _patch(module_name: str, module: Any) -> None:
    for name, attr, wrapper in TARGETS:
        if name != module_name:
            continue
        target = f"{name}.{attr}"
        try:
            wrapt.wrap_function_wrapper(module, attr, wrapper)
            with _lock:
                _diag["hooks"].append(target)
        except Exception as e:  # noqa: BLE001
            with _lock:
                _diag["failed"][target] = f"{type(e).__name__}: {e}"
            logger.debug("flashcat-genai-otel: 安装 traceparent 钩子 %s 失败", target, exc_info=True)
    with _lock:
        if module_name in _diag["pending"]:
            _diag["pending"].remove(module_name)


def install(enabled: bool) -> dict:
    """Register the hooks once per process. Later calls only change the switch. Returns a diagnostics snapshot."""
    global _enabled
    _enabled = bool(enabled)
    with _lock:
        _diag["enabled"] = _enabled
    if not _enabled:
        return snapshot()
    for module_name in dict.fromkeys(name for name, _, _ in TARGETS):
        with _lock:
            if module_name in _registered:
                continue
            _registered.add(module_name)
        try:
            present = importlib.util.find_spec(module_name) is not None
        except Exception:  # noqa: BLE001  ImportError, ValueError, or a broken import hook: treat as not installed.
            present = False
        if not present:
            continue
        with _lock:
            _diag["pending"].append(module_name)
        try:
            # Runs the hook immediately when the module is already imported, otherwise right after its import.
            wrapt.register_post_import_hook(lambda mod, n=module_name: _patch(n, mod), module_name)
        except Exception as e:  # noqa: BLE001
            with _lock:
                if module_name in _diag["pending"]:
                    _diag["pending"].remove(module_name)
                _diag["failed"][module_name] = f"{type(e).__name__}: {e}"
    return snapshot()


def snapshot() -> dict:
    """Copy for diagnostics: enabled, installed hooks, client libraries not imported yet, install failures and errors
    raised while handling requests (if any)."""
    with _lock:
        out = {"enabled": _diag["enabled"], "hooks": list(_diag["hooks"]), "pending": list(_diag["pending"])}
        if _diag["failed"]:
            out["failed"] = dict(_diag["failed"])
        if _errors["count"]:
            out["errors"] = {"count": _errors["count"], "last": _errors["last"]}
        return out
