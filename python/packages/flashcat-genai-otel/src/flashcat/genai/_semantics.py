"""Semantic API (contract §4).

The decorators rely on util-genai's invoke_local_agent, tool, workflow,
inference, embedding, and retrieval helpers to start spans, suppress nested
spans of the same kind, set semantic convention attributes, and propagate session IDs.
"""

from __future__ import annotations

import contextlib
import dataclasses
import functools
import inspect
import json
import logging
import math
import os
import threading
from typing import Any, Callable, Iterator, Mapping, TypeVar

from opentelemetry import baggage, trace as trace_api
from opentelemetry import context as otel_context
from opentelemetry.util.genai.handler import TelemetryHandler
from opentelemetry.util.genai.utils import gen_ai_json_dumps
from opentelemetry.util.genai.types import (
    FunctionToolDefinition,
    GenericToolDefinition,
    InputMessage,
    OutputMessage,
    TextPart,
)

from ._processors import (
    CONV_KEY,
    EXEC_KEY,
    EXPERIMENT_KEY,
    ITEM_KEY,
    TAGS_KEY,
    TRUNCATED_ATTR,
    USER_KEY,
    valid_exec,
    valid_experiment_id,
    valid_item_key,
)

logger = logging.getLogger("flashcat.genai")
F = TypeVar("F", bound=Callable[..., Any])

SCOPE = "flashcat.genai"
_MAX_SERIALIZED = 32 * 1024  # Serialization limit for arguments and return values.
_TRUNCATED = "…[truncated]"
# Written only when serialization truncates the input or output: its length before truncation, in code points (contract §4).
INPUT_CHARS_ATTR = "flashcat.content.input_chars"
OUTPUT_CHARS_ATTR = "flashcat.content.output_chars"
# Request parameters util-genai has fields for. annotate(request=...) writes any other name as gen_ai.request.<name>.
_REQUEST_FIELDS = ("temperature", "top_p", "top_k", "max_tokens", "stop_sequences", "seed", "frequency_penalty", "presence_penalty")
# Limits for annotate(request=...): extra gen_ai.request.* keys per span (the span keeps 128 attributes by default, so
# unbounded keys would push out gen_ai.operation.name and the like), items per list, and the int64 range of OTLP.
MAX_REQUEST_KEYS = 32
_MAX_REQUEST_LIST = 64
_INT64 = (-(2**63), 2**63 - 1)
_CODE_KINDS = ("agent", "tool", "workflow")

# Track the innermost span created by the semantic API for annotate. Upstream instrumentation spans are excluded.
_FRAME_KEY = otel_context.create_key("flashcat-genai-otel-semantic-frame")
_UNSET: Any = object()

_handler: TelemetryHandler | None = None
# Code location switch: None until init configures it. Without init it is read once from FLASHCAT_CODE_LOCATION, so the
# environment variable also works when the semantic API is used before init or without it.
_code_location: bool | None = None
# Working directory recorded at init (paths under it are written relative to it). Before init the current directory is
# used; None means init could not read it, and absolute paths are written.
_ROOT_UNSET: Any = object()
_code_root: Any = _ROOT_UNSET

# What annotate dropped, for diagnostics: calls whose tool definitions could not be serialized, and request entries
# ignored for their type, range or the key limit.
_dropped_lock = threading.Lock()
_dropped = {"tool_definitions": 0, "request": 0}


def _count_dropped(key: str, n: int = 1) -> None:
    with _dropped_lock:
        _dropped[key] += n


def dropped_snapshot() -> dict:
    with _dropped_lock:
        return dict(_dropped)


def set_handler(h: TelemetryHandler | None) -> None:
    global _handler
    _handler = h


def configure_code_location(enabled: bool, root: str | None) -> None:
    global _code_location, _code_root
    _code_location, _code_root = bool(enabled), root


def code_location_enabled() -> bool:
    global _code_location
    if _code_location is None:
        try:
            from ._config import _env, _truthy, env_switch  # noqa: PLC0415

            # Same rule as init: FLASHCAT_DISABLED / OTEL_SDK_DISABLED turn code location off as well.
            disabled = _truthy(_env("FLASHCAT_DISABLED")) or _truthy(_env("OTEL_SDK_DISABLED"))
            _code_location = not disabled and env_switch("FLASHCAT_CODE_LOCATION", True)
        except Exception:  # noqa: BLE001
            _code_location = True
    return _code_location


