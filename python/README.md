# flashcat-genai-otel (Python)

uv workspace.

| Directory | Contents |
|---|---|
| `packages/flashcat-genai-otel` | Thin distribution with `init`, handling for three provider scenarios, export and counters, the content capture switch, masking and truncation, diagnostics, instrumentation catalog loading and conflict detection, the semantic API, and the experiment runner (`flashcat.genai.experiments`, never imported by the main package) |
| `instrumentation/flashcat-instrumentation-dashscope` | Instrumentation for the native DashScope SDK (ported from LoongSuite to the community util-genai package) |
| `instrumentation/flashcat-instrumentation-mcp` | Tool call instrumentation for the MCP Python SDK 1.x (client and server, following the OTel MCP semantic conventions). Version 2.x has built-in instrumentation and needs no separate installation |
| `tools/mock-traffic` | Demo traffic generator |

See the cross-language contract in `../spec/contract.md`.

Scores (since 0.4.0): `genai.score("user_feedback", value=False, trace_id=saved_trace_id)` sends an evaluation result
for a run, span or session as an OTLP log event; the logs endpoint is `FLASHCAT_LOGS_ENDPOINT`, by default the traces
endpoint with `/v1/traces` replaced by `/v1/logs`. See the "Scores" section of
`packages/flashcat-genai-otel/README.md` and §10 of the contract.

```bash
uv sync && uv run pytest
```

## Experiments

Since 0.5.0, `flashcat.genai.experiments` runs your application over a dataset kept on the Flashcat platform, on your
machine or in CI, and reports one result per sample: the platform shows pass rates, every run's full trace, and a
sample-by-sample comparison of two experiments. The runner is a subpackage that uses only the standard library; the
main package never imports it, so applications in production are unaffected.

```bash
export FLASHCAT_ENDPOINT=<ingest endpoint>/v1/traces   # spans, as in production
export FLASHCAT_API_KEY=<the application's ingest key>
export FLASHCAT_PLATFORM_URL=<platform address>         # datasets and experiments
export FLASHCAT_USER_TOKEN=<your personal token>
export FLASHCAT_ENVIRONMENT=experiment                  # keep experiment traffic apart from prod
python experiments/retry_fix.py
```

```python
from flashcat import genai
from flashcat.genai import experiments as fx

genai.init()                                                        # the runner calls init() itself if you do not

ds = fx.pull_dataset("order-regression", version=None, app=None)   # app defaults to the service name; None = latest
ds = fx.create_dataset("name", records=[{"input": {...}, "expected_output": "...", "metadata": {}}], unit="run", description="")
ds = fx.create_dataset_from_csv("name", "cases.csv", input_columns=["question"], expected_output_columns=["answer"], metadata_columns=[])

def task(input_data, config):                                       # the return value is the output; raising marks the record as failed
    return my_agent(input_data["question"])

def exact_match(input_data, output_data, expected_output):          # local evaluator: bool / number / str / dict / fx.EvaluationResult
    return output_data == expected_output

exp = fx.experiment(name="retry-fix", task=task, dataset=ds,
                    evaluators=[exact_match, fx.RemoteEvaluator("answer_relevance")],
                    summary_evaluators=[], config={"prompt": "v2"}, description="")
results = exp.run(jobs=4, runs=1, raise_errors=False, sample_size=None, wait_timeout=120)
print(exp.url)                                                      # the experiment page
bad = [r for r in results.rows if r.evaluations["exact_match"].assessment == "fail"]
```

- **`run()` arguments**: `jobs` threads (default 1), `runs` repetitions per sample (1 to 20), `raise_errors` stops at
  the first task error and finishes the experiment as failed (default: record the error and go on), `sample_size` runs
  only the first N samples for a trial run, `wait_timeout` is how long to wait at the end for deferred platform
  evaluators (default 120 seconds, 0 does not wait).
