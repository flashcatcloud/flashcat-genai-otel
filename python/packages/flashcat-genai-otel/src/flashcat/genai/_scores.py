"""genai.score(): evaluation results as OTLP log records on a private logs pipeline (contract §10).

score() turns one evaluation result into a `gen_ai.evaluation.result` event and hands it to a LoggerProvider that the
SDK creates on the first call and never sets as the global provider, so the application's own logging is untouched.
The pipeline uses the same endpoint rules, auth, gzip, timeout, bounded retries and deadlines as span export.
"""

from __future__ import annotations

import datetime as dt
import json
import logging
import math
import re
import threading
import time
from typing import Any, Mapping

from opentelemetry import context as otel_context
from opentelemetry import trace as trace_api
from opentelemetry._logs import SeverityNumber
from opentelemetry.sdk._logs import LoggerProvider
from opentelemetry.sdk._logs.export import BatchLogRecordProcessor
from opentelemetry.sdk.trace import TracerProvider
from opentelemetry.trace import NonRecordingSpan, SpanContext, TraceFlags

from ._export import ExportStats, basic_auth, log_exporter
from ._processors import _SENSITIVE_KEY, CONV_KEY, TRUNCATED_ATTR, MaskingConfig, _truncate_utf8, content_rules, mask_content
from .version import __version__

logger = logging.getLogger("flashcat.genai")

EVENT_NAME = "gen_ai.evaluation.result"
SOURCES = ("feedback", "outcome", "external")
ASSESSMENTS = ("pass", "fail")

NAME = "gen_ai.evaluation.name"
VALUE = "gen_ai.evaluation.score.value"
LABEL = "gen_ai.evaluation.score.label"
EXPLANATION = "gen_ai.evaluation.explanation"
CONVERSATION = "gen_ai.conversation.id"
SUBJECT_TYPE = "flashcat.score.subject_type"
SOURCE = "flashcat.score.source"
AUTHOR = "flashcat.score.author"
ASSESSMENT = "flashcat.score.assessment"
SCORE_ID = "flashcat.score.id"
METADATA = "flashcat.score.metadata"

_TRACE_ID = re.compile(r"[0-9a-fA-F]{32}")
_SPAN_ID = re.compile(r"[0-9a-fA-F]{16}")


class _Invalid(Exception):
    """An argument score() cannot send. The message is a short reason code for the log line."""


class _Stats:
    def __init__(self) -> None:
        self._lock = threading.Lock()
        self.counts = {"sent": 0, "dropped_no_subject": 0, "dropped_invalid": 0, "dropped_unavailable": 0,
                       "source_replaced": 0, "metadata_dropped": 0}

    def inc(self, key: str) -> None:
        with self._lock:
            self.counts[key] = self.counts.get(key, 0) + 1

    def snapshot(self) -> dict:
        with self._lock:
            return dict(self.counts)


class _Pipeline:
    def __init__(self, provider: LoggerProvider, stats: ExportStats) -> None:
        self.provider = provider
        self.stats = stats
        self.logger = provider.get_logger("flashcat.genai", __version__)


_lock = threading.Lock()
_stats: _Stats | None = None  # Created by the first score() call; diagnostics show "scores" only after that.
_pipeline: _Pipeline | None = None
_unavailable: str | None = None  # Why the pipeline could not be built, as of the last attempt.
_final = False  # The reason no longer changes (it came from settings after init), so it is not recomputed.
_rules_cache: tuple[object, list] | None = None
_warned: set[str] = set()


def _reset() -> None:
    """Forget all score state (tests only). Does not shut down a pipeline that was built."""
    global _stats, _pipeline, _unavailable, _final, _rules_cache
    with _lock:
        _stats, _pipeline, _unavailable, _final, _rules_cache = None, None, None, False, None
        _warned.clear()


def _warn_once(key: str, message: str, *args: Any) -> None:
    if key not in _warned:
        _warned.add(key)
        logger.warning("flashcat-genai-otel: " + message, *args)