def handler() -> TelemetryHandler:
    """Create the handler lazily from the global provider so it can be used before init."""
    global _handler
    if _handler is None:
        _handler = TelemetryHandler(instrumentation_scope_name=SCOPE)
    return _handler


def _serialize_ex(value: Any) -> tuple[str, int | None]:
    """Serialize up to the length limit and return (text, length before truncation or None if not truncated).

    Use repr for unknown objects to avoid traversing __dict__. Lengths are code points (len of the str).
    """
    try:
        s = value if isinstance(value, str) else json.dumps(value, ensure_ascii=False, default=repr)
    except Exception:  # noqa: BLE001
        s = repr(value)
    if len(s) > _MAX_SERIALIZED:
        return s[:_MAX_SERIALIZED] + _TRUNCATED, len(s)
    return s, None


def _serialize(value: Any) -> str:
    return _serialize_ex(value)[0]


def _messages(value: Any, role: str, cls: type, structured: bool) -> tuple[list, int | None]:
    """In structured mode (used by annotate), turn each {role, content} item into a message. Otherwise serialize the whole value as one text message.

    Also return the content length before truncation when any content was truncated: the sum over all messages, with
    untruncated contents counted as they are.
    """
    if structured and isinstance(value, (list, tuple)) and value and all(
            isinstance(m, Mapping) and "role" in m for m in value):
        out, total, truncated = [], 0, False
        for m in value:
            c = m.get("content")
            text, orig = (c, None) if isinstance(c, str) else _serialize_ex(c)
            total += len(text) if orig is None else orig
            truncated = truncated or orig is not None
            out.append(cls(role=str(m["role"]), parts=[TextPart(content=text)]))
        return out, (total if truncated else None)
    text, orig = _serialize_ex(value)
    return [cls(role=role, parts=[TextPart(content=text)])], orig


def _documents(value: Any) -> list[dict]:
    """Build the retrieval documents array (contract §4).

    Keep dictionaries as-is and wrap other values in {"content": …}. If the array exceeds the limit, drop items from the end and append a truncation marker.
    """
    items = list(value) if isinstance(value, (list, tuple)) else [value]
    docs = [dict(d) if isinstance(d, Mapping) else {"content": _serialize(d)} for d in items]

    def size(ds: list) -> int:
        try:
            return len(json.dumps(ds, ensure_ascii=False, default=repr))
        except Exception:  # noqa: BLE001
            return 0

    if size(docs) > _MAX_SERIALIZED:
        while docs and size(docs) > _MAX_SERIALIZED:
            docs.pop()
        docs.append({"content": _TRUNCATED})
    return docs


def _count(v: Any) -> int | None:
    return v if isinstance(v, int) and not isinstance(v, bool) and v >= 0 else None


def _call_args(fn: Callable, args: tuple, kwargs: dict) -> dict:
    try:
        bound = inspect.signature(fn).bind_partial(*args, **kwargs)
        out = dict(bound.arguments)
        out.pop("self", None)
        out.pop("cls", None)
        return out
    except Exception:  # noqa: BLE001
        return {"args": list(args), "kwargs": kwargs}


def _current_conversation() -> str | None:
    v = otel_context.get_value(CONV_KEY)
    return str(v) if v else None


# ---- Map arguments and return values to each invocation type ----


class _Frame:
    """Track an active semantic span so its arguments and return value cannot overwrite input or output set by annotate at span end.

    in_chars and out_chars hold the length before truncation of the input and output currently written, or None.
    """

    __slots__ = ("inv", "kind", "output_set", "in_chars", "out_chars")

    def __init__(self, inv, kind: str) -> None:
        self.inv, self.kind = inv, kind
        self.output_set = False
        self.in_chars: int | None = None
        self.out_chars: int | None = None


