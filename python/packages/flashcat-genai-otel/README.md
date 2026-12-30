# flashcat-genai-otel

The Flashcat GenAI OTel SDK for AI agent observability integrates with OpenTelemetry GenAI instrumentation in one line.

For PyPI releases, choose the extra that matches your application. This example instruments OpenAI. For wheel downloads and offline installs, see the [GitHub Releases installation guide](https://github.com/flashcatcloud/flashcat-genai-otel/blob/main/RELEASING.md#install-from-github-releases).

```bash
pip install 'flashcat-genai-otel[openai]'
export OTEL_SERVICE_NAME=kefu-agent
export FLASHCAT_ENDPOINT=https://ingest.example.com/v1/traces   # full URL including /v1/traces
export FLASHCAT_API_KEY=keyID:secret                              # the SDK handles Basic encoding
```

```python
# Place this before importing model SDKs or frameworks
from flashcat import genai

diagnostics = genai.init(capture_content=False)   # Content capture is off by default. Use "span" to enable it

@genai.agent("kefu")
def answer(question): ...

@genai.tool("search_kb")
def search_kb(query): ...

with genai.session(conversation_id="c-123", user_id="u-9"):
    answer("Where is my order?")

genai.flush()  # Before exiting a short script
```

Use `llm` / `embedding` / `retrieval` to instrument model clients without instrumentation (custom gateways, private SDKs, or direct HTTP calls) and retrieval.
Use `annotate` to add token usage, the response model, and messages.

```python
@genai.llm("qwen-max", provider="dashscope")           # chat qwen-max
def ask(messages):
    resp = gateway.post("/chat", json={"messages": messages})
    genai.annotate(
        input=messages,                                  # [{"role": ..., "content": ...}] or a string
        output=resp["text"],
        model=resp["model"],
        usage={"input_tokens": resp["usage"]["in"], "output_tokens": resp["usage"]["out"]},
        finish_reasons=["stop"],
    )
    return resp

@genai.retrieval("kb-orders")                             # retrieval kb-orders. The return value is used as documents
def search(query): ...

@genai.embedding("text-embedding-v3", provider="dashscope")   # embeddings … without input content
def embed(texts): ...
```

- `annotate` applies only to the innermost `agent / tool / workflow / llm / embedding / retrieval` span in the current context.
  If none of these spans is active, the call has no effect. Input and output follow the content capture switch. At span end, arguments and return values only fill fields left unset by annotate.
  The usage keys are `input_tokens`, `output_tokens`, `cache_read_input_tokens`, and `cache_write_input_tokens`.
- If `llm` calls an instrumented model SDK such as openai, the inner call contributes its usage to the `llm` span without creating a separate span.
  Other instrumentation sources such as OpenInference create both spans, so the call is counted twice. Diagnostics add a `problems` entry and increment `nested_inference_spans`.

| Current setup | `exporter` | Behavior |
|---|---|---|
| No TracerProvider | `auto` → add | Create a provider and export to Flashcat |
| Another OTel provider is already present | `auto` → add | Reuse the provider and add the Flashcat export pipeline |
| Already connected to Flashcat APM | `reuse` | Send data through the existing exporter |

Parameters take precedence in this order. Explicit arguments > `FLASHCAT_*` > `OTEL_*` > defaults. `genai.diagnostics()` returns JSON with a stable structure,
including the load result for each instrumentation (installed / skipped_conflict / skipped_version / not_present) and export counters (401 / 413 / 5xx).
Root spans are explicit. Mark entry points with `@genai.agent` / `@genai.workflow` / `genai.trace()`.

At exit, traces and metrics share a 5-second deadline; after shutdown begins, a failed export is retried at most twice within the remaining time (contract §9). Set
`FLASHCAT_SHUTDOWN_TIMEOUT=2.5` to change the timeout in seconds, or pass it explicitly in `init(shutdown_timeout_s=2.5)`.
`genai.flush(timeout_s=2)` and `genai.shutdown(timeout_s=2)` also honor the total timeout passed to them. Shutdown closes only providers created by the SDK.
Spans dropped on timeout count toward `export.dropped_timeout`, and metric batches count toward `export.metrics_dropped_timeout`.

The instrumentation catalog (install with `pip install 'flashcat-genai-otel[<name>]'`, or use `[all]` for all entries) contains `openai`, `anthropic`, `langchain`, `openai-agents`,
`llama-index`, `google-genai`, `bedrock` (upstream OTel), `dashscope`, `mcp` (Flashcat. mcp 2.x comes with instrumentation, so this instrumentation is skipped), and
`crewai` (OpenInference, which emits only Crew / Task / Agent / Tool spans. Model SDK instrumentation records model calls).

## Scores

`genai.score()` records an evaluation result, such as user feedback, a business outcome or the verdict of your own
evaluation tool, for a run, a span or a session. It sends one OTLP log event (`gen_ai.evaluation.result`) through a
private logs pipeline; the application's own logging setup is not touched.

```python
# Inside the request: scores the current run (the whole trace, also when called inside a tool function)
genai.score("ticket_resolved", value=True, source="outcome")

# Later, for example when the user clicks thumbs-down: keep the trace ID of the run and pass it explicitly
from opentelemetry import trace
saved_trace_id = format(trace.get_current_span().get_span_context().trace_id, "032x")   # inside the run
genai.score("user_feedback", value=False, comment="Off topic", trace_id=saved_trace_id)  # afterwards

# One span, or a whole session
genai.score("tool_output_ok", label="irrelevant", trace_id=saved_trace_id, span_id=saved_span_id)
genai.score("csat", value=4, session_id="order-3f9a1c2b7d")
```

- `value` is a `bool`, `int` or `float`; `label` is a stable key such as `irrelevant`; `comment` is the explanation
  (masked like content: phone numbers, email addresses, ID and bank card numbers). `source` is `feedback` (default),
  `outcome` or `external`. Optional: `assessment` (`pass` / `fail`), `author`, `score_id` (writing the same `score_id`
  again updates the score), `timestamp` (`datetime` or Unix seconds) and `metadata` (a JSON-serializable dict).
- The subject is the span (`span_id` with `trace_id`), else the run (`trace_id`), else the run of the active span,
  else the session (`session_id`). Without any of them the call returns `False` and logs one warning.
- `score()` returns `True` once the event is queued; it never raises. It returns `False` before `init`, with
  `exporter="none"` or `FLASHCAT_DISABLED`, or without an endpoint or API key. Counters are in
  `genai.diagnostics()["scores"]` (the field appears after the first call), including records the endpoint rejected
  (`export.rejected_log_records`).
- Endpoint: `FLASHCAT_LOGS_ENDPOINT`, else `OTEL_EXPORTER_OTLP_LOGS_ENDPOINT`, else `FLASHCAT_ENDPOINT` with `/v1/traces`
  replaced by `/v1/logs`. The API key, gzip, timeouts and the exit deadline are the same as for traces; `genai.flush()`
  and `genai.shutdown()` include scores.
- Without the SDK (other languages, a ticket system, a batch job), post JSON to `/v1/scores` on the same ingest
  endpoint with the same Basic credentials, for example
  `{"trace_id": "...", "app": "order-ops-agent", "name": "ticket_resolved", "value": true, "source": "outcome"}`.

## Experiments

Since 0.5.0, `from flashcat.genai import experiments as fx` runs your application over a dataset kept on the Flashcat
platform and reports the results: `fx.pull_dataset(...)`, `fx.experiment(name=..., task=..., dataset=..., evaluators=[...]).run(jobs=4)`.
It needs `FLASHCAT_PLATFORM_URL` and a personal token in `FLASHCAT_USER_TOKEN`. The runner is a standard-library-only
subpackage that the main package never imports. Since 0.6.0, platform evaluators that read the run's steps are
evaluated by the platform after the run is stored, and `run()` waits for them up to `wait_timeout` (120 seconds by
default). See the "Experiments" section of the repository's `python/README.md` and §11 of the contract.

Since 0.7.0, a running service can take part in an experiment. Its caller sends the experiment ID, the sample's `item_key`
and the execution number in the `baggage` request header, and the service writes them on every span of the request:

```python
# FLASHCAT_ACCEPT_EXPERIMENT=true in the environment
app.add_middleware(genai.ASGIMiddleware)            # FastAPI, Starlette
app.wsgi_app = genai.WSGIMiddleware(app.wsgi_app)   # Flask
```

`FLASHCAT_ACCEPT_EXPERIMENT` is off by default. With it on, anyone who can send the header can take their traffic out of
production views and metrics. Who may do so is decided by the service's own authentication, so turn it on for internal
entry points only. Services that get the marks in another way, such as a chat session, call
`with genai.experiment_mark("12", "it_000000000001", "2.1"):` around the work; the switch does not apply. See "Experiments on
a running service" in `python/README.md`.

Since 0.8.0, the runner can drive such an experiment: `fx.experiment(..., mode="local")` (or `"remote"`), with a task that
sends the marks to the service:

```python
def task(input_data, config):
    return requests.post(url, json=input_data, headers=fx.mark_headers(), timeout=300).json()["answer"]
```

`fx.current_mark()` gives the marks themselves. Local evaluators can declare their type, direction, labels, smallest
meaningful difference, revision and judge model with `@fx.evaluator("name", data_type=..., ...)`.

## Versions, code location, truncation and model request headers

| Setting | `init` argument | Environment variable | Compatible | Default |
|---|---|---|---|---|
| Service version | `service_version` | `FLASHCAT_SERVICE_VERSION` | `service.version` in `OTEL_RESOURCE_ATTRIBUTES` | none |
| VCS revision (commit) | `vcs_revision` | `FLASHCAT_VCS_REVISION` | `vcs.ref.head.revision` in `OTEL_RESOURCE_ATTRIBUTES` | none |
| Code location | `code_location` | `FLASHCAT_CODE_LOCATION` | — | on |
| `traceparent` on model requests | `propagate_traceparent` | `FLASHCAT_PROPAGATE_TRACEPARENT` | — | on |

- **Service version and VCS revision** are written only when set. When the SDK creates the provider they go on the resource
  (`service.version`, `vcs.ref.head.revision`). When the process already has a provider, its resource cannot change, so the
  session processor writes them as attributes on every span. Use them to compare behavior across releases.
- **Code location.** `@genai.agent`, `@genai.tool` and `@genai.workflow` spans carry `code.function.name` (`module.QualifiedName`),
  `code.file.path` and `code.line.number`. They are computed once at decoration time. The path is relative to the working
  directory at `init` when the file is under it, otherwise absolute (also when that directory is `/` or no longer exists). Turn it off with `FLASHCAT_CODE_LOCATION=false` if file
  paths should not leave the process.
- **Length before truncation.** Arguments and return values are serialized up to 32,768 characters and then end with `…[truncated]`.
  When that happens the span also gets `flashcat.content.input_chars` / `flashcat.content.output_chars` (the length before
  truncation, in characters) and `flashcat.content_truncated=true`, so the backend can tell how large the value really was.
  The MCP instrumentation does the same for tool arguments and results.
- **Exceptions.** When a decorated function raises, its span gets an `exception` event (`span.record_exception`) besides the
  ERROR status and `error.type`; the original exception is re-raised unchanged.
- **`traceparent` on model requests.** While an instrumented model span is active (`chat`, `text_completion`, `generate_content`
  or `embeddings`), HTTP requests sent with httpx, httpx2 (used by the OpenAI SDK 3.x), requests or aiohttp get that span's
  W3C `traceparent` header, so an LLM gateway that reports its own spans lands in the same trace. Only Trace Context is sent,
  never baggage; requests that already have a `traceparent` are left alone; requests outside model spans are untouched.
  Model providers receive one extra header that identifies the trace; set `FLASHCAT_PROPAGATE_TRACEPARENT=false` if that is
  not wanted. The switch only covers the header the SDK adds: libraries that inject `traceparent` themselves are not
  affected. anthropic 1.17 and later does this for its own span, through the global propagator (which by default also
  sends baggage). `ANTHROPIC_OPEN_TELEMETRY_PROPAGATION=false` stops anthropic's injection and `ANTHROPIC_OPEN_TELEMETRY=false`
  turns anthropic's own spans off; after either one the SDK's hook adds the header and this switch controls it. To send no
  `traceparent` to Anthropic, set one of the two anthropic variables and `FLASHCAT_PROPAGATE_TRACEPARENT=false`. `diagnostics()["propagate_traceparent"]`
  lists the patched client methods (`hooks`), the installed libraries that are patched when first imported (`pending`)
  and, if any, errors raised inside the hooks (`errors`).

`annotate` also accepts `tools` and `request` on `llm` spans:

```python
@genai.llm("qwen-max", provider="dashscope")
def ask(messages, tools):
    genai.annotate(
        tools=tools,                                   # OpenAI-style list -> gen_ai.tool.definitions (content capture only)
        request={"temperature": 0.2, "max_tokens": 512, "reasoning_effort": "low"},  # -> gen_ai.request.*
    )
    ...
```

Known request fields (`temperature`, `top_p`, `top_k`, `max_tokens`, `stop_sequences`, `seed`, `frequency_penalty`,
`presence_penalty`) map to their semantic convention attributes, other names become `gen_ai.request.<name>` (at most 32 of
them per span). Values must be numbers, strings, booleans or lists of at most 64 strings; other entries are ignored. Tool
definitions that cannot be serialized to JSON (for example a Pydantic class as `parameters`) are left out so the span keeps
its usage and messages. Both are counted in `diagnostics()["semantics"]["annotate_dropped"]`. The DashScope instrumentation
records the `tools` passed to `Generation.call` the same way.

### What upstream instrumentation records (checked 2026-11-29)

One call per library with a system prompt, one function tool and request parameters, sent to a local fake model service
through `genai.init(capture_content="span")`. "Request parameters" are the `gen_ai.request.*` attributes besides the model.
Setting `OTEL_SEMCONV_STABILITY_OPT_IN=gen_ai_latest_experimental` changed nothing in these checks.

| Library (versions checked) | Model span from | Request parameters | Tool definitions | System prompt | `traceparent` | Notes |
|---|---|---|---|---|---|---|
| Anthropic (anthropic 1.17.0, `opentelemetry-instrumentation-genai-anthropic` 1.3b0) | upstream, `chat {model}` | `max_tokens`, `temperature`, `top_p`, `top_k`, `stop_sequences` | yes | `gen_ai.system_instructions` | yes, injected by the anthropic SDK itself for its own span (see the notes); `FLASHCAT_PROPAGATE_TRACEPARENT` does not control it | anthropic 1.17 also emits its own span (`anthropic.messages.create`, scope `com.anthropic.sdk.python`) as a child of the upstream span, with the same response ID and usage but no tool definitions or content: the call appears twice at span level. Its `traceparent` comes from `ANTHROPIC_OPEN_TELEMETRY_PROPAGATION` (default on). With that set to `false`, the SDK's hook adds the header, parented on anthropic's own span; with `ANTHROPIC_OPEN_TELEMETRY=false` only the upstream span remains and the SDK's hook adds the header for it. In both cases `FLASHCAT_PROPAGATE_TRACEPARENT=false` then removes it. anthropic 1.17 no longer takes `temperature` / `top_p` / `top_k` as arguments (sent through `extra_body` here) |
| LangChain (langchain 1.5.2, langchain-core / langchain-openai 1.8.5, `opentelemetry-instrumentation-genai-langchain` 1.3b0) | LangChain instrumentation, one `chat {model}` span (the inner OpenAI call adds no second span) | `temperature`, `top_p`, `max_tokens` | yes | `role=system` message in `gen_ai.input.messages` | yes | The instrumentation needs the `langchain` package (>= 0.3.22, < 2); with only langchain-core installed it is skipped (`skipped_version`) |
| OpenAI Agents (openai-agents 0.26.0, `opentelemetry-instrumentation-genai-openai-agents` 1.3b0) | OpenAI instrumentation: install the `openai` extra too (`[openai-agents]` alone has no model span) | `temperature`, `top_p`, `max_tokens` | yes | Responses API (default): `gen_ai.system_instructions`; Chat Completions API: `role=system` message | yes | The agents instrumentation's own `invoke_workflow` / `invoke_agent` spans carry no request parameters or tool definitions |
| LlamaIndex (llama-index-core 0.14.26, llama-index-llms-openai 0.9.0, `opentelemetry-instrumentation-genai-llama-index` 1.3b0) | OpenAI instrumentation: install the `openai` extra too (`OpenAI.chat_with_tools`; the LlamaIndex instrumentation added no span for this direct call) | `temperature`, `max_tokens` | yes (LlamaIndex puts the function signature in the description) | `role=system` message | yes | |
| Google GenAI (google-genai 2.34.0, `opentelemetry-instrumentation-google-genai` 1.3b0) | upstream, `generate_content {model}` | `temperature`, `top_p`, `top_k` (as a float), `max_tokens`, `stop_sequences` | yes | `gen_ai.system_instructions` | yes | google-genai 3.x is outside the instrumentation's range (< 3): `skipped_version`, no spans |
| Bedrock (boto3 1.44.13, `opentelemetry-instrumentation-genai-bedrock` 1.3b0, Converse API) | upstream, `chat {model}` | `temperature`, `top_p`, `max_tokens`, `stop_sequences` | yes | `gen_ai.system_instructions` | **no** | botocore sends requests with urllib3, which the `traceparent` hooks do not cover |
| CrewAI (crewai 1.15.45, `openinference-instrumentation-crewai` 1.1.27) | OpenAI instrumentation: install the `openai` extra too (crewai calls the OpenAI SDK; `[crewai]` alone has no model span) | `temperature`, `max_tokens` | yes, on the OpenAI span | `role=system` message | yes | The OpenInference spans (`Crew_<id>.kickoff`, `<role>._execute_core`) carry neither `llm.invocation_parameters` nor `llm.tools` |

Zero-code mode (`OTEL_PYTHON_DISTRO=flashcat opentelemetry-instrument ...`) also records instrumentation load results.
If the target library is detected without its instrumentation package, the SDK adds a `problems` entry and logs a WARN line once with the install command.
`OPENAI_AGENTS_DISABLE_TRACING=1/true/yes` suppresses openai-agents framework spans while model spans continue to appear.
Diagnostics explain how to restore framework spans.
