"""The marks of the record a task is running (contract §11.9), for tasks that call the application in another process."""

from __future__ import annotations

from dataclasses import dataclass
from urllib.parse import quote

from opentelemetry import context as otel_context
from opentelemetry import trace as trace_api
from opentelemetry.context import Context
from opentelemetry.trace.propagation.tracecontext import TraceContextTextMapPropagator

from .._processors import EXEC_ATTR, EXEC_KEY, EXPERIMENT_ATTR, ITEM_ATTR

ATTEMPT = 1  # The runner runs every repetition once. Voiding a record and running it again happens outside the runner.
# Set only while the task runs: evaluators run in the same process but are not part of the tested run.
_TASK_KEY = otel_context.create_key("flashcat.experiment_task")


@dataclass(frozen=True)
class Mark:
    """The execution a task is running. The first three values are what the service writes on its spans."""

    experiment_id: str  # Decimal digits, as on the spans.
    item_key: str
    exec: str  # The execution number, "<run_index>.<attempt>".
    run_index: int  # Which repetition of the sample, from 1.


def new_mark(experiment_id: str, item_key: str, run_index: int) -> Mark:
    return Mark(experiment_id=experiment_id, item_key=item_key, exec=f"{run_index}.{ATTEMPT}", run_index=run_index)


def task_context(mark: Mark, experiment_span: trace_api.SpanContext, mark_spans: bool) -> Context:
    """The context the task runs in. With mark_spans, spans started inside also carry the execution number."""
    ctx = otel_context.set_value(_TASK_KEY, (mark, experiment_span))
    return otel_context.set_value(EXEC_KEY, mark.exec, ctx) if mark_spans else ctx


def current_mark() -> Mark | None:
    """The marks of the record this task is running, for a service that takes them in its own way, such as a field of the
    request that creates a chat session. None outside a task, and in threads the task starts without its context."""
    task = otel_context.get_value(_TASK_KEY)
    return task[0] if task else None  # type: ignore[index]


def mark_headers() -> dict[str, str]:
    """Request headers that make the called service's spans part of this record: the marks as baggage, and the experiment
    span as traceparent. Empty where current_mark() is None. Send them only to the service under test."""
    task = otel_context.get_value(_TASK_KEY)
    if not task:
        return {}
    mark, experiment_span = task  # type: ignore[misc]
    marks = ((EXPERIMENT_ATTR, mark.experiment_id), (ITEM_ATTR, mark.item_key), (EXEC_ATTR, mark.exec))
    headers = {"baggage": ",".join(f"{k}={quote(v, safe='')}" for k, v in marks)}
    # W3C whatever OTEL_PROPAGATORS says: the service reads the marks from W3C baggage.
    span = trace_api.NonRecordingSpan(experiment_span)
    TraceContextTextMapPropagator().inject(headers, trace_api.set_span_in_context(span, Context()))
    return headers