def _truncation_attributes(frame: _Frame) -> None:
    """Keep the truncation attributes in step with the content written last.

    They go into invocation.attributes, which util-genai writes on the span at the end, so a later annotate that replaces a
    truncated value with a short one also removes them. This does not depend on the Flashcat export pipeline (scenario C).
    """
    attrs = frame.inv.attributes
    for key, n in ((INPUT_CHARS_ATTR, frame.in_chars), (OUTPUT_CHARS_ATTR, frame.out_chars)):
        if n is None:
            attrs.pop(key, None)
        else:
            attrs[key] = n
    if frame.in_chars is not None or frame.out_chars is not None:
        attrs[TRUNCATED_ATTR] = True
    else:
        attrs.pop(TRUNCATED_ATTR, None)


def _write_input(frame: _Frame, value: Any, structured: bool) -> None:
    inv, kind = frame.inv, frame.kind
    if kind == "embedding":
        return
    if kind == "tool":
        inv.arguments, orig = _serialize_ex(value)
    elif kind == "retrieval":
        inv.query_text, orig = _serialize_ex(value)
    else:
        inv.input_messages, orig = _messages(value, "user", InputMessage, structured)
    frame.in_chars = orig
    _truncation_attributes(frame)


def _write_output(frame: _Frame, value: Any, structured: bool) -> None:
    inv, kind = frame.inv, frame.kind
    if kind == "embedding":
        return
    if kind == "retrieval":
        inv.documents = _documents(value)  # Drops whole documents to fit; not a string truncation.
        return
    if kind == "tool":
        inv.tool_result, orig = _serialize_ex(value)
    else:
        inv.output_messages, orig = _messages(value, "assistant", OutputMessage, structured)
    frame.out_chars = orig
    _truncation_attributes(frame)


def _code_location_of(fn: Callable) -> dict | None:
    """Compute the code location once, when the function is decorated. Fields that cannot be determined are left out."""
    try:
        target = inspect.unwrap(fn)
    except Exception:  # noqa: BLE001
        target = fn
    out: dict = {}
    mod, qual = getattr(target, "__module__", None), getattr(target, "__qualname__", None)
    if isinstance(mod, str) and mod and isinstance(qual, str) and qual:
        out["function"] = f"{mod}.{qual}"
    code = getattr(target, "__code__", None)
    line = getattr(code, "co_firstlineno", None)
    if isinstance(line, int) and not isinstance(line, bool) and line > 0:
        out["line"] = line
    try:
        path = inspect.getsourcefile(target)
    except Exception:  # noqa: BLE001
        path = None
    if not path:
        path = getattr(code, "co_filename", None)
    if isinstance(path, str) and path and not path.startswith("<"):  # "<stdin>", "<string>": no file
        out["file"] = os.path.abspath(path)
    return out or None


def _display_path(path: str, root: str) -> str:
    """Path relative to root when the file is under it, otherwise the absolute path."""
    try:
        real, base = os.path.realpath(path), os.path.realpath(root)
        if os.path.commonpath([real, base]) == base:
            return os.path.relpath(real, base)
    except (ValueError, OSError):
        pass
    return path


def _current_root() -> str | None:
    if _code_root is not _ROOT_UNSET:
        root = _code_root
    else:
        try:
            root = os.getcwd()
        except OSError:  # The working directory was removed.
            return None
    # A filesystem root as working directory (systemd services, containers without WORKDIR) would make every path
    # "relative" to it; write absolute paths instead.
    if root and os.path.dirname(os.path.abspath(root)) == os.path.abspath(root):
        return None
    return root


def _code_attributes(loc: dict, cache: dict) -> dict:
    root = _current_root()
    if "attrs" not in cache or cache["root"] != root:
        attrs = {}
        if "function" in loc:
            attrs["code.function.name"] = loc["function"]
        if "file" in loc:
            attrs["code.file.path"] = _display_path(loc["file"], root) if root else loc["file"]
        if "line" in loc:
            attrs["code.line.number"] = loc["line"]
        cache["root"], cache["attrs"] = root, attrs
    return cache["attrs"]


