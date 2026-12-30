"""The experiment runner (contract §11): create the experiment, run every record in its own trace, evaluate, report, finish.

Each record runs inside an experiment span that is the root of a new trace. The span and every span started inside it
carry flashcat.experiment.id and flashcat.dataset.item_id, which keep experiment runs out of production views.

With mode "local" or "remote" the application is a running service and the task calls it (contract §11.9): the platform
finds a record's runs by the marks instead of the experiment span's trace ID.
"""

from __future__ import annotations

import asyncio
import inspect
import json
import logging
import subprocess
import sys
import threading
import time
from concurrent.futures import ThreadPoolExecutor, as_completed
from dataclasses import asdict, dataclass, field
from typing import Any, Callable, Mapping, Sequence

from opentelemetry import context as otel_context
from opentelemetry import trace as trace_api
from opentelemetry.trace import Status, StatusCode
from opentelemetry.util.genai.types import InputMessage, OutputMessage
from opentelemetry.util.genai.utils import gen_ai_json_dumps

from .._processors import EXEC_ATTR, EXPERIMENT_ATTR, ITEM_ATTR, TRUNCATED_ATTR, MaskingConfig, _truncate_utf8, mask_content
from .._scores import _masking_rules
from .._semantics import _TRUNCATED, INPUT_CHARS_ATTR, OUTPUT_CHARS_ATTR, _messages, _serialize_ex, experiment_scope
from ..version import __version__
from ._client import DEFAULT_TIMEOUT_S, EVALUATE_TIMEOUT_S, Client, ExperimentError, retryable
from ._dataset import Dataset, Record
from ._evaluators import (EvaluationResult, RemoteEvaluator, declaration, error_result, exception_text, from_platform,
                          local_name, to_result)
from ._mark import ATTEMPT, new_mark, task_context

logger = logging.getLogger("flashcat.genai.experiments")

SCOPE = "flashcat.genai.experiments"
KIND_ATTR = "flashcat.span.kind"
RUN_INDEX_ATTR = "flashcat.experiment.run_index"
EXPERIMENT_NAME_ATTR = "flashcat.experiment.name"
DATASET_NAME_ATTR = "flashcat.dataset.name"
INPUT_ATTR = "gen_ai.input.messages"
OUTPUT_ATTR = "gen_ai.output.messages"

MAX_RUNS = 20
MAX_CONFIG_BYTES = 16 * 1024
RECORD_BATCH = 20  # Records per record/add call; the platform accepts up to record_batch_max (default 100).
MAX_BODY_BYTES = 512 * 1024  # Per record/add call: proxies in front of the platform often stop at 1 MB (nginx's default).
REPORT_INTERVAL_S = 2.0  # Report what is pending at least this often, so the experiment page shows progress.
FLUSH_TIMEOUT_S = 10.0
# Deferred platform evaluators (contract §11.7): after the last record the runner polls experiment/eval/list.
POLL_INTERVAL_S = 2.0
EVAL_LIST_PAGE = 500
MAX_PAGES_PER_POLL = 1000
MIN_OUTPUT_CHARS = 100  # Always below the platform's size limit, whose lowest setting is 1024 bytes.
TERMINAL = ("ok", "error", "skipped")
# Where the application runs: in this process, or as a service the task calls, started locally or already online.
INPROC = "inproc"
MODES = (INPROC, "local", "remote")
DECLARED_FIELDS = ("service_version", "prompt_version", "model")


@dataclass
class Row:
    """One record: one sample run once."""

    item_key: str
    run_index: int
    trace_id: str
    span_id: str
    input: Any
    output: Any
    expected_output: Any
    evaluations: dict[str, EvaluationResult] = field(default_factory=dict)
    error: str = ""
    duration_ms: int = 0


@dataclass
class ExperimentResults:
    experiment_id: int
    url: str
    rows: list[Row]
    summary: dict = field(default_factory=dict)
    summary_evaluations: dict[str, EvaluationResult] = field(default_factory=dict)
    # How long run() waited for deferred platform evaluators, and how many of their results were still missing then
    # (status "pending", status_reason "wait_timeout"). The platform keeps evaluating those.
    wait_seconds: float = 0.0
    unevaluated: int = 0


def _accepts_one_arg(fn: Callable) -> bool:
    """True when fn takes exactly one positional argument, so task(input_data) works as well as task(input_data, config)."""
    try:
        params = list(inspect.signature(fn).parameters.values())
    except (TypeError, ValueError):
        return False
    if any(p.kind == p.VAR_POSITIONAL for p in params):
        return False
    positional = [p for p in params if p.kind in (p.POSITIONAL_ONLY, p.POSITIONAL_OR_KEYWORD)]
    return len(positional) == 1