- **Each record is its own trace**, rooted at an experiment span. Every span your application creates inside the task
  (model calls, tools) is part of it and carries `flashcat.experiment.id` and `flashcat.dataset.item_id`, which keep it
  out of production views, metrics and online evaluation. The experiment span always records the sample input and the
  task output (masked like content); spans inside the task follow `FLASHCAT_CAPTURE_CONTENT`, so set it to `span` to see
  every step. The runner's marks stay in the process: threads your application starts without passing the context, or
  services the task calls, are not marked, which is why a non-production `FLASHCAT_ENVIRONMENT` is recommended. When the
  application is a service that the task calls, see [Run it with the runner](#run-it-with-the-runner).
- **Tools really run.** Point tools that write (orders, refunds, messages) at a test environment or replace them.
- **Evaluators.** Local evaluators run in your process: `True` / `False` is pass / fail, a number is a score, a string
  is a label, and a dict or `fx.EvaluationResult` can combine `value` or `label` with `assessment` (`pass` / `fail`) and
  `explanation`; `None` or other types are recorded as errors. Rename one with `@fx.evaluator("name")`.
  `fx.RemoteEvaluator("name")` uses a platform evaluator of the application's business group: one that reads only the
  input and output (and the sample's expected output) is evaluated right away. Since 0.6.0, one that reads the run's
  steps (tool calls, retrieved context) is deferred: the platform evaluates it once the run is stored, and `run()` waits
  for those results at the end, up to `wait_timeout`. Results still missing then have status `pending` and
  status_reason `wait_timeout` (not evaluated in time, not a failure; `results.unevaluated` counts them and
  `results.wait_seconds` is how long the run waited); the platform keeps evaluating them and the experiment page fills
  them in. Summary evaluators take `(inputs, outputs, expected_outputs, evaluations)` and run once at the end, after
  the deferred results. Evaluators are skipped for records whose task failed.
- **Evaluator declarations** (since 0.8.0). Say what a local evaluator's results mean, so the platform can tell better from
  worse when it compares two experiments: `@fx.evaluator("root_cause", data_type="categorical", labels=[...])` with the
  labels from worst to best, or `@fx.evaluator("steps", data_type="numeric", higher_is_better=False, min_delta=1)`, where
  differences up to `min_delta` count as no change. `revision` is the version of your scoring criteria and `judge_model` the
  model that judges. All are optional, and return values are read as before.
- **Results.** `results.rows` has, per record, `item_key`, `run_index`, `trace_id`, `span_id`, `input`, `output`,
  `expected_output`, `evaluations` (name to `EvaluationResult`), `error` and `duration_ms`; `results.summary` is the
  platform's summary at finish, and `results.wait_seconds` / `results.unevaluated` describe the wait for deferred
  evaluators. A summary with pass rates is printed to stderr. Decide the exit code in CI yourself,
  for example `sys.exit(1 if bad else 0)`.
- **Errors.** Platform refusals (unknown or unsupported evaluator, no permission, missing token) and a disabled SDK raise
  `fx.ExperimentError` with `code` and `message` before the first record runs. Rate limits and transient platform
  errors are retried.

See §11 of the contract for the span attributes and the platform API.

### Experiments on a running service

Since 0.7.0, a service that is already running, online or started locally, can take part in an experiment. Whoever drives
the experiment sends three marks with each call: the experiment ID, the sample's `item_key` and the execution number
`<run_index>.<attempt>` (which repetition, and which attempt at it). The service writes them on every span of that call, so
the platform can find the run and keep it out of production views, metrics and online evaluation.

**Marks in the request headers.** The caller sends them as W3C baggage:

```
baggage: flashcat.experiment.id=12,flashcat.dataset.item_id=it_000000000001,flashcat.experiment.exec=2.1
```

Turn on `FLASHCAT_ACCEPT_EXPERIMENT` in the service and add the middleware:

```bash
export FLASHCAT_ACCEPT_EXPERIMENT=true
```

```python
from flashcat import genai

genai.init()
app.add_middleware(genai.ASGIMiddleware)            # FastAPI, Starlette. Django ASGI: application = genai.ASGIMiddleware(application)
app.wsgi_app = genai.WSGIMiddleware(app.wsgi_app)   # Flask. Django WSGI: application = genai.WSGIMiddleware(application)
```

- **The switch is off by default**, and baggage is not read while it is off. With it on, anyone who can send the header can
  mark their traffic as an experiment, and that traffic disappears from production views and metrics. Who may send marks
  is decided by the service's own authentication: **turn it on for internal entry points only**. If the same process also
  serves the public, drop the `baggage` header at the public gateway, or leave the switch off and use `experiment_mark()`
  after your own check. `genai.diagnostics()["accept_experiment"]` shows whether it is on.
- The middleware only puts the caller's `traceparent` and `baggage` into the request's context, with the global propagator.
  An application with an OpenTelemetry HTTP server instrumentation already has that and needs only the switch.
- With the middleware, spans of the request join the caller's trace, and the caller's sampling decision applies: a request
  whose `traceparent` is not sampled records no spans.
- The accepted baggage stays in the request's context, so OpenTelemetry HTTP client instrumentations, and SDKs that inject
  headers themselves, forward it to the services the request calls. The SDK's own `traceparent` header on model requests
  never carries baggage.

**Marks from somewhere else.** A chat session, a queue job or any other service that gets the marks in its own way enters
them in code. The switch does not apply:

```python
m = message.get("experiment")                       # your own field, for example {"id": "12", "item_key": "it_000000000001", "exec": "2.1"}
mark = genai.experiment_mark(m["id"], m["item_key"], m["exec"]) if m else contextlib.nullcontext()
with mark:
    answer(message["text"])
```

`experiment_mark()` keeps the current span and `session()`. It never raises: with an invalid argument it writes no marks and
logs a warning. Threads that do not get the context, in both ways, are not marked.

#### Run it with the runner

Since 0.8.0, the runner can drive such an experiment: pass `mode`, and let the task call the service with
`fx.mark_headers()`.

```python
import requests
from flashcat.genai import experiments as fx

def task(input_data, config):
    r = requests.post("http://127.0.0.1:8080/ask", json=input_data, headers=fx.mark_headers(), timeout=300)
    r.raise_for_status()                                            # raising marks the record as failed
    return r.json()["answer"]

@fx.evaluator("root_cause", data_type="categorical", revision="r1",
              labels=[{"key": "wrong", "pass": False}, {"key": "partial", "pass": False}, {"key": "correct", "pass": True}])
def root_cause(input_data, output_data, expected_output):
    return judge(output_data, expected_output)                      # "wrong", "partial" or "correct"

exp = fx.experiment("prompt-v2", task, fx.pull_dataset("order-regression", app="order-ops-agent"), evaluators=[root_cause],
                    mode="local", batch="1230-prompt-v2", declared={"prompt_version": "triage@v2"})
exp.run(jobs=4)
```

- **`mode`** says where the application runs: `"inproc"` in the task itself (the default), `"local"` as a service started for
  the experiment, `"remote"` as a service that is already online. With the last two the platform finds a record's runs by
  the marks instead of the experiment span's trace.
- **`fx.mark_headers()`** returns the `baggage` header above and a `traceparent` that puts the service's spans under the
  experiment span. Merge it with your own headers, and send it only to the service under test, never to a model provider.
- **A service that does not take the marks from the headers**, such as a chat session: `m = fx.current_mark()` has
  `m.experiment_id`, `m.item_key`, `m.exec` and `m.run_index`. Put the first three in the request that creates the session
  and call `genai.experiment_mark()` in the service.
- Both work only inside the task. In evaluators and outside a run they return `{}` and `None`. The same goes for threads the
  task starts: call them before you hand over the work.
- **The answer** the task returns is stored with the record, masked and cut like content on spans (`MaskingConfig` rules
  included). `results.rows` keeps the original.
- **Settings that are only recorded**, in every mode: `batch` names the experiments you run together, `baseline=True` marks
  the one the others are compared with, `declared` has the versions under test (`service_version`, `prompt_version`, `model`),
  which the platform checks against the runs, and `rule` is your decision rule.
- **Environment.** `FLASHCAT_ENVIRONMENT` of the script is recorded as the experiment's environment, so set it to the
  service's. The service's content follows its own `FLASHCAT_CAPTURE_CONTENT`. Try one sample first
  (`run(sample_size=1)`) and check on the experiment page that the service's spans are there.

See §11.8 and §11.9 of the contract for the exact rules.