def _tool_definitions(tools: Any) -> list:
    """Convert tool definitions to util-genai types, the same structure the OpenAI instrumentation writes.

    Accepts OpenAI-style {"type": "function", "function": {name, description, parameters}}, a flat {name, description,
    parameters | input_schema}, {name, type} for non-function tools, and util-genai ToolDefinition objects.
    """
    items = [tools] if isinstance(tools, Mapping) else list(tools) if isinstance(tools, (list, tuple)) else []
    out: list = []
    for t in items:
        if isinstance(t, (FunctionToolDefinition, GenericToolDefinition)):
            out.append(t)
            continue
        if not isinstance(t, Mapping):
            continue
        ttype = t.get("type")
        fn = t.get("function")
        if isinstance(fn, Mapping) and ttype in (None, "function"):
            out.append(FunctionToolDefinition(name=str(fn.get("name") or ""), description=fn.get("description"),
                                              parameters=fn.get("parameters")))
        elif isinstance(t.get("name"), str) and ttype in (None, "function"):
            params = t.get("parameters") if "parameters" in t else t.get("input_schema")
            out.append(FunctionToolDefinition(name=t["name"], description=t.get("description"), parameters=params))
        elif isinstance(t.get("name"), str) and isinstance(ttype, str):
            out.append(GenericToolDefinition(name=t["name"], type=ttype))
    return out


def _serializable_tools(defs: list) -> bool:
    """Check that util-genai can write the definitions. It serializes them together with usage, messages and request
    parameters at the end of the span, so one unserializable value (a Pydantic class, a set) would lose all of them."""
    try:
        gen_ai_json_dumps([dataclasses.asdict(d) for d in defs])
        return True
    except Exception:  # noqa: BLE001
        return False


def _request_value(v: Any) -> Any:
    """Numbers (finite, int64), strings, booleans and lists of at most 64 strings are kept. Anything else returns _UNSET."""
    if isinstance(v, (bool, str)):
        return v
    if isinstance(v, int):
        return v if _INT64[0] <= v <= _INT64[1] else _UNSET
    if isinstance(v, float):
        return v if math.isfinite(v) else _UNSET
    if isinstance(v, (list, tuple)) and len(v) <= _MAX_REQUEST_LIST and all(isinstance(x, str) for x in v):
        return list(v)
    return _UNSET


def _apply_request(inv, request: Mapping[str, Any]) -> None:
    dropped = 0
    for name, raw in request.items():
        if not isinstance(name, str) or not name or name == "model":  # The model comes from @genai.llm(model).
            continue
        v = _request_value(raw)
        if v is _UNSET:
            dropped += 1
            continue
        if name == "stop_sequences":
            v = [v] if isinstance(v, str) else v
            if isinstance(v, list):
                inv.stop_sequences = v
            else:
                dropped += 1
        elif name in _REQUEST_FIELDS:
            if isinstance(v, (int, float)) and not isinstance(v, bool):
                setattr(inv, name, v)
            else:
                dropped += 1
        else:
            key = f"gen_ai.request.{name}"
            if key not in inv.attributes and sum(1 for k in inv.attributes if k.startswith("gen_ai.request.")) >= MAX_REQUEST_KEYS:
                dropped += 1
                continue
            inv.attributes[key] = v
    if dropped:
        _count_dropped("request", dropped)


class _Kind:
    def __init__(self, kind: str, name: str, description: str | None = None, provider: str | None = None) -> None:
        self.kind, self.name, self.description, self.provider = kind, name, description, provider

    def start(self):
        h = handler()
        conv = _current_conversation()
        if self.kind == "llm":
            # The provider is optional. util-genai sets gen_ai.provider.name only when it has a value.
            return h.inference(self.provider, request_model=self.name, conversation_id=conv)  # type: ignore[arg-type]
        if self.kind == "embedding":
            return h.embedding(self.provider, request_model=self.name)  # type: ignore[arg-type]
        if self.kind == "retrieval":
            return h.retrieval(data_source_id=self.name)
        if self.kind == "agent":
            inv = h.invoke_local_agent(agent_name=self.name, conversation_id=conv)
            if self.description and hasattr(inv, "agent_description"):
                try:
                    inv.agent_description = self.description
                except Exception:  # noqa: BLE001
                    pass
            return inv
        if self.kind == "tool":
            inv = h.tool(self.name)
            if self.description:
                try:
                    inv.tool_description = self.description
                except Exception:  # noqa: BLE001
                    pass
            return inv
        return h.workflow(self.name, conversation_id=conv)

    def set_input(self, frame: _Frame, fn, args, kwargs) -> None:
        if not frame.inv.should_capture_content:
            return
        _write_input(frame, _call_args(fn, args, kwargs), structured=False)

    def set_output(self, frame: _Frame, result) -> None:
        if not frame.inv.should_capture_content:
            return
        _write_output(frame, result, structured=False)