def _resolve(value: Any) -> Any:
    """Await an awaitable returned by an async task or evaluator, in a fresh event loop of the worker thread."""
    if inspect.isawaitable(value):
        async def wait() -> Any:
            return await value

        return asyncio.run(wait())
    return value


def _content_attrs(value: Any, output: bool) -> dict:
    """The same input / output attributes the workflow and agent decorators write, regardless of the content switch."""
    cls, role, key, chars = (OutputMessage, "assistant", OUTPUT_ATTR, OUTPUT_CHARS_ATTR) if output else (
        InputMessage, "user", INPUT_ATTR, INPUT_CHARS_ATTR)
    msgs, orig = _messages(value, role, cls, structured=False)
    attrs: dict[str, Any] = {key: gen_ai_json_dumps([asdict(m) for m in msgs])}
    if orig is not None:
        attrs[chars] = orig
        attrs[TRUNCATED_ATTR] = True
    return attrs


def _json_object(pairs: list[tuple[str, Any]]) -> dict:
    if len(dict(pairs)) != len(pairs):
        raise ValueError("keys that masking made equal")
    return dict(pairs)


def _not_json(constant: str) -> Any:
    raise ValueError(f"{constant} is not JSON")


def _reported_output(value: Any) -> Any:
    """The task's return value as it goes to the platform with the record: the text the experiment span records, cut and
    masked by the same rules (contract §6), and a JSON value again when that text still is one."""
    from .. import _state  # noqa: PLC0415

    try:
        text, cut = _serialize_ex(value)
        text = text.encode("utf-8", "replace").decode("utf-8")  # Lone surrogates cannot be sent.
        cfg = _state.get("masking") or MaskingConfig()
        text, short = _truncate_utf8(mask_content(text, _masking_rules(cfg), cfg.scan_limit_bytes), cfg.truncate_bytes)
    except Exception:  # noqa: BLE001  The span has no output either; the record still counts.
        return None
    if short:
        return text + _TRUNCATED
    if isinstance(value, str) or cut is not None:
        return text
    try:
        return json.loads(text, object_pairs_hook=_json_object, parse_constant=_not_json)
    except (ValueError, RecursionError):
        return text