def _state() -> dict:
    from . import _state as state  # noqa: PLC0415  The package module owns init state; read it on every call.

    return state


def _get_stats() -> _Stats:
    global _stats
    if _stats is None:
        with _lock:
            if _stats is None:
                _stats = _Stats()
    return _stats


# ---- Arguments ----


def _id(value: Any, pattern: re.Pattern, what: str) -> int | None:
    """Parse a lowercase or uppercase hex ID. None and "" mean not given; anything else invalid is an error."""
    if value is None or value == "":
        return None
    if not isinstance(value, str) or not pattern.fullmatch(value):
        raise _Invalid(f"invalid_{what}")
    n = int(value, 16)
    if n == 0:
        raise _Invalid(f"invalid_{what}")
    return n


def _text(value: Any, what: str) -> str | None:
    if value is None or value == "":
        return None
    if not isinstance(value, str):
        raise _Invalid(f"invalid_{what}")
    return value


def _value(value: Any) -> bool | float | None:
    """bool is checked first: True stays a boolean instead of becoming 1. Numbers go out as doubles."""
    if value is None or isinstance(value, bool):
        return value
    if isinstance(value, (int, float)):
        try:
            v = float(value)
        except OverflowError:
            raise _Invalid("invalid_value") from None
        if not math.isfinite(v):
            raise _Invalid("invalid_value")
        return v
    raise _Invalid("invalid_value")


def _timestamp_ns(value: Any) -> int:
    if value is None:
        return time.time_ns()
    if isinstance(value, dt.datetime):
        secs = value.timestamp()  # A naive datetime is local time, as datetime.timestamp() treats it.
    elif isinstance(value, (int, float)) and not isinstance(value, bool):
        secs = float(value)
    else:
        raise _Invalid("invalid_timestamp")
    if not math.isfinite(secs) or secs <= 0:
        raise _Invalid("invalid_timestamp")
    return int(round(secs * 1_000_000)) * 1000


def _metadata(value: Any, stats: _Stats) -> str | None:
    if value is None:
        return None
    try:
        if not isinstance(value, Mapping):
            raise TypeError(type(value).__name__)
        return json.dumps(dict(value), ensure_ascii=False, allow_nan=False, separators=(",", ":"))
    except Exception as e:  # noqa: BLE001  Drop only the metadata; the score is still sent.
        stats.inc("metadata_dropped")
        _warn_once("metadata", "score() 的 metadata 必须是可 JSON 序列化的 dict，已丢弃 metadata（%s: %s）", type(e).__name__, e)
        return None


def _explicit_context(trace_id: int, span_id: int | None) -> otel_context.Context:
    sc = SpanContext(trace_id=trace_id, span_id=span_id or 0, is_remote=True, trace_flags=TraceFlags(TraceFlags.SAMPLED))
    return trace_api.set_span_in_context(NonRecordingSpan(sc), otel_context.Context())


# ---- Pipeline ----


def _build(state: dict) -> tuple[_Pipeline | None, str | None]:
    """Create the logs pipeline on first use. Returns (pipeline, None) or (None, reason)."""
    if state.get("shutdown_started"):
        return None, "shut_down"
    if not state.get("initialized"):
        return None, "not_initialized"
    s = state["settings"]
    if s.disabled:
        return None, "disabled"
    if s.exporter == "none":
        return None, "exporter_none"
    res = state.get("providers")
    if res is None or res.control is None:
        return None, "init_failed"
    if not s.logs_endpoint:
        return None, "no_endpoint"
    auth = basic_auth(s.api_key) if s.api_key else s.auth_header
    if not auth:
        return None, "no_api_key"
    if isinstance(res.tracer_provider, TracerProvider):
        resource = res.tracer_provider.resource  # Same resource (service.name) as the spans, in every scenario.
    else:
        from ._providers import build_resource  # noqa: PLC0415

        resource = build_resource(s)
    stats = ExportStats("logs")
    exporter = log_exporter(s.logs_endpoint, auth, s.export_timeout_s, stats, res.control)
    provider = LoggerProvider(resource=resource, shutdown_on_exit=False)
    provider.add_log_record_processor(BatchLogRecordProcessor(exporter))
    return _Pipeline(provider, stats), None