def _decorate(kind: _Kind) -> Callable[[F], F]:
    """Wrap synchronous functions, coroutines, generators, and async generators.

    Reraise application exceptions unchanged and call the original function directly on SDK failure.
    A blanket exception-swallowing decorator would hide application errors (see OpenLLMetry #4589).
    """

    def deco(fn: F) -> F:
        loc = None
        if kind.kind in _CODE_KINDS:
            try:
                loc = _code_location_of(fn)
            except Exception:  # noqa: BLE001
                loc = None
        code_cache: dict = {}

        def begin(args, kwargs):
            try:
                inv = kind.start()
            except Exception:  # noqa: BLE001
                logger.debug("flashcat-genai-otel: 创建 invocation 失败", exc_info=True)
                return None
            if loc is not None and code_location_enabled():
                try:
                    # Directly on the span: util-genai writes invocation attributes only when the span ends.
                    inv.span.set_attributes(_code_attributes(loc, code_cache))
                except Exception:  # noqa: BLE001
                    pass
            frame = _Frame(inv, kind.kind)
            token = None
            try:
                token = otel_context.attach(otel_context.set_value(_FRAME_KEY, frame))
            except Exception:  # noqa: BLE001
                pass
            try:
                kind.set_input(frame, fn, args, kwargs)
            except Exception:  # noqa: BLE001
                pass
            return frame, token

        def finish(st, result=None, exc: BaseException | None = None) -> None:
            if st is None:
                return
            frame, token = st
            # Detach our context before the invocation detaches its own, in last-in, first-out order.
            if token is not None:
                try:
                    otel_context.detach(token)
                except Exception:  # noqa: BLE001
                    pass
            inv = frame.inv
            try:
                if exc is not None:
                    # A suppressed invocation (nested llm) shares the outer span; the outer one records the exception.
                    if getattr(inv, "_start_span", True):
                        try:
                            inv.span.record_exception(exc)
                        except Exception:  # noqa: BLE001
                            pass
                    inv.fail(exc)
                else:
                    if not frame.output_set:
                        kind.set_output(frame, result)
                    inv.stop()
            except Exception:  # noqa: BLE001
                logger.debug("flashcat-genai-otel: 结束 invocation 失败", exc_info=True)

        if inspect.isasyncgenfunction(fn):

            @functools.wraps(fn)
            async def agen_wrapper(*args, **kwargs):
                st = begin(args, kwargs)
                items = []
                try:
                    async for item in fn(*args, **kwargs):
                        items.append(item)
                        yield item
                except BaseException as e:  # Catch GeneratorExit so close() also ends the span.
                    if isinstance(e, GeneratorExit):
                        finish(st, items)
                    else:
                        finish(st, exc=e)
                    raise
                finish(st, items)

            return agen_wrapper  # type: ignore[return-value]

        if inspect.isgeneratorfunction(fn):

            @functools.wraps(fn)
            def gen_wrapper(*args, **kwargs):
                st = begin(args, kwargs)
                items = []
                try:
                    for item in fn(*args, **kwargs):
                        items.append(item)
                        yield item
                except BaseException as e:
                    if isinstance(e, GeneratorExit):
                        finish(st, items)
                    else:
                        finish(st, exc=e)
                    raise
                finish(st, items)

            return gen_wrapper  # type: ignore[return-value]

        if inspect.iscoroutinefunction(fn):

            @functools.wraps(fn)
            async def async_wrapper(*args, **kwargs):
                st = begin(args, kwargs)
                try:
                    result = await fn(*args, **kwargs)
                except BaseException as e:
                    finish(st, exc=e)
                    raise
                finish(st, result)
                return result

            return async_wrapper  # type: ignore[return-value]

        @functools.wraps(fn)
        def wrapper(*args, **kwargs):
            st = begin(args, kwargs)
            try:
                result = fn(*args, **kwargs)
            except BaseException as e:
                finish(st, exc=e)
                raise
            finish(st, result)
            return result

        return wrapper  # type: ignore[return-value]

    return deco


def agent(name: str, description: str | None = None) -> Callable[[F], F]:
    """Mark an agent entry point with an invoke_agent span."""
    return _decorate(_Kind("agent", name, description))