def _shorter_output(output: Any) -> str | None:
    """Half of a reported output, for a platform whose size limit is lower than the runner's. None: nothing left to cut."""
    text = output if isinstance(output, str) else json.dumps(output, ensure_ascii=False)
    text = text.removesuffix(_TRUNCATED)
    return text[:len(text) // 2] + _TRUNCATED if len(text) > MIN_OUTPUT_CHARS else None


_NO_TRACING = ("tracing is not active, so experiment records would have no trace IDs: call genai.init() with the SDK "
               "enabled (unset FLASHCAT_DISABLED / OTEL_SDK_DISABLED)")


def _check_tracing(settings: Any) -> None:
    """Raise before the experiment is created when spans cannot get real trace IDs.

    With the SDK disabled, or no SDK tracer provider at all, every span is a no-op with all-zero IDs; the platform
    keys records and scores by trace ID, so all records would overwrite each other. A missing ingest endpoint is fine:
    IDs are still real, only the export is off.
    """
    if getattr(settings, "disabled", False):
        raise ExperimentError("the SDK is disabled (FLASHCAT_DISABLED / OTEL_SDK_DISABLED): experiments need tracing "
                              "to give every record its own trace")
    provider = trace_api.get_tracer_provider()
    if isinstance(provider, (trace_api.NoOpTracerProvider, trace_api.ProxyTracerProvider)):
        raise ExperimentError(_NO_TRACING)


def _code_ref() -> str:
    try:
        p = subprocess.run(["git", "rev-parse", "--short", "HEAD"], capture_output=True, text=True, timeout=5)
    except Exception:  # noqa: BLE001  No git, or not a repository.
        return ""
    return p.stdout.strip()[:128] if p.returncode == 0 else ""


def _smaller_batch(e: ExperimentError, size: int) -> int:
    """For batch_too_large, the batch size to retry with: the platform's max when it gives one, else half. 0 = give up."""
    if e.code != "batch_too_large" or size <= 1:
        return 0
    m = e.details.get("max")
    if isinstance(m, int) and not isinstance(m, bool) and 1 <= m < size:
        return m
    return max(1, size // 2)


class _Reporter:
    """Collect finished records on the calling thread and send them in batches with experiment/record/add."""

    def __init__(self, client: Client, experiment_id: int, local_names: Sequence[str], by_mark: bool = False) -> None:
        self._client, self._id, self._local, self._by_mark = client, experiment_id, list(local_names), by_mark
        self._pending: list[dict] = []
        self._last = time.monotonic()
        self._batch = RECORD_BATCH  # Lowered when the platform answers batch_too_large with its record_batch_max.
        self.failed = 0
        self._warned: set[str] = set()

    def add(self, row: Row) -> None:
        run: dict[str, Any] = {"trace_id": row.trace_id, "span_id": row.span_id}
        if self._by_mark:
            # The attempt is explicit, so that a resent batch never becomes the rerun of a record voided in the meantime. The
            # output is what the caller got; the record's runs may each have another one.
            run = {"attempt": ATTEMPT, "link": "mark", "output": None if row.error else _reported_output(row.output)}
        self._pending.append({
            "item_key": row.item_key, "run_index": row.run_index, **run,
            "status": "error" if row.error else "ok", "error": row.error, "duration_ms": row.duration_ms,
            "evaluations": [] if row.error else [row.evaluations[n].to_record(n) for n in self._local if n in row.evaluations],
        })
        if len(self._pending) >= self._batch or time.monotonic() - self._last >= REPORT_INTERVAL_S:
            self.flush()

    def _next_batch(self) -> list[dict]:
        """Take the records of the next call: as many as the batch size and MAX_BODY_BYTES allow, and always at least one."""
        size, n = 64, 0  # 64 bytes for the rest of the body.
        for record in self._pending[:self._batch]:
            size += len(json.dumps(record, ensure_ascii=False, default=str).encode("utf-8", "replace")) + 2
            if n and size > MAX_BODY_BYTES:
                break
            n += 1
        chunk = self._pending[:n]
        del self._pending[:n]
        return chunk

    def flush(self) -> None:
        while self._pending:
            chunk = self._next_batch()
            try:
                dat = self._client.call("experiment/record/add", {"experiment_id": self._id, "records": chunk}) or {}
            except ExperimentError as e:
                smaller = _smaller_batch(e, len(chunk))
                if smaller:
                    self._batch = smaller
                    self._pending[:0] = chunk  # Send the same records again in smaller batches.
                    continue
                self.failed += len(chunk)
                self._warn(f"call:{e.code}", "flashcat experiments: %d record(s) not reported: %s", len(chunk), e)
                continue
            finally:
                self._last = time.monotonic()
            again = []
            for r in dat.get("rejected") or []:
                index = r.get("index")
                if r.get("code") == "output_too_large" and isinstance(index, int) and 0 <= index < len(chunk):
                    output = _shorter_output(chunk[index].get("output"))
                    if output is not None:
                        again.append({**chunk[index], "output": output})
                        continue
                self.failed += 1
                self._warn(f"rejected:{r.get('code')}", "flashcat experiments: record rejected: %s: %s", r.get("code"), r.get("message"))
            for r in dat.get("scores_rejected") or []:
                self._warn(f"score:{r.get('code')}", "flashcat experiments: evaluation result rejected: %s", r)
            self._pending[:0] = again

    def _warn(self, key: str, msg: str, *args: Any) -> None:
        if key not in self._warned:
            self._warned.add(key)
            logger.warning(msg, *args)


class Experiment:
    """An experiment definition. run() creates the experiment on the platform, runs it and returns the results."""

    def __init__(self, name: str, task: Callable, dataset: Dataset, evaluators: Sequence[Any] = (),
                 summary_evaluators: Sequence[Callable] = (), config: Mapping[str, Any] | None = None,
                 description: str = "", *, mode: str | None = None, batch: str = "", baseline: bool = False,
                 declared: Mapping[str, str] | None = None, rule: str = "") -> None:
        if not isinstance(name, str) or not 1 <= len(name.strip()) <= 128:
            raise ValueError("experiment name must be 1 to 128 characters")
        if not callable(task):
            raise TypeError("task must be a function: task(input_data, config) -> output")
        if not isinstance(dataset, Dataset) or not dataset.id:
            raise TypeError("dataset must come from pull_dataset(), create_dataset() or create_dataset_from_csv()")
        if config is not None and not isinstance(config, Mapping):
            raise TypeError("config must be a dict")
        cfg = dict(config or {})
        try:
            size = len(json.dumps(cfg, ensure_ascii=False).encode("utf-8"))
        except (TypeError, ValueError) as e:
            raise ValueError(f"config must be JSON-serializable: {e}") from None
        if size > MAX_CONFIG_BYTES:
            raise ValueError(f"config is {size} bytes; the platform keeps at most {MAX_CONFIG_BYTES}")
        if mode is not None and mode not in MODES:
            raise ValueError(f"mode must be one of {', '.join(MODES)}")
        if declared is not None and not isinstance(declared, Mapping):
            raise TypeError("declared must be a dict")
        unknown = [str(k) for k in declared or {} if k not in DECLARED_FIELDS]
        if unknown:
            raise ValueError(f"declared takes {', '.join(DECLARED_FIELDS)}, not {', '.join(unknown)}")
        self.name, self.task, self.dataset, self.config = name.strip(), task, dataset, cfg
        self.description = description or ""
        self.mode = mode or INPROC
        self._by_mark = self.mode != INPROC  # The platform finds the runs by the marks, not by the experiment span's trace.
        # Sent with experiment/create only when given; the platform has the defaults and checks the values.
        self._registration = {k: v for k, v in (("mode", mode), ("batch", batch), ("baseline", bool(baseline)),
                                                ("declared", dict(declared or {})), ("rule", rule)) if v}
        self._local: list[tuple[str, Callable]] = []
        self._remote: list[str] = []
        self._deferred: set[str] = set()  # Platform evaluators the platform runs after the run is stored (create's mode).
        for ev in evaluators or ():
            if isinstance(ev, RemoteEvaluator):
                self._remote.append(ev.name)
            elif callable(ev):
                self._local.append((local_name(ev), ev))
            else:
                raise TypeError(f"evaluators take functions and RemoteEvaluator, got {type(ev).__name__}")
        names = [n for n, _ in self._local] + self._remote
        dupes = sorted({n for n in names if names.count(n) > 1})
        if dupes:
            raise ValueError(f"evaluator names must be unique, repeated: {', '.join(dupes)}")
        self._summary: list[tuple[str, Callable]] = []
        for fn in summary_evaluators or ():
            if not callable(fn):
                raise TypeError("summary_evaluators take functions")
            self._summary.append((local_name(fn), fn))
        snames = [n for n, _ in self._summary]
        if len(set(snames)) != len(snames):
            raise ValueError("summary evaluator names must be unique")
        self._one_arg_task = _accepts_one_arg(task)
        self._async_task = inspect.iscoroutinefunction(task)
        self.id: int | None = None
        self.url = ""
        self.evaluators: list[dict] = []  # As pinned by the platform at create.
        self.results: ExperimentResults | None = None
        self._client: Client | None = None

    # ---- run ----

    def run(self, jobs: int = 1, runs: int = 1, raise_errors: bool = False, sample_size: int | None = None,
            wait_timeout: float = 120) -> ExperimentResults:
        """Run the task on every sample (runs times each) with jobs threads and return the results.

        A task error marks that record as failed and the run continues; with raise_errors=True the run stops, the
        experiment is finished as failed and the error is raised. Platform evaluators that read the run's steps are
        deferred: the platform evaluates them once the run is stored, and run() waits for their results at the end, up
        to wait_timeout seconds (0 does not wait). Results still missing then are status "pending" with status_reason
        "wait_timeout" (not evaluated in time, not a failure); the platform keeps evaluating them.
        """
        for arg, v, lo in (("jobs", jobs, 1), ("runs", runs, 1)):
            if isinstance(v, bool) or not isinstance(v, int) or v < lo:
                raise ValueError(f"{arg} must be an integer >= {lo}")
        if runs > MAX_RUNS:
            raise ValueError(f"runs must be at most {MAX_RUNS}")
        if sample_size is not None and (isinstance(sample_size, bool) or not isinstance(sample_size, int) or sample_size < 1):
            raise ValueError("sample_size must be None or an integer >= 1")
        if isinstance(wait_timeout, bool) or not isinstance(wait_timeout, (int, float)) or wait_timeout < 0:
            raise ValueError("wait_timeout must be a number of seconds >= 0")

        client = Client.from_env()  # Raises before any request when the platform URL or the token is missing.
        self._client = client
        from .. import _state, diagnostics, init  # noqa: PLC0415

        if not _state.get("initialized"):
            init()
        diag = diagnostics()
        settings = _state.get("settings")
        _check_tracing(settings)
        env = getattr(settings, "environment", None) or "prod"
        records = list(self.dataset.records[:sample_size] if sample_size else self.dataset.records)
        if not records:
            raise ExperimentError(f"dataset {self.dataset.name!r} has no records")
        # Only part of the version runs: name the samples, so the platform can tell which records are missing.
        partial = len(records) < max(self.dataset.total, len(self.dataset.records))
        selected = {"item_keys": [r.item_key for r in records]} if partial else {}

        dat = client.call("experiment/create", {
            "app": self.dataset.app, "env": env, "dataset_id": self.dataset.id, "dataset_version": self.dataset.version,
            "name": self.name, "description": self.description, "config": self.config, "code_ref": _code_ref(),
            "sdk": f"python/{__version__}", "runs": runs, "items": len(records),
            "evaluators": [{"name": n, "kind": "local", **declaration(fn)} for n, fn in self._local]
                          + [{"name": n, "kind": "platform"} for n in self._remote],
            **self._registration, **selected,
        }) or {}
        exp = dat.get("experiment") or {}
        try:
            self.id = int(exp["id"])
        except (KeyError, TypeError, ValueError):
            raise ExperimentError("experiment/create returned no experiment id", code="bad_response") from None
        self.url = str(dat.get("url") or "")
        self.evaluators = list(dat.get("evaluators") or [])
        self._deferred = {str(e.get("name")) for e in self.evaluators if isinstance(e, Mapping)
                          and e.get("kind") == "platform" and e.get("mode") == "deferred"} & set(self._remote)
        self._warn_setup(dat.get("hints") or [], diag, settings, env)

        try:
            rows, aborted, failed_reports = self._run_records(client, records, jobs, runs, raise_errors)
            from .. import flush  # noqa: PLC0415

            flush(FLUSH_TIMEOUT_S)  # Send the spans before waiting and finishing, so the platform finds the runs.
            waited, unevaluated = self._wait_deferred(client, rows, wait_timeout)
            summary_results = self._run_summary(rows)
        except BaseException as e:  # The runner itself failed or was interrupted: close the experiment, then re-raise.
            self._finish(client, "failed", f"runner stopped: {exception_text(e, 900)}", [])
            raise
        status = "failed" if aborted is not None else "finished"
        error = f"aborted on a task error: {exception_text(aborted, 900)}" if aborted is not None else ""
        fin = self._finish(client, status, error, [
            {"name": n, "value": r.value, "label": r.label, "assessment": r.assessment, "explanation": r.explanation}
            for n, r in summary_results.items() if r.status == "ok"], waited, unevaluated)
        self.results = ExperimentResults(experiment_id=self.id, url=self.url, rows=rows,
                                         summary=dict(fin.get("summary") or {}), summary_evaluations=summary_results,
                                         wait_seconds=waited, unevaluated=unevaluated)
        self._print_summary(rows, status, failed_reports, waited, unevaluated)
        if aborted is not None:
            raise aborted
        return self.results

    def _warn_setup(self, hints: Sequence[Any], diag: Mapping[str, Any], settings: Any, env: str) -> None:
        for h in hints:
            logger.warning("flashcat experiments: %s", h)
        # These two are about the application's own spans, which another process sends unless the mode is inproc.
        if not self._by_mark and getattr(settings, "capture_content", False) is False:
            logger.warning("flashcat experiments: content capture is off (FLASHCAT_CAPTURE_CONTENT); the experiment span "
                           "keeps the sample input and the task output, but model and tool spans inside the task have no "
                           "content. Set FLASHCAT_CAPTURE_CONTENT=span to see every step%s",
                           "; deferred platform evaluators cannot read tool arguments and results either"
                           if self._deferred else "")
        if not self._by_mark and env == "prod":
            logger.warning("flashcat experiments: FLASHCAT_ENVIRONMENT is prod; spans the experiment marks cannot reach "
                           "(threads started by the application without its context) would count as production traffic. "
                           "Use a non-production environment name for experiments")
        if not diag.get("enabled"):
            logger.warning("flashcat experiments: span export is not enabled (check FLASHCAT_ENDPOINT and FLASHCAT_API_KEY); "
                           "the experiment page will have results but %s",
                           "no experiment spans, only the service's own" if self._by_mark else "no traces")
        service = diag.get("service_name")
        if service and service != self.dataset.app:
            logger.warning("flashcat experiments: the dataset belongs to %r but spans are sent as %r", self.dataset.app, service)

    def _run_records(self, client: Client, records: list[Record], jobs: int, runs: int,
                     raise_errors: bool) -> tuple[list[Row], BaseException | None, int]:
        units = [(rec, i) for rec in records for i in range(1, runs + 1)]
        rows: list[Row | None] = [None] * len(units)
        reporter = _Reporter(client, self.id or 0, [n for n, _ in self._local], self._by_mark)
        aborted: BaseException | None = None

        def done(idx: int, row: Row, exc: BaseException | None) -> bool:
            rows[idx] = row
            reporter.add(row)
            return exc is not None and raise_errors

        if jobs == 1 and not self._async_task:
            for idx, (rec, run_index) in enumerate(units):
                row, exc = self._run_one(rec, run_index)
                if done(idx, row, exc):
                    aborted = exc
                    break
        else:
            pool = ThreadPoolExecutor(max_workers=jobs, thread_name_prefix="flashcat-experiment")
            try:
                futures = {pool.submit(self._run_one, rec, run_index): idx for idx, (rec, run_index) in enumerate(units)}
                for f in as_completed(futures):
                    row, exc = f.result()
                    if done(futures[f], row, exc):
                        aborted = exc
                        break
                if aborted is not None:
                    pool.shutdown(wait=True, cancel_futures=True)
                    for f, idx in futures.items():  # Records that were already running when the run stopped.
                        if rows[idx] is None and f.done() and not f.cancelled() and f.exception() is None:
                            done(idx, *f.result())
            finally:
                pool.shutdown(wait=True, cancel_futures=True)
        reporter.flush()
        return [r for r in rows if r is not None], aborted, reporter.failed

    def _run_one(self, rec: Record, run_index: int) -> tuple[Row, BaseException | None]:
        """Run one record in its own trace and evaluate it. Runs on a worker thread when jobs > 1."""
        exp_id = str(self.id)
        attrs: dict[str, Any] = {
            KIND_ATTR: "experiment", EXPERIMENT_ATTR: exp_id, ITEM_ATTR: rec.item_key, RUN_INDEX_ATTR: run_index,
            EXPERIMENT_NAME_ATTR: self.name, DATASET_NAME_ATTR: self.dataset.name,
        }
        mark = new_mark(exp_id, rec.item_key, run_index)
        if self._by_mark:
            attrs[EXEC_ATTR] = mark.exec
        try:
            attrs.update(_content_attrs(rec.input, output=False))
        except Exception:  # noqa: BLE001
            pass
        output, exc, error = None, None, ""
        tracer = trace_api.get_tracer(SCOPE, __version__)
        with experiment_scope(exp_id, rec.item_key):
            with tracer.start_as_current_span(f"experiment {self.name}", attributes=attrs, record_exception=False,
                                              set_status_on_exception=False) as span:
                sc = span.get_span_context()
                if not sc.is_valid:  # A no-op tracer: the record would have no trace to attach its results to.
                    raise ExperimentError(_NO_TRACING)
                token = otel_context.attach(task_context(mark, sc, self._by_mark))
                started = time.perf_counter()
                try:
                    out = self.task(rec.input) if self._one_arg_task else self.task(rec.input, self.config)
                    output = _resolve(out)
                except Exception as e:  # noqa: BLE001  A task error marks this record; the run goes on.
                    exc, error = e, exception_text(e)
                    span.record_exception(e)
                    span.set_status(Status(StatusCode.ERROR, error))
                finally:
                    otel_context.detach(token)
                duration_ms = int((time.perf_counter() - started) * 1000)
                if exc is None:
                    try:
                        span.set_attributes(_content_attrs(output, output=True))
                    except Exception:  # noqa: BLE001
                        pass
            row = Row(item_key=rec.item_key, run_index=run_index, trace_id=format(sc.trace_id, "032x"),
                      span_id=format(sc.span_id, "016x"), input=rec.input, output=output,
                      expected_output=rec.expected_output, error=error, duration_ms=duration_ms)
            # Evaluators run after the experiment span ends, still under the marks: any span they start (a model call
            # made by an evaluator) is a separate trace that stays out of production views. It has no execution number in
            # any mode, so its cost is never counted as the tested run's.
            row.evaluations = self._evaluate(row) if exc is None else {
                n: EvaluationResult(status="skipped", status_reason="task_error") for n in self._names()}
        return row, exc

    def _names(self) -> list[str]:
        return [n for n, _ in self._local] + self._remote

    def _evaluate(self, row: Row) -> dict[str, EvaluationResult]:
        out: dict[str, EvaluationResult] = {}
        for name, fn in self._local:
            try:
                out[name] = to_result(_resolve(fn(row.input, row.output, row.expected_output)))
            except Exception as e:  # noqa: BLE001
                out[name] = error_result(exception_text(e))
        if self._remote and self._client is not None:
            for name in self._remote:
                if name in self._deferred:
                    # The platform evaluates it after the run is stored; _wait_deferred collects the result.
                    out[name] = EvaluationResult(status="pending")
                    continue
                try:
                    run = {"attempt": ATTEMPT} if self._by_mark else {"trace_id": row.trace_id, "span_id": row.span_id}
                    dat = self._client.call("experiment/evaluate", {
                        "experiment_id": self.id, "item_key": row.item_key, "run_index": row.run_index, **run, "evaluator": name,
                        "input": row.input, "output": row.output,
                    }, timeout=EVALUATE_TIMEOUT_S) or {}
                    out[name] = from_platform(dat.get("score") or {})
                except ExperimentError as e:
                    _warn_once(f"evaluate:{name}:{e.code}", "flashcat experiments: platform evaluator %s failed: %s", name, e)
                    out[name] = EvaluationResult(error=str(e)[:1024], status="error", status_reason=e.code)
        return out

    def _wait_deferred(self, client: Client, rows: list[Row], timeout: float) -> tuple[float, int]:
        """Merge deferred results into rows until all arrived or timeout seconds passed, then mark the rest pending
        with status_reason wait_timeout. Return the seconds waited and how many results are still missing."""
        pending: dict[tuple[str, int, str], Row] = {}
        for row in rows:
            if row.error:
                continue  # Failed records have no deferred tasks; their evaluators are skipped (task_error).
            for name in self._deferred:
                if row.evaluations.get(name, EvaluationResult()).status == "pending":
                    pending[(row.item_key, row.run_index, name)] = row
        if not pending:
            return 0.0, 0
        start = time.monotonic()
        if timeout > 0:
            deadline, cursor, quick = start + timeout, 0, False
            while True:
                stop, platform_pending, unfinished, cursor = self._poll_deferred(client, deadline, cursor, pending)
                if stop or not pending:
                    break
                if platform_pending == 0 and not unfinished:
                    break  # The platform has nothing left for this experiment.
                if platform_pending == 0 and not quick:
                    quick = True  # An item finished between the page and the counts: fetch once more right away.
                    continue
                quick = False
                now = time.monotonic()
                if now >= deadline:
                    break
                time.sleep(min(POLL_INTERVAL_S, deadline - now))
        waited = round(time.monotonic() - start, 1)
        for (_, _, name), row in pending.items():
            row.evaluations[name] = EvaluationResult(status="pending", status_reason="wait_timeout")
        return waited, len(pending)

    def _poll_deferred(self, client: Client, deadline: float, cursor: int,
                       pending: dict[tuple[str, int, str], Row]) -> tuple[bool, int, bool, int]:
        """Read experiment/eval/list once, from just after the last id below which every task is finished.

        Tasks finish out of id order, so the next poll starts again at the first unfinished one rather than after the
        last id returned; a filter on finished tasks would skip a task that finishes after a later one was returned.
        Return (stop waiting, pending + queued on the platform or -1, saw an unfinished task, next cursor).
        """
        after, prefix, unfinished, platform_pending = cursor, cursor, False, -1
        for _ in range(MAX_PAGES_PER_POLL):
            timeout = min(DEFAULT_TIMEOUT_S, max(deadline - time.monotonic(), 2.0))
            try:
                dat = client.call("experiment/eval/list", {"experiment_id": self.id, "after_id": after,
                                                           "limit": EVAL_LIST_PAGE, "status": ""},
                                  timeout=timeout, retry=False) or {}
            except ExperimentError as e:
                if not e.code or e.code == "http_404":
                    logger.warning("flashcat experiments: the platform does not report deferred results "
                                   "(experiment/eval/list: %s); deferred evaluators stay pending and show up on the "
                                   "experiment page", e)
                    return True, platform_pending, unfinished, prefix
                if retryable(e):
                    _warn_once("eval_list:retry", "flashcat experiments: experiment/eval/list failed: %s; trying again "
                               "until the wait timeout", e)
                    return False, platform_pending, True, prefix
                logger.warning("flashcat experiments: experiment/eval/list failed: %s; not waiting for deferred "
                               "evaluators", e)
                return True, platform_pending, unfinished, prefix
            items = [it for it in (dat.get("items") or []) if isinstance(it, Mapping)]
            for it in items:
                try:
                    iid = int(it.get("id") or 0)
                except (TypeError, ValueError):
                    iid = 0
                if str(it.get("status") or "") in TERMINAL:
                    try:
                        key = (str(it.get("item_key") or ""), int(it.get("run_index") or 0), str(it.get("evaluator") or ""))
                    except (TypeError, ValueError):
                        key = ("", 0, "")
                    row = pending.pop(key, None)
                    if row is not None:
                        row.evaluations[key[2]] = from_platform(it)
                    if not unfinished and iid > prefix:
                        prefix = iid
                else:
                    unfinished = True
                after = max(after, iid)
            counts = dat.get("counts")
            if isinstance(counts, Mapping):
                platform_pending = int(counts.get("pending") or 0) + int(counts.get("queued") or 0)
            if not dat.get("has_more") or not items:
                break
        return False, platform_pending, unfinished, prefix

    def _run_summary(self, rows: list[Row]) -> dict[str, EvaluationResult]:
        if not self._summary:
            return {}
        inputs = [r.input for r in rows]
        outputs = [r.output for r in rows]
        expected = [r.expected_output for r in rows]
        evaluations = {n: [r.evaluations.get(n, EvaluationResult()) for r in rows] for n in self._names()}
        out: dict[str, EvaluationResult] = {}
        with experiment_scope(str(self.id), ""):
            for name, fn in self._summary:
                try:
                    out[name] = to_result(_resolve(fn(inputs, outputs, expected, evaluations)))
                except Exception as e:  # noqa: BLE001
                    out[name] = error_result(exception_text(e))
                if out[name].status == "error":
                    logger.warning("flashcat experiments: summary evaluator %s failed: %s", name, out[name].error)
        return out

    def _finish(self, client: Client, status: str, error: str, summary_evaluations: list[dict],
                wait_seconds: float = 0.0, unevaluated: int = 0) -> dict:
        body: dict[str, Any] = {"experiment_id": self.id, "status": status, "error": error,
                                "summary_evaluations": summary_evaluations}
        if self._deferred:
            body["wait_seconds"] = wait_seconds
            body["unevaluated"] = unevaluated
        try:
            return client.call("experiment/finish", body) or {}
        except ExperimentError as e:
            logger.warning("flashcat experiments: could not finish experiment %s: %s (the platform closes it after "
                           "a period without records)", self.id, e)
            return {}

    def _print_summary(self, rows: list[Row], status: str, failed_reports: int, waited: float = 0.0,
                       unevaluated: int = 0) -> None:
        try:
            print(format_summary(self.name, self.id, self.url, rows, self._local, self._remote, status, failed_reports,
                                 deferred=self._deferred, waited=waited, unevaluated=unevaluated), file=sys.stderr)
        except Exception:  # noqa: BLE001
            pass


def format_summary(name: str, experiment_id: Any, url: str, rows: list[Row], local: Sequence[tuple[str, Any]],
                   remote: Sequence[str], status: str, failed_reports: int = 0, deferred: Any = (),
                   waited: float = 0.0, unevaluated: int = 0) -> str:
    errors = sum(1 for r in rows if r.error)
    lines = [f"Experiment {name!r} #{experiment_id} {status}: {len(rows)} record(s), {errors} task error(s)"]
    evaluated = [r for r in rows if not r.error]
    for ename, kind in [(n, "local") for n, _ in local] + [(n, "platform") for n in remote]:
        results = [r.evaluations[ename] for r in evaluated if ename in r.evaluations]
        ok = [x for x in results if x.status in ("ok", "")]
        failed = sum(1 for x in results if x.status == "error")
        skipped = sum(1 for x in results if x.status == "skipped")
        pending = sum(1 for x in results if x.status == "pending")
        passed = sum(1 for x in ok if x.assessment == "pass")
        judged = passed + sum(1 for x in ok if x.assessment == "fail")
        parts = []
        if judged:
            parts.append(f"pass {passed}/{judged} ({passed / judged:.1%})")
        nums = [x.value for x in ok if x.data_type == "numeric" and isinstance(x.value, (int, float))]
        if nums:
            parts.append(f"avg {sum(nums) / len(nums):.4g} over {len(nums)}")
        labels: dict[str, int] = {}
        for x in ok:
            if x.data_type == "categorical" and x.label:
                labels[x.label] = labels.get(x.label, 0) + 1
        if labels:
            parts.append("labels " + ", ".join(f"{k}={v}" for k, v in sorted(labels.items(), key=lambda kv: -kv[1])[:5]))
        if not parts:
            parts.append("no results")
        parts.append(f"errors {failed}")
        if skipped:
            parts.append(f"skipped {skipped}")
        if pending:
            parts.append(f"pending {pending}")
        if ename in deferred:
            kind = "platform, deferred"
        lines.append(f"  {ename} ({kind}): " + ", ".join(parts))
    if deferred:
        lines.append(f"  deferred evaluators: waited {waited:.1f}s, {unevaluated} result(s) not evaluated in time "
                     "(the platform keeps evaluating them)")
    if failed_reports:
        lines.append(f"  {failed_reports} record(s) could not be reported to the platform")
    if url:
        lines.append(f"  {url}")
    return "\n".join(lines)


_warned: set[str] = set()
_warned_lock = threading.Lock()


def _warn_once(key: str, msg: str, *args: Any) -> None:
    with _warned_lock:
        if key in _warned:
            return
        _warned.add(key)
    logger.warning(msg, *args)


def experiment(name: str, task: Callable, dataset: Dataset, evaluators: Sequence[Any] = (),
               summary_evaluators: Sequence[Callable] = (), config: Mapping[str, Any] | None = None,
               description: str = "", *, mode: str | None = None, batch: str = "", baseline: bool = False,
               declared: Mapping[str, str] | None = None, rule: str = "") -> Experiment:
    """Define an experiment: task(input_data, config) -> output, local evaluator functions
    fn(input_data, output_data, expected_output) and RemoteEvaluator("name") for platform evaluators.

    mode says where the application runs: "inproc" (the default) in the task itself, "local" as a service started for the
    experiment, "remote" as a service that is already online. With the last two the task calls the service with
    mark_headers() or current_mark(). batch names the experiments run together and baseline marks the one the others are
    compared with. declared holds the versions under test (service_version, prompt_version, model), which the platform
    checks against the runs. rule is the decision rule, set before the results are known.
    """
    return Experiment(name, task, dataset, evaluators, summary_evaluators, config, description, mode=mode, batch=batch,
                      baseline=baseline, declared=declared, rule=rule)


__all__ = ["Experiment", "ExperimentResults", "Row", "experiment", "format_summary"]