def _get_pipeline() -> tuple[_Pipeline | None, str | None]:
    global _pipeline, _unavailable, _final
    if _state().get("shutdown_started"):
        return None, "shut_down"  # also when the pipeline exists: it is closed or closing
    if _pipeline is not None:
        return _pipeline, None
    with _lock:
        if _pipeline is not None:
            return _pipeline, None
        if _final:
            return None, _unavailable
        state = _state()
        try:
            pipe, reason = _build(state)
        except Exception as e:  # noqa: BLE001
            pipe, reason = None, f"failed: {type(e).__name__}: {e}"
        if pipe is not None:
            _pipeline = pipe
        else:
            _unavailable = reason
            # Settings do not change after init; before init (or once shutdown began) the next call checks again.
            _final = bool(state.get("initialized")) and reason not in ("not_initialized", "shut_down")
        return pipe, reason


def provider() -> LoggerProvider | None:
    with _lock:
        return _pipeline.provider if _pipeline is not None else None


def drop_pending() -> None:
    with _lock:
        pipe = _pipeline
    if pipe is not None:
        pipe.stats.drop_pending()


def snapshot() -> dict | None:
    """The diagnostics "scores" field, or None when score() was never called."""
    stats = _stats
    if stats is None:
        return None
    out: dict[str, Any] = stats.snapshot()
    with _lock:
        pipe, reason = _pipeline, _unavailable
    if _state().get("shutdown_started"):
        out["pipeline"] = "shut_down"
    else:
        out["pipeline"] = "active" if pipe is not None else (reason or "not_created")
    if pipe is not None:
        out["export"] = pipe.stats.snapshot()
    else:
        out["export"] = {"ok": 0, "network": 0, "dropped_queue_full": 0, "rejected_log_records": 0, "last_error": None}
    return out


# ---- Masking (contract §6) ----


def _masking_rules(cfg: MaskingConfig) -> list:
    global _rules_cache
    cached = _rules_cache
    if cached is not None and cached[0] is cfg:
        return cached[1]
    rules = content_rules(cfg)
    _rules_cache = (cfg, rules)
    return rules


def _mask(attrs: dict, cfg: MaskingConfig) -> None:
    """L1 by key name, L2 on the explanation (content), L3 truncation of every string; the same rules as spans.

    The explanation is always masked: unlike span content it does not depend on the content capture switch.
    """
    truncated = False
    for k, v in list(attrs.items()):
        if not isinstance(v, str):
            continue
        nv = v
        if cfg.key_masking and _SENSITIVE_KEY.search(k):
            nv = "[REDACTED]"
        elif k == EXPLANATION:
            nv = mask_content(nv, _masking_rules(cfg), cfg.scan_limit_bytes)
        nv, cut = _truncate_utf8(nv, cfg.truncate_bytes)
        truncated = truncated or cut
        attrs[k] = nv
    if truncated:
        attrs[TRUNCATED_ATTR] = True


# ---- score() ----


def score(
    name: str,
    *,
    value: bool | int | float | None = None,
    label: str | None = None,
    assessment: str | None = None,
    comment: str | None = None,
    source: str = "feedback",
    author: str | None = None,
    trace_id: str | None = None,
    span_id: str | None = None,
    session_id: str | None = None,
    score_id: str | None = None,
    timestamp: dt.datetime | float | None = None,
    metadata: Mapping[str, Any] | None = None,
) -> bool:
    """Record an evaluation result (contract §10). Returns True when the event is queued for export.

    The subject is, in this order: a span (span_id together with trace_id), a run (trace_id), the run of the active span
    in the current context (its trace, not the span itself), or a session (session_id). With none of them the call
    returns False. The application never gets an exception from score().
    """
    try:
        stats = _get_stats()
    except Exception:  # noqa: BLE001
        return False
    try:
        return _score(stats, name, value, label, assessment, comment, source, author, trace_id, span_id, session_id,
                      score_id, timestamp, metadata)
    except _Invalid as e:
        stats.inc("dropped_invalid")
        _warn_once(f"invalid:{e}", "score() 参数不合法（%s），本次评分未发送", e)
        return False
    except Exception as e:  # noqa: BLE001  SDK failures never reach application code.
        stats.inc("dropped_invalid")
        _warn_once(f"error:{type(e).__name__}", "score() 失败（%s: %s），本次评分未发送", type(e).__name__, e)
        return False