def tool(name: str, description: str | None = None) -> Callable[[F], F]:
    """Mark a tool function with an execute_tool span."""
    return _decorate(_Kind("tool", name, description))


def workflow(name: str) -> Callable[[F], F]:
    """Mark a workflow with an invoke_workflow span."""
    return _decorate(_Kind("workflow", name))


def llm(model: str, provider: str | None = None) -> Callable[[F], F]:
    """Mark an uninstrumented model call, such as a custom gateway or private SDK call, with a chat {model} span.

    Use annotate to add token usage, the response model, and messages. Nested calls instrumented with util-genai contribute to this span (contract §4.1).
    """
    return _decorate(_Kind("llm", model, provider=provider))


def embedding(model: str, provider: str | None = None) -> Callable[[F], F]:
    """Mark an uninstrumented embedding call with an embeddings {model} span that omits input content."""
    return _decorate(_Kind("embedding", model, provider=provider))


def retrieval(name: str) -> Callable[[F], F]:
    """Mark a retrieval call to a vector database or search engine with a retrieval {name} span and use the return value as the retrieved documents."""
    return _decorate(_Kind("retrieval", name))


def annotate(
    *,
    input: Any = _UNSET,  # noqa: A002
    output: Any = _UNSET,
    model: str | None = None,
    usage: Mapping[str, Any] | None = None,
    finish_reasons: list[str] | tuple[str, ...] | None = None,
    tags: Mapping[str, Any] | None = None,
    tools: Any = None,
    request: Mapping[str, Any] | None = None,
) -> None:
    """Add data to the innermost semantic API span (contract §4.2). With no active semantic span, this is a no-op.

    The usage keys are input_tokens, output_tokens, cache_read_input_tokens, and cache_write_input_tokens.
    tools (llm only, follows the content capture switch) are the tool definitions sent to the model, for example the
    OpenAI-style list. request (llm only, always written) holds request parameters such as temperature or max_tokens;
    names without a util-genai field are written as gen_ai.request.<name>. Values must be numbers, strings, booleans
    or lists of strings.
    """
    try:
        frame = otel_context.get_value(_FRAME_KEY)
        if not isinstance(frame, _Frame):
            return
        inv, kind = frame.inv, frame.kind
        if input is not _UNSET and inv.should_capture_content:
            _write_input(frame, input, structured=True)
        if output is not _UNSET and kind != "embedding":
            frame.output_set = True
            if inv.should_capture_content:
                _write_output(frame, output, structured=True)
        if tools is not None and kind == "llm" and inv.should_capture_content:
            defs = _tool_definitions(tools)
            if defs and _serializable_tools(defs):
                inv.tool_definitions = defs
            elif defs:
                _count_dropped("tool_definitions")
                logger.debug("flashcat-genai-otel: 工具定义无法序列化，已丢弃")
        if request and kind == "llm" and isinstance(request, Mapping):
            _apply_request(inv, request)
        if model is not None and kind in ("llm", "embedding"):
            inv.response_model_name = str(model)
        if usage and kind in ("llm", "embedding"):
            fields = ("input_tokens",) if kind == "embedding" else (
                "input_tokens", "output_tokens", "cache_read_input_tokens", "cache_write_input_tokens")
            for f in fields:
                v = _count(usage.get(f))
                if v is not None:
                    setattr(inv, f, v)
        if finish_reasons is not None and kind == "llm":
            inv.finish_reasons = [str(x) for x in finish_reasons]
        if tags:
            for k, v in tags.items():
                inv.attributes[f"flashcat.tag.{k}"] = str(v)
    except Exception:  # noqa: BLE001 SDK failures must leave application code unaffected.
        logger.debug("flashcat-genai-otel: annotate 失败", exc_info=True)


@contextlib.contextmanager
def trace(name: str, attributes: Mapping[str, Any] | None = None) -> Iterator[trace_api.Span]:
    """Create a plain root span for a script or task without GenAI semantics."""
    tracer = trace_api.get_tracer(SCOPE)
    with tracer.start_as_current_span(name, attributes=dict(attributes or {})) as span:
        yield span


