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
  directory at `init` when the file is under it, otherwise absolute. Turn it off with `FLASHCAT_CODE_LOCATION=false` if file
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
  not wanted. `diagnostics()["propagate_traceparent"]` lists the patched client methods (`hooks`) and the installed libraries
  that are patched when first imported (`pending`).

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
`presence_penalty`) map to their semantic convention attributes, other names become `gen_ai.request.<name>`. Values must be
numbers, strings, booleans or lists of strings. The DashScope instrumentation records the `tools` passed to `Generation.call`
the same way.

Zero-code mode (`OTEL_PYTHON_DISTRO=flashcat opentelemetry-instrument ...`) also records instrumentation load results.
If the target library is detected without its instrumentation package, the SDK adds a `problems` entry and logs a WARN line once with the install command.
`OPENAI_AGENTS_DISABLE_TRACING=1/true/yes` suppresses openai-agents framework spans while model spans continue to appear.
Diagnostics explain how to restore framework spans.