def _score(stats: _Stats, name, value, label, assessment, comment, source, author, trace_id, span_id, session_id,
           score_id, timestamp, metadata) -> bool:
    if not isinstance(name, str) or not name.strip():
        raise _Invalid("invalid_name")
    v = _value(value)
    label = _text(label, "label")
    comment = _text(comment, "comment")
    if v is None and label is None and comment is None:
        raise _Invalid("missing_value")  # The receiver rejects a score with no value, label or explanation.
    if assessment is not None and assessment not in ASSESSMENTS:
        raise _Invalid("invalid_assessment")
    author = _text(author, "author")
    score_id = _text(score_id, "score_id")
    session_id = _text(session_id, "session_id")
    tid = _id(trace_id, _TRACE_ID, "trace_id")
    sid = _id(span_id, _SPAN_ID, "span_id")
    ts = _timestamp_ns(timestamp)

    if sid is not None:
        if tid is None:
            raise _Invalid("span_id_without_trace_id")
        subject, ctx = "span", _explicit_context(tid, sid)
    elif tid is not None:
        subject, ctx = "run", _explicit_context(tid, None)
    elif trace_api.get_current_span().get_span_context().is_valid:
        # The run of the active span: its context (trace_id, span_id, trace_flags) goes on the record, and
        # flashcat.score.subject_type says the subject is the whole run, not this span.
        subject, ctx = "run", otel_context.get_current()
    elif session_id is not None:
        subject, ctx = "session", otel_context.Context()
    else:
        stats.inc("dropped_no_subject")
        _warn_once("no_subject", "score() 没有对象：请在请求上下文里调用，或显式传 trace_id / span_id / session_id；本次评分未发送")
        return False

    if source is None:
        source = "feedback"
    elif source not in SOURCES:
        stats.inc("source_replaced")
        _warn_once("source", "score() 的 source 只能是 feedback / outcome / external，收到 %r，按 feedback 发送", source)
        source = "feedback"
    meta = _metadata(metadata, stats)

    pipe, reason = _get_pipeline()
    if pipe is None:
        stats.inc("dropped_unavailable")
        _warn_once(f"unavailable:{reason}", "score() 无法发送（%s），本次评分未发送", reason)
        return False

    attrs: dict[str, Any] = {"event.name": EVENT_NAME, NAME: name, SUBJECT_TYPE: subject, SOURCE: source}
    if v is not None:
        attrs[VALUE] = v
    if label is not None:
        attrs[LABEL] = label
    if comment is not None:
        attrs[EXPLANATION] = comment
    if author is not None:
        attrs[AUTHOR] = author
    if assessment is not None:
        attrs[ASSESSMENT] = assessment
    if score_id is not None:
        attrs[SCORE_ID] = score_id
    if meta is not None:
        attrs[METADATA] = meta
    conversation = session_id
    if conversation is None and subject != "session":
        current = otel_context.get_value(CONV_KEY)  # genai.session(conversation_id=...) around the call
        conversation = str(current) if current else None
    if conversation is not None:
        attrs[CONVERSATION] = conversation
    _mask(attrs, _state().get("masking") or MaskingConfig())

    pipe.logger.emit(timestamp=ts, context=ctx, severity_number=SeverityNumber.INFO, attributes=attrs, event_name=EVENT_NAME)
    stats.inc("sent")
    return True