@contextlib.contextmanager
def session(
    conversation_id: str | None = None,
    user_id: str | None = None,
    tags: Mapping[str, Any] | None = None,
    propagate: bool = False,
) -> Iterator[None]:
    """Set session context so ContextEnricher writes gen_ai.conversation.id, user.id, and flashcat.tag.* at span start.

    Baggage is off by default because HTTP headers would expose user_id and other data to downstream services.
    Pass propagate=True to correlate sessions across services.
    """
    ctx = otel_context.get_current()
    if conversation_id:
        ctx = otel_context.set_value(CONV_KEY, str(conversation_id), ctx)
    if user_id:
        ctx = otel_context.set_value(USER_KEY, str(user_id), ctx)
    if tags:
        merged = dict(otel_context.get_value(TAGS_KEY, ctx) or {})
        merged.update({str(k): str(v) for k, v in tags.items()})
        ctx = otel_context.set_value(TAGS_KEY, merged, ctx)
    if propagate:
        if conversation_id:
            ctx = baggage.set_baggage("gen_ai.conversation.id", str(conversation_id), ctx)
        if user_id:
            ctx = baggage.set_baggage("user.id", str(user_id), ctx)
    token = otel_context.attach(ctx)
    try:
        yield
    finally:
        otel_context.detach(token)


# experiment_mark() arguments: how to check them and what the warning says.
_MARK_ARGUMENTS: dict[str, tuple[Callable[[object], bool], str]] = {
    "experiment_id": (valid_experiment_id, "必须是平台的实验 ID（十进制正整数）"),
    "item_key": (valid_item_key, "必须是样例的 item_key（最长 64 个字母、数字、下划线或短横线）"),
    "exec": (valid_exec, '必须是字符串 <run_index>.<attempt>（两个 1 到 9999 的整数，例如 "2.1"）'),
}
_mark_warned: set[str] = set()


def _valid_marks(**marks: object) -> bool:
    ok = True
    for name, value in marks.items():
        valid, rule = _MARK_ARGUMENTS[name]
        if valid(value):
            continue
        ok = False
        if name not in _mark_warned:
            _mark_warned.add(name)  # Once per argument: a service may pass bad marks on every message.
            logger.warning("flashcat-genai-otel: experiment_mark() 的 %s %s，收到 %.80r；不写实验标记", name, rule, value)
    return ok


@contextlib.contextmanager
def experiment_mark(experiment_id: str | int, item_key: str, exec: str) -> Iterator[None]:  # noqa: A002
    """Mark every span started inside as part of one experiment record (contract §11.8).

    For services that get the marks in their own way, such as a field of a chat message or a queue job. The marks are
    the experiment ID, the sample's item_key and the execution number "<run_index>.<attempt>", for example "2.1".
    The call is explicit, so FLASHCAT_ACCEPT_EXPERIMENT does not apply. It takes precedence over marks around it and in baggage.
    It never raises: with an invalid argument it changes nothing and logs one warning per argument name.
    """
    if isinstance(experiment_id, int) and not isinstance(experiment_id, bool):
        experiment_id = str(experiment_id)
    if not _valid_marks(experiment_id=experiment_id, item_key=item_key, exec=exec):
        yield
        return
    ctx = otel_context.set_value(EXPERIMENT_KEY, experiment_id)
    ctx = otel_context.set_value(ITEM_KEY, item_key, ctx)
    ctx = otel_context.set_value(EXEC_KEY, exec, ctx)
    token = otel_context.attach(ctx)
    try:
        yield
    finally:
        otel_context.detach(token)


@contextlib.contextmanager
def experiment_scope(experiment_id: str, item_key: str) -> Iterator[None]:
    """Private, for flashcat.genai.experiments: attach an empty context that carries only the experiment marks.

    Starting from an empty context makes the next span a new trace root, outside any span or session() around the caller.
    ContextEnricher writes the marks on every span started inside (contract §11.1). There is no execution number among them:
    in-process runs are found by trace ID, and for a running service the runner adds it around the task only.
    """
    ctx = otel_context.set_value(EXPERIMENT_KEY, str(experiment_id), otel_context.Context())
    ctx = otel_context.set_value(ITEM_KEY, str(item_key), ctx)
    token = otel_context.attach(ctx)
    try:
        yield
    finally:
        otel_context.detach(token)
