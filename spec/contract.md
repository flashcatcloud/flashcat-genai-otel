# Flashcat GenAI OTel SDK cross-language contract

The Python, TypeScript, Go, and Java implementations must all follow this contract. If an implementation differs from this document, this document takes precedence.

Conformance test cases are in `fixtures/`. The Python implementation generates `masking.json`, the reference for masking. Go's regex engine lacks lookaround support, so Go needs equivalent patterns that produce the same test results.



## 1. Configuration

Precedence follows this order. **Explicit arguments > `FLASHCAT_*` > standard `OTEL_*` > defaults**.

| Setting | `FLASHCAT_*` | Compatible `OTEL_*` | Default | Validation |
|---|---|---|---|---|
| Application name | `FLASHCAT_SERVICE_NAME` | `OTEL_SERVICE_NAME` or `service.name` in `OTEL_RESOURCE_ATTRIBUTES` | None | An empty name or one starting with `unknown_service` disables export and adds an entry to `problems` |
| Environment | `FLASHCAT_ENVIRONMENT` | `deployment.environment.name` / `deployment.environment` | `prod` | — |
| Ingest endpoint | `FLASHCAT_ENDPOINT` | `OTEL_EXPORTER_OTLP_TRACES_ENDPOINT` or `OTEL_EXPORTER_OTLP_ENDPOINT` + `/v1/traces` | None | Must be a full `http(s)` URL with a path. The SDK does not add a port automatically |
| Metrics endpoint | `FLASHCAT_METRICS_ENDPOINT` | `OTEL_EXPORTER_OTLP_METRICS_ENDPOINT` | Replace `/v1/traces` with `/v1/metrics` | — |
| Logs endpoint (scores, §10) | `FLASHCAT_LOGS_ENDPOINT` | `OTEL_EXPORTER_OTLP_LOGS_ENDPOINT` | Replace `/v1/traces` with `/v1/logs` | — |
| Credentials | `FLASHCAT_API_KEY` (`keyID:secret`) | `Authorization` in `OTEL_EXPORTER_OTLP_(TRACES_)HEADERS` | None | A missing `:` is reported as a problem. The SDK handles Basic encoding |
| Content | `FLASHCAT_CAPTURE_CONTENT` | `OTEL_INSTRUMENTATION_GENAI_CAPTURE_MESSAGE_CONTENT` | Capture off | TypeScript, Go, and Java support only `false` / `span` (and the synonyms `off`, `no_content`, and `span_only`). Values such as `event` are reported as a problem and disable capture. Invalid environment variable values always log a problem and disable capture. The environment value `true` is treated as `span`. Only invalid explicit arguments raise an exception |
| Disable switch | `FLASHCAT_DISABLED` | `OTEL_SDK_DISABLED` | Off | When set, init only returns diagnostics |
| Flashcat host list | `FLASHCAT_KNOWN_HOSTS` | — | Ingest endpoint host | Determines whether the process is already sending data to Flashcat |
| Shutdown timeout | `FLASHCAT_SHUTDOWN_TIMEOUT` (seconds, fractional values accepted) | — | `5` | A nonnumeric value or a value ≤ 0 is reported as a problem and falls back to the default. See §9 |
| Service version | `FLASHCAT_SERVICE_VERSION` | `service.version` in `OTEL_RESOURCE_ATTRIBUTES` | None | Blank means unset. Written only when set (§2) |
| VCS revision | `FLASHCAT_VCS_REVISION` | `vcs.ref.head.revision` in `OTEL_RESOURCE_ATTRIBUTES` | None | Blank means unset. Written only when set (§2) |
| Code location | `FLASHCAT_CODE_LOCATION` | — | On | `true / false` (also `1 / 0`, `yes / no`, `on / off`). Other values are reported as a problem and fall back to the default. See §4 |
| traceparent on model requests | `FLASHCAT_PROPAGATE_TRACEPARENT` | — | On | Same values as the code location switch. See §4.4 |
| Accept experiment marks | `FLASHCAT_ACCEPT_EXPERIMENT` | — | Off | Same values as the code location switch. Environment variable only, no init argument. Python (since 0.7.0) and Go (since 0.4.0). See §11.8 |

Four settings (service version, VCS revision, code location, traceparent on model requests) are implemented in Python first (`init(service_version=, vcs_revision=, code_location=, propagate_traceparent=)`, since 0.3.0). The other languages will follow. In Python, `service.version` / `vcs.ref.head.revision` passed in `resource_attributes` count as explicit arguments.

## 2. Initialization

1. **Application code receives no exceptions.** If a step fails, the SDK records diagnostics and falls back. The only exception is an incorrect type for an explicit argument (such as passing `true` for the content capture switch), which should surface during development.
2. **Idempotent.** The second call returns the diagnostics from the first without taking any other action.
3. **Order.** Parse configuration → set the content capture switch (before loading instrumentation) → configure the provider → configure metrics → load instrumentation → register an exit flush → log a one-line diagnostics summary.
4. **Three provider scenarios** apply. The `exporter` modes are `auto / add / reuse / none`.

| Scenario | `auto` behavior |
|---|---|
| A. The process has no provider yet | Create a provider and add the Flashcat export pipeline |
| B. A provider exists and sends no data to Flashcat | Append the processor in languages that support it (Python and Go). In TypeScript and Java, fall back to `none` and include instructions in `problems` for adding the Flashcat processor to your SDK configuration |
| C. A provider exists and already sends data to Flashcat | `reuse` installs only instrumentation and session processing, with no additional exporter |

5. **Resource attributes** for scenario A are `service.name`, `deployment.environment.name`, `telemetry.distro.name=flashcat-genai-otel`, and `telemetry.distro.version=<SDK version>`. The OTel SDK's own `telemetry.sdk.language` identifies the language. When configured, scenario A also writes `service.version` and `vcs.ref.head.revision` (§1). Scenarios B and C cannot change the existing provider's resource, so the session processor writes these two keys as span attributes on every span at start instead (unless the span already has them). Python first, other languages follow.

## 3. Export

Export uses OTLP/HTTP protobuf, gzip, `Authorization: Basic base64(keyID:secret)`, a 10-second timeout, and OTel's default batching settings. Metrics are exported every 60 seconds. Once the process starts shutting down (§9), failed exports can be retried up to twice (with backoffs of 0.2 and 0.4 seconds). Retries are limited to the same retryable errors as during normal operation (network errors, 429, 502, 503, and 504). Retries stop if the remaining time cannot fit both the backoff and one request, or if `Retry-After` exceeds the remaining time. The timeout for each request is the shorter of the export timeout and the time remaining under the shutdown deadline. A counting layer wraps the exporter and tracks `ok` (span count), `http_400 / 401 / 403 / 413 / 429`, `http_5xx`, `http_<code>` for other status codes, `network`, `dropped_queue_full`, `dropped_timeout` (the number of spans dropped when the shutdown or explicit flush deadline expires, see §9), and `last_error`. The counting layer performs no retries.

## 4. Semantic spans

Spans created by the SDK use the scope name `flashcat.genai` and the SDK version as the scope version. Attributes follow the OTel GenAI semantic conventions.

| API | Span name | Kind | Attributes |
|---|---|---|---|
| agent | `invoke_agent {name}` | INTERNAL | `gen_ai.operation.name=invoke_agent`, `gen_ai.agent.name`, optional `gen_ai.agent.description` |
| tool | `execute_tool {name}` | INTERNAL | `gen_ai.operation.name=execute_tool`, `gen_ai.tool.name`, `gen_ai.tool.type=function`, optional `gen_ai.tool.description` |
| workflow | `invoke_workflow {name}` | INTERNAL | `gen_ai.operation.name=invoke_workflow`, `gen_ai.workflow.name` |
| llm | `chat {model}` | CLIENT | `gen_ai.operation.name=chat`, `gen_ai.request.model`, optional `gen_ai.provider.name` |
| embedding | `embeddings {model}` | CLIENT | `gen_ai.operation.name=embeddings`, `gen_ai.request.model`, optional `gen_ai.provider.name` |
| retrieval | `retrieval {name}` | CLIENT | `gen_ai.operation.name=retrieval`, `gen_ai.data_source.id={name}` |
| trace | `{name}` | INTERNAL | Caller-supplied attributes outside the GenAI semantic conventions |

- These attributes are set **when the span starts**. The initial backend tail-sampling filter and session processing both rely on this.
- **Content is written only when capture is enabled.** Tool writes `gen_ai.tool.call.arguments` / `gen_ai.tool.call.result`. Agent, workflow, and llm write `gen_ai.input.messages` / `gen_ai.output.messages` in the format `[{"role":"user","parts":[{"type":"text","content":"…"}]}]` (the output role is `assistant`). Retrieval writes `gen_ai.retrieval.query.text` / `gen_ai.retrieval.documents` (a JSON array). Embedding omits content, in line with upstream instrumentation, because the GenAI conventions define no embedding input content attribute. Where annotate has supplied no value, the SDK serializes the arguments together as input and uses the return value as output (a list returned by retrieval becomes the documents array). Serialization is limited to 32,768 characters (Unicode code points). Longer values are truncated and suffixed with `…[truncated]`. The SDK skips traversing object internals and falls back to the language's built-in string representation when serialization fails.
- **On error,** set the span status to ERROR, write `error.type` (the exception class name), record an exception event, and **rethrow the original exception unchanged**. Python records the event with `span.record_exception` as of 0.3.0 (earlier versions only set the status and `error.type`).
- **Code location.** When the code location switch is on (the default, §1), agent, tool, and workflow spans carry `code.function.name` (`<module>.<qualified name>`), `code.file.path`, and `code.line.number` (the first line of the function's code object, which is its first decorator line when it has decorators). They are computed once when the function is decorated and written when the span starts. The path is relative to the working directory recorded at init when the file is under it, and absolute otherwise (also when that directory is a filesystem root or cannot be read; without init, the current working directory is used). A field that cannot be determined (for example, no source file for code run with `python -c`) is omitted without an error. llm, embedding, retrieval, and trace spans carry no code location. Python first, other languages follow.
- **Length before truncation.** When the serialization limit (32,768 characters, counted in Unicode code points) truncates an input or output, the span also gets `flashcat.content.input_chars` or `flashcat.content.output_chars` (the length before truncation, in code points, the same unit as the limit) and `flashcat.content_truncated=true`. Nothing is added when nothing is truncated, and the limit and the `…[truncated]` marker are unchanged. These attributes follow the content written last: when annotate replaces a truncated value with a shorter one, they are removed. For a structured `[{role, content}]` list, the length is the sum over all messages. The retrieval documents array is truncated by dropping documents, not by this rule, and gets no length attribute. The attributes do not depend on the Flashcat export pipeline (they are present in scenario C too). The MCP instrumentation (§4.3) applies the same rule to tool arguments and results. Python first, other languages follow.
- **`error.type` for model calls.** Flashcat's own model instrumentation (such as the Go middleware and Java Responses instrumentation) writes the HTTP status code as a string (such as `429`) if the error carries one. Otherwise, it writes the exception class name. The SDK leaves values from upstream instrumentation intact. The backend exporter normalizes errors across languages (HTTP status errors normalize to the status code, see the exporter's `genai` mapping).
- **SDK failures leave application code unaffected.** If creating or ending the span fails, run the original function directly.
- **Support synchronous, asynchronous, and streaming calls (generators / iterators).** Streaming spans must end on exhaustion, early close, or an exception.
- **Retrieval documents array.** For a list or array, keep dictionary elements (maps or object literals) as-is and write other elements as `{"content": "<serialized value>"}`. Treat a non-list value as a single document. If the serialized array exceeds 32,768 characters, discard documents from the end until it fits, then append `{"content":"…[truncated]"}` so the result remains valid JSON.

### 4.1 Manual model calls vs. instrumented calls

Use llm / embedding for **uninstrumented** model clients (custom gateways, private SDKs, or direct HTTP calls). The following rules apply when they contain an instrumented inference span (where `gen_ai.operation.name` is `chat / text_completion / generate_content / embeddings`).

- In Python, the semantic API is built on util-genai. Inner instrumentation built on util-genai contributes usage, the response model, and content to the outer span without creating its own span (existing util-genai behavior). Other instrumentation sources such as OpenInference still create a span and follow the next rule.
- In all other cases (TypeScript, Go, and Java, plus Python instrumentation outside util-genai), both layers create a span and the backend counts the same call twice. When the inner span starts, if its parent is an llm / embedding span created by the semantic API in the same process, the session processor increments `semantics.nested_inference_spans`, adds a `problems` entry, and emits a WARN line (once per cause) with the message `手工 llm / embedding span 里又有被插桩的模型调用，同一次调用会重复计数：只用 llm / embedding 标没有被插桩的模型客户端，或去掉外层的手工 span` (An instrumented model call inside a manual llm / embedding span will be counted twice. Use llm / embedding only for uninstrumented model clients, or remove the outer manual span.)

### 4.2 annotate

`annotate(input, output, model, usage, finish_reasons, tags, tools, request)` adds data to the **innermost semantic API span** in the current context (agent / tool / workflow / llm / embedding / retrieval, excluding trace). With no semantic API span in the context, the call is a no-op and reports no error. It leaves spans from upstream instrumentation alone.

| Field | agent / workflow | tool | llm | embedding | retrieval |
|---|---|---|---|---|---|
| input | `gen_ai.input.messages` | `gen_ai.tool.call.arguments` | `gen_ai.input.messages` | Ignored | `gen_ai.retrieval.query.text` |
| output | `gen_ai.output.messages` | `gen_ai.tool.call.result` | `gen_ai.output.messages` | Ignored | `gen_ai.retrieval.documents` |
| model | Ignored | Ignored | `gen_ai.response.model` | `gen_ai.response.model` | Ignored |
| usage | Ignored | Ignored | `gen_ai.usage.input_tokens`, `output_tokens`, `cache_read.input_tokens`, `cache_write.input_tokens` | `gen_ai.usage.input_tokens` | Ignored |
| finish_reasons | Ignored | Ignored | `gen_ai.response.finish_reasons` (array of strings) | Ignored | Ignored |
| tags | `flashcat.tag.<k>` (all types) | Same | Same | Same | Same |
| tools | Ignored | Ignored | `gen_ai.tool.definitions` | Ignored | Ignored |
| request | Ignored | Ignored | `gen_ai.request.<name>` | Ignored | Ignored |

- Input and output follow the content capture switch. When the span ends, arguments and return values never overwrite input or output written by annotate.
- A string produces one text message (the input role is `user` and the output role is `assistant`). A `[{role, content}]` list produces one message per item, serializing any non-string `content`. Other values are serialized and treated as strings. Tool input and output and retrieval input are serialized before being written. Retrieval output follows the documents array rules above.
- Usage accepts only non-negative integers. Other values are ignored. `cache_write` corresponds to Anthropic cache creation.
- `tools` are the tool definitions sent to the model and follow the content capture switch. They are written in the same structure as the upstream OpenAI instrumentation (`[{"name", "description", "parameters", "type": "function"}]`). Accepted inputs: the OpenAI style `{"type": "function", "function": {name, description, parameters}}`, a flat `{name, description, parameters}` (or `input_schema` instead of `parameters`), `{name, type}` for non-function tools, and the language's util-genai tool definition objects. Other items are skipped. When the definitions cannot be serialized to JSON (for example a parameters schema given as a class or containing a set), they are dropped as a whole and counted in diagnostics (`semantics.annotate_dropped.tool_definitions`), so the span keeps its usage, messages, and request parameters. Python first, other languages follow.
- `request` holds request parameters and is written regardless of the content capture switch. `temperature`, `top_p`, `top_k`, `max_tokens`, `stop_sequences` (a string or a list of strings), `seed`, `frequency_penalty`, and `presence_penalty` go into the corresponding `gen_ai.request.*` attributes. Any other name is written as `gen_ai.request.<name>`, except `model`, which comes from the llm call itself. Values must be numbers, strings, booleans, or lists of strings; anything else, non-finite numbers, integers outside the 64-bit range, lists longer than 64 items, and non-numeric values for the numeric fields above are ignored. At most 32 `gen_ai.request.<name>` keys beyond the known fields are written per span, so the span's attribute limit cannot push out attributes such as `gen_ai.operation.name`. Ignored entries are counted in diagnostics (`semantics.annotate_dropped.request`). Python first, other languages follow.
- Repeated calls overwrite only the supplied fields.

### 4.3 MCP tool calls

The SDK's MCP instrumentation covers only tool calls (`tools/call`) and follows the OTel MCP semantic conventions.

| Side | Span name | Kind | Attributes |
|---|---|---|---|
| Client | `tools/call {tool name}` | CLIENT | `mcp.method.name=tools/call`, `gen_ai.operation.name=execute_tool`, `gen_ai.tool.name` |
| Server | `tools/call {tool name}` | SERVER | Same as above |

- When the content capture switch is on, write `gen_ai.tool.call.arguments` / `gen_ai.tool.call.result`, preferring structured results and otherwise joining the text blocks. Apply masking as described in §6.
- If a tool returns `isError`, write `error.type=tool_error` and set the span status to ERROR. For JSON-RPC errors, write the error code. For other exceptions, write the exception class name.
- The client writes the W3C traceparent into the request's `_meta` using only the Trace Context propagator, without baggage. The server extracts it from `_meta` and uses it as the parent span, so both sides are in the same trace. When the server gets a parent span, it sets `flashcat.genai.root=false` (the parent is the client's tool call span, see §5.1).
- For MCP SDK versions with built-in instrumentation, skip installing instrumentation and report `source=native` in diagnostics. When a built-in client span sets only `mcp.method.name`, the session processor adds `gen_ai.operation.name=execute_tool` and extracts `gen_ai.tool.name` from the span name so the call appears in AI observability.

Coverage is Python client and server (Flashcat instrumentation for mcp 1.x, built-in instrumentation in 2.x), TypeScript client (`Client.callTool` from `@modelcontextprotocol/sdk`), and Go server (middleware for `github.com/modelcontextprotocol/go-sdk`).

### 4.4 traceparent on model requests

When the switch is on (the default, §1), HTTP requests sent while an instrumented model span is active carry that span's W3C `traceparent`, so an LLM gateway that reports its own spans can join the caller's trace. Python first (since 0.3.0), other languages follow.

- "An instrumented model span is active" means the current span is recording and its `gen_ai.operation.name` is `chat`, `text_completion`, `generate_content`, or `embeddings`. Requests made anywhere else, such as inside a tool span, are left unchanged.
- Only the Trace Context propagator is used (`traceparent`, plus `tracestate` when the span has one). Baggage is never added, so session data in baggage does not travel to model providers.
- A request that already has a `traceparent` header is left unchanged.
- Python patches `httpx.Client.send`, `httpx.AsyncClient.send`, `httpx2.Client.send`, `httpx2.AsyncClient.send` (the OpenAI Python SDK 3.x sends its requests with httpx2), `requests.Session.send`, and `aiohttp.ClientSession._request`. The patches are registered as post-import hooks: a client library that is not installed is never imported, and one imported after init is still patched. The SDK's own export requests never carry the header.
- A hook that fails to install is recorded in diagnostics (§8) and does not affect the application. An error inside a hook while handling a request leaves that request unchanged and is counted in diagnostics.
- Libraries with their own OpenTelemetry instrumentation may inject `traceparent` themselves. The SDK then leaves the header alone, and this switch does not control it. Example: anthropic 1.17 and later injects the header for its own span through the global propagator (which by default also sends baggage). `ANTHROPIC_OPEN_TELEMETRY_PROPAGATION=false` stops that injection and `ANTHROPIC_OPEN_TELEMETRY=false` turns anthropic's own spans off; after either one, the SDK's hook adds the header (parented on anthropic's own span in the first case, on the upstream instrumentation's span in the second) and this switch controls it. A request carries no `traceparent` only when one of the two anthropic switches and this switch are all off.
- Inbound requests are out of scope: the SDK does not extract `traceparent` or baggage from incoming requests.

## 5. Sessions

`session(conversation_id, user_id, tags, propagate=false)` stores values under private keys in the OTel Context. **At span start**, the session processor writes them to **every new span** within the session scope.

- The attributes are `gen_ai.conversation.id` (preserve an existing value on the span), `user.id`, and `flashcat.tag.<k>`.
- Child spans also inherit these three kinds of attributes when the parent span is in the same process and carries them. This works in environments such as Java Agent, where the application and processor use different class loaders and private Context keys cannot pass between them.
- **Baggage is off by default** because it travels downstream in HTTP headers, including to model providers. Set `propagate=true` to write baggage with the keys `gen_ai.conversation.id` and `user.id`.
- The experiment marks `flashcat.experiment.id`, `flashcat.dataset.item_id` and `flashcat.experiment.exec` (§11.1) are handled in the same place, with the same inheritance from an in-process parent.
- `orphan_inference_spans` counts spans with no parent and with `gen_ai.operation.name` set to `chat / text_completion / generate_content / embeddings` at span start.

### 5.1 AI root marker

The platform's trace list is based on AI roots, following Datadog's behavior of showing a trace only after its root span arrives. The SDK marks the AI root so the server does not need to guess.

- **GenAI span.** Uses the same rule the Flashcat backend uses to decide whether a span is a GenAI span. A span qualifies if it carries one of `gen_ai.operation.name / gen_ai.request.model / gen_ai.provider.name / gen_ai.system / openinference.span.kind / llm.model_name / traceloop.span.kind / langfuse.observation.type / flashcat.span.kind / gen_ai.tool.name / gen_ai.tool.call.id / ai.operationId / llm.request.type`, has a key with one of the prefixes `gen_ai. / llm. / openinference. / traceloop. / langfuse.observation.` (except `gen_ai.conversation.id`), or has a key with the `ai.` prefix when `ai.operationId / operation.name` is present.
- **AI root.** A GenAI span with no GenAI ancestor. An agent under an ordinary span such as an HTTP span can still be an AI root. A model call with a GenAI ancestor is excluded even if an ordinary span sits between them.
- **When each span starts**, the session processor checks whether the span has a GenAI ancestor in the same process. It does when the parent is in the same process and either qualifies as a GenAI span (based on the parent's current attributes) or already has a GenAI ancestor of its own. The processor tracks only spans with a GenAI ancestor and retains the most recent 65,536.
- For instrumentation libraries that write attributes only at span end, the instrumentation scope name identifies GenAI spans. In Python, the scope starts with `openinference.instrumentation.` (OpenInference LangChain sets no attributes at span start). In Node.js, it starts with `@arizeai/openinference-instrumentation-`, which includes `@arizeai/openinference-instrumentation-openai` and `@arizeai/openinference-instrumentation-langchain`. In Java, OpenInference LangChain4j uses `com.arize.langchain4j` and names with the `com.arize.langchain4j.` prefix. Spans from these scopes qualify as GenAI spans at start. The Go semantic API, Eino callbacks, openai-go middleware, and MCP server set `gen_ai.operation.name` when they create spans, so those spans are identified by their attributes.
- GenAI spans get `flashcat.genai.root` (a boolean, with `true` indicating an AI root). The session processor sets it for spans that already qualify as GenAI at start. For spans that gain GenAI attributes after starting, the Flashcat export pipeline sets it after span end based on the final attributes. When reusing an existing exporter that bypasses the Flashcat export pipeline, only the span-start check applies.
- A span with a remote parent (in another process) is currently treated as having no GenAI ancestor. If an agent in service A calls service B, the model call in B is marked as a root. Once the parent span is stored, the platform corrects the marker based on the trace structure. Propagating GenAI ancestry across processes is future work.
- On the platform, every GenAI span with an empty `parent_span_id` is a root. For spans with a parent but no AI root marker (reported by other SDKs), the platform uses the trace structure. A span is treated as a root only if its parent is absent from storage and three minutes have passed since the span ended.

## 6. Masking and truncation

Masking and truncation apply only in Flashcat's own export pipeline, after spans end and before batching. The experiment runner applies L2 and L3 to the outputs it reports as well (§11.9).

| Layer | Rule |
|---|---|
| L1 Key name | Replace string values with `[REDACTED]` when the final segment of the attribute key (split on `.`, `_`, or `-`) matches `authorization / api_key / apikey / password / passwd / secret / client_secret / token / access_token / refresh_token / auth_token / cookie / set_cookie / private_key` (an `_` in a pattern can be replaced with `-` or omitted). Keys such as `gen_ai.usage.input_tokens` must remain unaffected |
| L2 Content | When content capture is enabled, and always on experiment spans (`flashcat.span.kind=experiment`, §11), apply the following replacements in order to the first 256 KiB of `gen_ai.input.messages / gen_ai.output.messages / gen_ai.system_instructions / gen_ai.tool.call.arguments / gen_ai.tool.call.result / gen_ai.retrieval.query.text / gen_ai.retrieval.documents`. Email addresses → `[REDACTED:email]`, national ID numbers → `[REDACTED:id_card]`, bank card numbers → `[REDACTED:bank_card]`, mobile phone numbers → `[REDACTED:phone]`. The regular expressions and their order match `DEFAULT_PATTERNS` in Python's `_processors.py` exactly |
| L3 Truncation | If a single string attribute exceeds 512 KiB in UTF-8 bytes, truncate it at a valid character boundary and set `flashcat.content_truncated=true` |

Additional custom rules can specify a name, regular expression, and replacement text. Diagnostics include the `masked_spans` and `truncated_spans` counters.

## 7. Content capture per source

| Source | Setting |
|---|---|
| Upstream OTel instrumentation | Use `OTEL_INSTRUMENTATION_GENAI_CAPTURE_MESSAGE_CONTENT`. Pass the setting directly as a constructor argument when supported. Accepted values differ by package (Python accepts `SPAN_ONLY`, JavaScript `genai-util` accepts `span_only`, and Java uses a boolean). Each language adapts the setting for each package |
| Built into the Anthropic SDK | `ANTHROPIC_OPEN_TELEMETRY_TRACES_CONTENT_MODE=content / metadata_only` (set only if the user has not set it) |
| Vercel AI SDK | Pass the input and output recording options when registering the `OpenTelemetry` integration |
| OpenInference | `OPENINFERENCE_HIDE_INPUTS / OPENINFERENCE_HIDE_OUTPUTS` (set only if the user has not set them) |
| Spring AI | Controlled by the application's own `spring.ai.*.observations.*` configuration. The SDK can only document and report this in diagnostics |

The SDK guarantees that the switch takes effect for sources it loads. For other sources it applies the switch on a best-effort basis. Diagnostics list the effective state for each source.

## 8. Diagnostics

The return value of `init()` has the same structure as `diagnostics()`, with the same field names across all four languages.

```json
{
  "sdk": {"name": "flashcat-genai-otel", "version": "0.2.1", "language": "nodejs"},
  "enabled": true,
  "service_name": "kefu-agent",
  "environment": "prod",
  "endpoint": "https://ingest.example.com/v1/traces",
  "service_version": "1.4.2",
  "vcs_revision": "9f1c2ab",
  "code_location": true,
  "propagate_traceparent": {"enabled": true, "hooks": ["httpx.Client.send", "requests.Session.send"], "pending": ["aiohttp"]},
  "accept_experiment": false,
  "problems": [],
  "notes": [],
  "provider": {"situation": "A", "exporter_mode": "add", "metrics": "add"},
  "content": {"upstream": "NO_CONTENT", "anthropic": "metadata_only"},
  "instrumentations": [
    {"lib": "openai", "source": "upstream", "status": "installed", "lib_version": "6.9.0"},
    {"lib": "anthropic", "source": "native", "status": "installed", "lib_version": "1.8.0"}
  ],
  "export": {"ok": 120, "network": 0, "dropped_queue_full": 0, "dropped_timeout": 0, "last_error": null},
  "semantics": {"orphan_inference_spans": 0, "nested_inference_spans": 0, "masked_spans": 0, "truncated_spans": 0},
  "scores": {"sent": 3, "dropped_no_subject": 0, "dropped_invalid": 0, "dropped_unavailable": 0, "source_replaced": 0,
             "metadata_dropped": 0, "pipeline": "active",
             "export": {"ok": 3, "network": 0, "dropped_queue_full": 0, "rejected_log_records": 0, "last_error": null}}
}
```

- `sdk.language` is one of `python / nodejs / go / java`.
- `service_version`, `vcs_revision`, `code_location`, and `propagate_traceparent` report the effective values of the §1 settings (Python first, other languages follow). `propagate_traceparent.hooks` lists the patched client methods, `pending` lists installed client libraries that have not been imported yet (they are patched on import), an optional `failed` maps a hook to its install error, and an optional `errors` (`count`, `last` exception type) counts errors raised inside hooks while handling requests. `semantics.annotate_dropped` counts what annotate dropped (`tool_definitions`: calls whose definitions could not be serialized; `request`: ignored request entries).
- `accept_experiment` is the effective value of `FLASHCAT_ACCEPT_EXPERIMENT` (Python and Go).
- `scores` appears only after the first `score()` call (§10). `export` there counts log records, separately from the span counts in the top-level `export`.
- `instrumentations[].source` is one of `upstream / native / openinference / flashcat`. When different sources instrument different APIs in the same library, report separate entries and distinguish them with the optional `api` field (in Java, the Java Agent instruments openai-java's `chat_completions` and `embeddings`, while the Flashcat extension instruments `responses`). The `status` values are `installed / not_present / disabled / skipped_conflict / skipped_version / instrumentation_not_installed / already_instrumented / failed`, plus `loaded_before_init` (the target library in Node.js loaded before initialization, so it could not be patched) and `not_patched` (runtime confirms the library is in use but the patch did not take effect, for example when Next.js, webpack, or esbuild bundled it in Node.js. The status changes from `installed` to `not_patched` at runtime).
- In the following cases, the application can run normally and diagnostics can look normal while model data is missing. Add a `problems` entry and log one WARN line per cause.
  - The target library is installed but its instrumentation package is missing (`instrumentation_not_installed`), such as a Node.js project using openai 7.x without the OpenInference package.
  - `not_patched`.
  - The detected model SDK or API is outside instrumentation coverage (for example, LangChain4j in Java or openai-java without the Java Agent, see each language's implementation notes).
- When the framework's own tracing switch is off, add an entry to `notes` explaining that framework spans will be missing (in Python, when `OPENAI_AGENTS_DISABLE_TRACING` is true and openai-agents instrumentation is loaded).
- Zero-code entry points (Python `opentelemetry-instrument`, Node.js `--import`, and Java Agent) must also list actual load results in `instrumentations`, which must contain at least one entry.
- Write `problems` and `notes` messages in Chinese, consistent with Python.
- Log a one-line INFO summary at init. When `debug` is enabled, log the full diagnostics.

## 9. Lifecycle

The SDK provides `flush(timeout)` and `shutdown(timeout)`. When the process exits, the SDK automatically flushes and shuts down within `shutdown_timeout` (5 seconds by default, configurable with `FLASHCAT_SHUTDOWN_TIMEOUT`). `shutdown` closes only providers created by the SDK. The private logs pipeline of `score()` (§10) is SDK-created and follows the same rules as traces: it is flushed and shut down by the same calls and deadline, and log records dropped at the deadline count toward `scores.export.dropped_timeout`.

`shutdown_timeout` is a **total deadline** shared by all steps.

1. From the start of shutdown, both traces and metrics must flush and shut down by the same deadline. When it expires, drop any remaining data (count spans in `export.dropped_timeout`) and stop waiting.
2. Once shutdown begins, retries for both traces and metrics are limited to two, with backoffs of 0.2 and 0.4 seconds and subject to the remaining time (§3). This lets the final batch reach the ingest endpoint after an isolated failure and lets the process exit on time if the endpoint is unreachable. The timeout for each request is the shorter of the export timeout and the remaining time.
3. If anything else in the process registers an exit hook for a provider the SDK created (such as the atexit hook registered by Python `opentelemetry-instrument` or the OTel Java Agent's own SDK shutdown hook), those hooks must also return by the same deadline. The SDK must take over and disable duplicate hooks, or ensure export is already closed when they start so they return immediately. If a hook cannot be controlled, document the actual upper bound and the reason in that language's implementation notes.
4. Explicit calls to `flush(timeout)` / `shutdown(timeout)` also honor the timeout supplied by the caller. A supplied timeout (the context deadline in Go) takes precedence. `FLASHCAT_SHUTDOWN_TIMEOUT` and the initialization argument apply only to automatic shutdown and calls without a timeout.

The benchmark program must exit no more than `shutdown_timeout + 1` seconds after the application finishes when the ingest endpoint refuses connections or blackholes requests (accepts connections without responding). All data must reach a healthy endpoint. All data must also arrive when the first request fails (with a 503 or a dropped connection) and the endpoint then recovers.

## 10. Scores

`score()` records an evaluation result (user feedback, a business outcome, the verdict of the customer's own evaluation tool) for a run, a span or a session. Python first (since 0.4.0); the other languages will follow. Scores can also be written without the SDK through the ingest endpoint's `POST /v1/scores`.

```python
genai.score("ticket_resolved", value=True, source="outcome")              # inside a request: the current run
genai.score("user_feedback", value=False, comment="Off topic", trace_id=saved_trace_id)  # later, from a saved trace ID
genai.score("tool_output_ok", label="irrelevant", trace_id=t, span_id=s)  # one span
genai.score("csat", value=4, session_id="order-3f9a1c2b7d")               # one session
```

`score(name, *, value=None, label=None, assessment=None, comment=None, source="feedback", author=None, trace_id=None, span_id=None, session_id=None, score_id=None, timestamp=None, metadata=None) -> bool`

**Subject**, in this order:

1. `span_id` (together with `trace_id`): the span. A `span_id` without a `trace_id` is invalid.
2. `trace_id`: the run (the whole trace).
3. A valid active span in the current context: the run of that span (its trace), **not** the span itself, so a call inside a tool function scores the whole task. Pass `span_id` to score a span.
4. `session_id`: the session.
5. None of these: return `False`, increment `scores.dropped_no_subject` and log one WARN line (once per process).

`trace_id` and `span_id` are 32 and 16 hex characters (either case, not all zeros); other values are invalid. `None` and `""` count as not given.

**Arguments.** `value` accepts `bool`, `int` and `float`; `bool` is checked first and stays a boolean, numbers are sent as doubles, and non-finite numbers are invalid. `label` and `comment` (the explanation) are strings. At least one of `value`, `label` and `comment` is required. `assessment` is `pass` or `fail`. `source` is `feedback`, `outcome` or `external`; any other value is sent as `feedback` and counted in `scores.source_replaced`. `timestamp` is a `datetime` (a naive one is local time) or Unix seconds; without it the current time is used. `metadata` is a dict that can be serialized to JSON; otherwise only the metadata is dropped and counted in `scores.metadata_dropped`. Any other invalid argument returns `False` and counts in `scores.dropped_invalid`.

**Return value.** `True` means the event is queued for export, not that the ingest endpoint accepted it. Records the endpoint rejects through OTLP `partial_success` are counted in `scores.export.rejected_log_records`. The application never gets an exception from `score()` (§2); when the SDK fails, `score()` returns `False`.

**Event.** One OTLP log record per call:

| Field | Value |
|---|---|
| `event_name`, and the attribute `event.name` | `gen_ai.evaluation.result` |
| `severity_number` | `INFO`; no body |
| `time_unix_nano` | `timestamp` |
| `trace_id`, `span_id`, `flags` | Explicit `trace_id`: that trace, `span_id` (or 0 for a run), flags SAMPLED. Active span: that span's context, including its `span_id` and trace flags. Session: empty |
| `gen_ai.evaluation.name` | `name` |
| `gen_ai.evaluation.score.value` | `value` (boolean or double), when given |
| `gen_ai.evaluation.score.label` | `label`, when given |
| `gen_ai.evaluation.explanation` | `comment`, when given |
| `gen_ai.conversation.id` | `session_id`; for a run or span without one, the conversation ID of `session()` around the call, if any |
| `flashcat.score.subject_type` | `run`, `span` or `session`, always written. The receiver cannot infer it from the trace fields, because a call inside a tool span carries that span's ID while scoring the run |
| `flashcat.score.source` | `source` (always written; `feedback` by default) |
| `flashcat.score.author`, `flashcat.score.assessment`, `flashcat.score.id` | `author`, `assessment`, `score_id`, when given |
| `flashcat.score.metadata` | `metadata` as a JSON string, when given |

Masking and truncation follow §6: L1 by key name and L3 truncation on every string attribute, and L2 on the explanation, which is content. Unlike span content, the explanation is masked whether or not content capture is on. Custom rules passed to `init(masking=...)` apply too.

**Export.** A private `LoggerProvider`, never set as the global provider so the application's own logging is untouched, with a batch processor and an OTLP/HTTP protobuf log exporter. It is created on the first `score()` call, also in scenario C (the existing exporter there sends traces, not logs). Its resource is the trace provider's resource when that is an SDK provider (so the score's application matches the spans), otherwise the scenario A resource. Endpoint (§1): `FLASHCAT_LOGS_ENDPOINT`, then `OTEL_EXPORTER_OTLP_LOGS_ENDPOINT`, then the traces endpoint with `/v1/traces` replaced by `/v1/logs`. Credentials, gzip, the timeout, bounded retries during shutdown and the counting layer are the same as for spans (§3), and export requests never carry a `traceparent`. `score()` returns `False` and counts in `scores.dropped_unavailable`, with the reason in `scores.pipeline`, when `init` was not called (`not_initialized`), the disable switch is on (`disabled`), `exporter` is `none` (also after init turned export off for a missing application name: `exporter_none`), there is no logs endpoint (`no_endpoint`) or no credentials (`no_api_key`), or shutdown has begun (`shut_down`). The settings of §1 that turn features on or off (code location, traceparent, content capture) do not affect `score()`.

**Diagnostics.** `scores` (§8): `sent`, `dropped_no_subject`, `dropped_invalid`, `dropped_unavailable`, `source_replaced`, `metadata_dropped`, `pipeline` (`active` or the reason above) and `export` (`ok` counts accepted log records, `network`, `http_<code>`, `dropped_timeout`, `rejected_log_records`, `last_error`). The field is absent until `score()` is called.

## 11. Experiments

An experiment runs the application over a platform dataset on the developer's machine (or in CI) and reports one result per sample. Python (since 0.5.0) and Go (since 0.3.0) have runners that follow the same protocol. The runner lives in a subpackage, `flashcat.genai.experiments` in Python and `github.com/flashcatcloud/flashcat-genai-otel/go/experiments` in Go, which the main package never imports; it uses only the standard library (Go also uses the OpenTelemetry modules the SDK already depends on). The application runs in the runner's process or, since Python 0.8.0 and Go 0.5.0, as a service that the task calls (§11.9). Applications in production use the main package as before; the only additions there are the handling of experiment marks at span start, L2 masking of experiment spans (§6), and the ways for a running service to receive marks (§11.8).

### 11.1 Experiment marks

The runner stores the experiment ID and the sample's `item_key` under private Context keys (in Go, a context key in an internal package of the module). Marks from outside the process (§11.8), and the task of an experiment on a running service (§11.9), add an execution number. **At span start** the session processor (§5) writes them to every new span in that scope; when the keys are absent it copies them from an in-process parent span that carries the attributes. A value already on the span is kept. The execution number belongs to its experiment ID: when the Context has an experiment ID and no execution number, the parent's execution number is not copied.

| Attribute | Where | Value |
|---|---|---|
| `flashcat.experiment.id` | The experiment span and every span started inside it | The platform's numeric experiment ID as a decimal string, such as `"12"` |
| `flashcat.dataset.item_id` | Same | The sample's `item_key` (`it_` and 12 lowercase hex digits) |
| `flashcat.experiment.exec` | Spans marked from outside the process (§11.8). With `mode` `local` or `remote` (§11.9), also the experiment span and the spans started inside the task. Never on spans of an in-process experiment or of evaluators | The execution number `<run_index>.<attempt>`: which repetition of the sample, and which attempt at that repetition (a rerun adds one). Both are decimal integers from 1, matching `^[1-9][0-9]{0,3}\.[1-9][0-9]{0,3}$`, such as `"2.1"` |
| `flashcat.span.kind` | Experiment span only | `experiment` |
| `flashcat.experiment.run_index` | Experiment span only | Which repetition of the sample, from 1 (int) |
| `flashcat.experiment.name`, `flashcat.dataset.name` | Experiment span only | Experiment name, dataset name |
| `gen_ai.input.messages`, `gen_ai.output.messages` | Experiment span only | The sample input and the task's return value, written like the input and output of the `workflow` / `agent` decorators (§4): one text message holding the JSON text of the value (strings as they are), truncated at 32768 characters with `flashcat.content.input_chars` / `output_chars` and `flashcat.content_truncated`. Written **whatever the content capture switch says**; L2 masking always applies to them (§6) |

- **One trace per record.** The experiment span is started in an empty Context (in Go, a context derived from `context.Background()` that is cancelled with the caller's `ctx`), so it has no parent even when the run starts inside a span or `session()`. Model and tool spans the task creates are its descendants and carry the two marks (experiment ID and `item_key`). With several worker threads or goroutines each record has its own Context, so marks never cross records.
- If the task raises (Go: returns an error or panics), the experiment span gets status `ERROR` and an exception event, and no output.
- Local evaluators run after the experiment span ends, still under the marks, so a model call they make is a separate trace that stays out of production views. It carries no execution number in any mode, so its cost is never counted as the tested run's. Summary evaluators run under the experiment ID alone.
- The runner's marks travel within the process only. Spans from threads the application starts without passing the Context (in Go: code that does not pass the task's `ctx` down), and spans of services the task calls, carry no marks: the runner never adds them to outgoing requests by itself, a task passes them on with the functions of §11.9. Use a non-production `FLASHCAT_ENVIRONMENT` for in-process experiments; the runner warns when the environment is `prod`.

### 11.2 Configuration

| Setting | Environment variable | Default |
|---|---|---|
| Platform address | `FLASHCAT_PLATFORM_URL` | None; required by the runner |
| Personal token | `FLASHCAT_USER_TOKEN` | None; required by the runner. The platform must have token authentication enabled |
| Token header name | `FLASHCAT_USER_TOKEN_HEADER` | `X-User-Token` |

Spans still go out with `FLASHCAT_ENDPOINT` and `FLASHCAT_API_KEY` (§1). The runner calls `init()` (Go: `flashcatgenai.Init`) itself when the program has not. Without the platform address or the token, running an experiment, pulling a dataset and creating one fail before sending any request.

### 11.3 Platform API

`POST <FLASHCAT_PLATFORM_URL>/api/n9e-plus/agentobs/<path>` with `Content-Type: application/json` and the token header. Timeout 30 seconds; 310 seconds for `experiment/evaluate` (the platform's upper limit for its evaluate timeout, 300 seconds, plus 10, so the platform always answers first and a slow evaluation is not retried). Responses are `{"dat": ..., "err": ""}`:

- A non-empty `err` (authentication, license, permission) and HTTP 4xx fail at once.
- Business errors are `dat.error = {"code", "message", "hint"}`. `too_many_requests` and `backend_error` are retried after 2, 8 and 30 seconds; network errors and HTTP 5xx are retried the same way; any other code fails at once. Errors surface with `code`, `message` and `hint`: `ExperimentError` in Python, `*experiments.Error` in Go.

| Path | Request | Response (`dat`) |
|---|---|---|
| `dataset/pull` | `{"app", "name", "version": 0, "page": 1, "limit": 500}`; `version` 0 is the latest. Later pages repeat the version the first page returned | `{"dataset": {"id", "app", "name", "unit", "version", "items", "description"}, "items": [sample], "total", "has_more"}`; a sample is `{"item_key", "input", "expected_output", "metadata", ...}` |
| `dataset/create` | `{"app", "name", "description", "unit": "run", "items": [{"input", "expected_output", "metadata"}]}` | `{"dataset": {...}, "added", "skipped_duplicate", "skipped_too_large"}`; the runner then pulls the returned version to get the item keys. On `already_exists` (typically a retried create whose first attempt went through) the runner pulls the latest version of that dataset |
| `experiment/create` | `{"app", "env", "dataset_id", "dataset_version", "name", "description", "config", "code_ref", "sdk": "python/<version>" \| "go/<version>", "runs", "items", "evaluators": [{"name", "kind": "local" \| "platform"}]}`; `"item_keys"` only when part of the dataset version runs (below); `"mode"`, `"batch"`, `"baseline"`, `"declared"` and `"rule"` only when given (§11.9), and for a local evaluator the fields it declares (§11.5) | `{"experiment": {"id", ...}, "url", "evaluators": [{"name", "kind", "evaluator_id", "version", "mode": "local" \| "sync" \| "deferred", ...}], "hints": [...]}` |
| `experiment/evaluate` | `{"experiment_id", "item_key", "run_index", "trace_id", "span_id", "evaluator", "input", "output"}`, once per `sync` platform evaluator and record. With `mode` `local` or `remote`, `"attempt": 1` takes the place of `trace_id` and `span_id` | `{"score": {"name", "evaluator_id", "version", "data_type", "value", "label", "assessment", "explanation", "status", "status_reason", "score_id"}}` |
| `experiment/record/add` | `{"experiment_id", "records": [{"item_key", "run_index", "trace_id", "span_id", "status": "ok" \| "error", "error", "duration_ms", "evaluations": [{"name", "data_type", "value", "label", "assessment", "explanation", "error"}]}]}`; `evaluations` holds local evaluators only. With `mode` `local` or `remote`, `"attempt": 1, "link": "mark", "output"` take the place of `trace_id` and `span_id` (§11.9) | `{"accepted", "duplicates", "rejected": [{"index", "code", "message"}], "scores_accepted", "scores_rejected"}`; the platform creates the deferred evaluation tasks of new records. On `batch_too_large` (with the platform's limit in `max`) the runner resends the batch in pieces of `max` records and keeps that size |
| `experiment/eval/list` | `{"experiment_id", "after_id", "limit": 500, "status": ""}`: tasks with an `id` above `after_id`, in `id` order; `status` `done` returns finished tasks only | `{"items": [{"id", "item_key", "run_index", "trace_id", "evaluator", "evaluator_id", "version", "status", "status_reason", "data_type", "value", "label", "assessment", "explanation", "score_id", "done_at"}], "counts": {"pending", "queued", "ok", "error", "skipped"}, "has_more", "server_time"}` (§11.7) |
| `experiment/finish` | `{"experiment_id", "status": "finished" \| "failed", "error", "summary_evaluations": [{"name", "value", "label", "assessment", "explanation"}]}`, plus `"wait_seconds"` and `"unevaluated"` when the experiment has deferred evaluators (§11.7) | `{"experiment": {...}, "summary": {...}}` |

`env` is the configured environment (§1), `code_ref` is `git rev-parse --short HEAD` (empty when that fails), and `items` is the number of samples that run, after `sample_size`. When that is fewer than the dataset version has, in any mode, `item_keys` lists them, so that the platform can tell which records are missing. The size of the version is `dataset.items` of `dataset/pull`, so samples that the platform left out of the pull and records that the program removed count too. A run of the whole version sends no `item_keys`. `trace_id` and `span_id` are those of the experiment span, as 32 and 16 lowercase hex digits. Recording is idempotent per experiment, `item_key` and `run_index`.

### 11.4 Run order

1. Check `FLASHCAT_PLATFORM_URL` and `FLASHCAT_USER_TOKEN`; initialize the SDK if needed. With the SDK disabled (`FLASHCAT_DISABLED` / `OTEL_SDK_DISABLED`) or no SDK tracer provider, spans would have all-zero IDs and the platform could not tell records apart, so the runner fails without creating the experiment. A missing ingest endpoint only turns export off and is allowed.
2. `experiment/create`. A refusal (unknown or unsupported evaluator, no permission) fails before the first record runs.
3. Log the returned hints and, for an in-process experiment, a warning when content capture is off (spans inside the task then have no content, and deferred evaluators cannot read tool arguments and results) or the environment is `prod`.
4. Run each sample `runs` times with `jobs` threads (Go: `WithMaxConcurrency` goroutines), each record in its own experiment span (§11.1). `duration_ms` is the task's wall time. A task error is recorded as `status = error` with `error` set to `"<type>: <message>"` in Python and the error message in Go (at most 1024 characters), and the run continues; when told to stop on errors (`raise_errors=True`, `WithAbortOnError(true)`) the run stops, the experiment is finished as `failed` and the error is returned or raised.
5. For each successful record, run the local evaluators (an exception, a returned error or a panic is recorded as an evaluator error), then handle each platform evaluator by the `mode` that `experiment/create` returned: `sync` calls `experiment/evaluate`; `deferred` makes no call and starts as `status = pending`. Evaluators are skipped (`skipped`, `task_error`) for failed records. Records go to `experiment/record/add` in batches, at least every 2 seconds. A batch has at most 20 records and a body of at most 512 KiB, because proxies in front of the platform often stop at 1 MB; a single larger record goes out alone.
6. Flush the spans, wait for deferred results (§11.7), run the summary evaluators, then `experiment/finish`. If the runner itself fails or is interrupted (Go: `ctx` is cancelled), it still finishes the experiment as `failed` before returning the error; a killed process is closed by the platform after a period without records.
7. Print a summary to stderr: per evaluator the pass rate with numerator and denominator, the average for numeric results, errors, skipped and pending results; for deferred evaluators how long the run waited and how many results were not evaluated in time; and the experiment URL.

### 11.5 Local evaluator results

Names come from the function name, or `evaluator("name")`, in Python and from `NewEvaluator(name, fn)` in Go, normalized to `^[a-z][a-z0-9_]{0,63}$` (lower case, other characters become `_`, leading non-letters and trailing underscores dropped). Names must be unique across local and platform evaluators.

| Return value (Python / Go) | `data_type` | `value` / `label` | `assessment` |
|---|---|---|---|
| `bool` | `boolean` | `value` `true` / `false` | `pass` / `fail` |
| `int` / `float` (not `bool`, finite); Go integer and float types | `numeric` | `value` | Empty |
| `str` / `string` | `categorical` | `label` | Empty |
| `dict` / `map[string]any`, or `EvaluationResult` | `numeric` with a `value` (`boolean` when the value is a `bool`), else `categorical` with a `label`, else `boolean` with only an `assessment` (`value` 1 / 0) | As given | As given: `pass`, `fail` or empty; `explanation` as given |
| `None` / `nil` or anything else | — | — | Recorded as an error, `unsupported return type` |

**Declarations** (since Python 0.8.0 and Go 0.5.0). A local evaluator can declare what its results mean, with keyword arguments of `evaluator()` in Python and `Evaluator.WithSpec(EvaluatorSpec{...})` in Go. The runner sends what was declared in the evaluator's entry of `experiment/create` and nothing for the rest. The platform checks the values and uses them to tell better from worse when it compares two experiments. A declaration does not change how return values are read.

| Field | Meaning |
|---|---|
| `data_type` | `boolean`, `numeric` or `categorical` |
| `higher_is_better` | Direction of a numeric result. Without it the platform takes the score definition of the same name, else `true` |
| `labels` | Labels of a categorical result from worst to best, `[{"key", "pass"}]`; `pass` may be left out. When a result has a declared label and no `assessment`, the platform takes it from `pass`; the runner's rows and its printed summary keep the result as returned |
| `min_delta` | Differences up to this size count as no change |
| `revision` | Version of the scoring criteria, at most 64 characters. Results of different revisions are not comparable |
| `judge_model` | The model that judges, at most 128 characters |

### 11.6 Go runner

```go
ds, err := experiments.PullDataset(ctx, "order-regression")          // WithVersion(3), WithApp("order-ops-agent")
ds, err = experiments.CreateDataset(ctx, "name", []experiments.Record{{Input: map[string]any{"question": "…"}, ExpectedOutput: "…"}},
    experiments.WithUnit("run"), experiments.WithDescription(""))
ds, err = experiments.CreateDatasetFromCSV(ctx, "name", "cases.csv", experiments.CSVColumns{Input: []string{"question"}, ExpectedOutput: []string{"answer"}})

task := func(ctx context.Context, input any, config map[string]any) (any, error) { return myAgent(ctx, input) }
exact := experiments.NewEvaluator("exact_match", func(ctx context.Context, input, output, expected any) (any, error) {
    return reflect.DeepEqual(output, expected), nil
})
exp, err := experiments.New("retry-fix", task, ds,
    experiments.WithEvaluators(exact, experiments.RemoteEvaluator("answer_relevance"), experiments.RemoteEvaluator("tool_selection")),
    experiments.WithSummaryEvaluators(experiments.NewSummaryEvaluator("overall", func(ctx context.Context, rows []experiments.Row) (any, error) { return 0.8, nil })),
    experiments.WithConfig(map[string]any{"prompt": "v2"}), experiments.WithDescription(""))
results, err := exp.Run(ctx, experiments.WithMaxConcurrency(4), experiments.WithRuns(1), experiments.WithAbortOnError(false),
    experiments.WithSampleSize(0), experiments.WithWaitTimeout(120*time.Second))
fmt.Println(exp.URL())
```

| Object | Fields |
|---|---|
| `Dataset` | `ID int64`, `App`, `Name`, `Unit string`, `Version int`, `Records []Record`, `Description`, `Total int` (samples in this version on the platform; 0 when unknown) |
| `Record` | `ItemKey string`, `Input any`, `ExpectedOutput any` (`nil` when absent), `Metadata map[string]any` |
| `EvaluationResult` | `Assessment` (`pass` / `fail` / empty), `Value *float64` (1 / 0 for booleans), `Label`, `Explanation`, `Error`, `DataType`, `Status` (`ok` / `skipped` / `error` / `pending`), `StatusReason` |
| `Results` | `ExperimentID int64`, `URL`, `Rows []Row`, `Summary map[string]any` (from `finish`), `SummaryEvaluations map[string]EvaluationResult`, `WaitSeconds float64`, `Unevaluated int` |
| `Row` | `ItemKey`, `RunIndex int`, `TraceID`, `SpanID`, `Input`, `Output`, `ExpectedOutput any`, `Evaluations map[string]EvaluationResult`, `Error string`, `DurationMs int64` |
| `*Error` | `Code`, `Message`, `Hint string`, `Details map[string]any`; returned for platform refusals and for runner errors (`missing_config`, `sdk_disabled`, `no_tracing`, `empty_dataset`, `bad_response`, `network_error`, `http_<status>`); read it with `errors.As` |

- For an experiment on a running service (§11.9): `WithMode(ModeInproc | ModeLocal | ModeRemote)`, `WithBatch(name)`, `WithBaseline(true)`, `WithDeclared(Declared{ServiceVersion, PromptVersion, Model})` and `WithRule(text)` for `New`; `MarkFromContext(ctx) (Mark, bool)` and `InjectHeaders(ctx, http.Header)` for the task. `Mark` is `{ExperimentID, ItemKey, Exec string; RunIndex int}`.
- `NewEvaluator(name, fn).WithSpec(EvaluatorSpec{DataType, HigherIsBetter *bool, Labels []Label, MinDelta, Revision, JudgeModel})` declares a local evaluator (§11.5); `Label` is `{Key string; Pass *bool}`, and `Bool(b)` returns the pointers. `New` returns an error for a `RemoteEvaluator` with a spec.
- The options are shared by the five functions; each reads the ones that apply to it. `WithMaxConcurrency`, `WithRuns`, `WithAbortOnError`, `WithSampleSize` (0 runs every sample) and `WithWaitTimeout` match Python's `jobs`, `runs`, `raise_errors`, `sample_size` and `wait_timeout`.
- The task signature is `func(ctx context.Context, input any, config map[string]any) (any, error)`; a returned error or a panic marks the record as failed. Local evaluators are `func(ctx, input, output, expected any) (any, error)`, summary evaluators `func(ctx, rows []Row) (any, error)`.
- `Input` and `ExpectedOutput` hold decoded JSON (strings, `float64`, `bool`, `[]any`, `map[string]any`).
- With `WithAbortOnError(true)`, `Run` returns the results so far together with the error.

### 11.7 Deferred evaluators

A platform evaluator that reads more of the run than the input, output and expected output (tool calls, tool definitions, retrieved context, run columns) is evaluated by the platform after the run is stored; `experiment/create` returns it with `mode = deferred`. Span-level and session-level evaluators are refused at create.

1. The runner never calls `experiment/evaluate` for it; the result starts as `status = pending`.
2. `experiment/record/add` is unchanged; the platform creates one task per new record (`status = ok`) and deferred evaluator.
3. After the last record and the span flush, the runner polls `experiment/eval/list` every 2 seconds (`has_more` pages are read at once) and merges finished tasks (`ok`, `error`, `skipped`) into the rows. Tasks finish out of `id` order, so each poll starts from just after the last `id` below which every task is finished (requesting all statuses), not after the last `id` returned. Waiting stops when every result arrived, when `counts.pending + counts.queued` is 0, or after `wait_timeout` (120 seconds by default; 0 does not wait). Results still missing are `status = pending`, `status_reason = wait_timeout`: not evaluated in time, not a failure. The call does not keep the experiment alive on the platform, and a failed poll is not retried by the client: the next poll tries again.
4. A platform without `experiment/eval/list` (HTTP 404 or an `err`) gets one warning; the runner stops waiting and the results stay pending.
5. `experiment/finish` carries `"wait_seconds"` (how long the runner waited, a float) and `"unevaluated"` (results still missing). The platform keeps evaluating the remaining tasks and the experiment page fills them in.
6. Records whose task failed have no tasks; their deferred evaluators are `skipped` with `task_error` and are not counted in `unevaluated`.

### 11.8 Marks from outside the process

When the tested application is a running service, its spans join the experiment through three marks: the experiment ID, the `item_key` and the execution number (§11.1). Python since 0.7.0 and Go since 0.4.0; TypeScript and Java do not have this yet. A service gets the marks in one of two ways.

**From the request headers.** The caller sends them as W3C baggage, with the attribute names as keys:

```
baggage: flashcat.experiment.id=12,flashcat.dataset.item_id=it_000000000001,flashcat.experiment.exec=2.1
```

1. The baggage has to be in the Context the spans start from. An OpenTelemetry HTTP server instrumentation does that. Without one, use the SDK's middleware: `genai.WSGIMiddleware(app)` and `genai.ASGIMiddleware(app)` in Python (ASGI covers HTTP and WebSocket), `flashcatgenai.HTTPMiddleware(next)` for `net/http` in Go.
   - The middleware runs the request with the `traceparent` and `baggage` headers extracted by the global propagator into its Context, and for WSGI also while the server iterates over the response. In Go, W3C Trace Context and Baggage are used when the process has set no propagator. It creates no span and writes no attributes, and requests without these headers pass through unchanged.
   - When a span is already active, it stays the parent and only the baggage is added.
   - The caller's sampling decision applies, as with any continued trace: with the default sampler, a request whose `traceparent` is not sampled records no spans.
2. With `FLASHCAT_ACCEPT_EXPERIMENT` on (§1, **off by default**), the session processor writes the marks at span start when neither the Context keys of §11.1, the in-process parent nor the span itself carries an experiment ID or `item_key`. The experiment ID and the `item_key` are written only when both are present and well formed (a positive decimal integer of at most 19 digits; at most 64 letters, digits, `_` or `-`). A malformed execution number is dropped and the other two are kept. With the switch off, baggage is never read.

The switch is off by default because anyone who can set the header can take their traffic out of production views, metrics and online evaluation. Who may send marks is decided by the service's own authentication; turn it on for internal entry points only.

**By an explicit call.** Services that get the marks in their own way, such as a chat session or a queue job, enter them in code. The switch does not apply.

- Python: `with genai.experiment_mark(experiment_id, item_key, exec):` (`experiment_id` may be an `int`). Go: `ctx = flashcatgenai.WithExperimentMark(ctx, experimentID, itemKey, exec)`.
- Unlike the runner's scope, the call keeps the surrounding Context: the current span stays the parent and `session()` still applies. The marks take precedence over marks around the call and in baggage.
- All three arguments are required and checked with the formats above. With an invalid argument nothing changes and a warning is logged, once per argument per process; nothing is raised.

### 11.9 Experiments on a running service

Since Python 0.8.0 and Go 0.5.0 the runner can test an application that runs in another process: a service started for the experiment, or one that is already online. The task calls the service and hands it the marks; the service writes them on its spans (§11.8), and the platform finds the record's runs by them.

**Settings of the experiment**, given to `experiment()` / `New` and sent with `experiment/create` only when given. Without them nothing changes: requests and spans are those of an in-process experiment.

| Field | Python | Go | Meaning |
|---|---|---|---|
| `mode` | `mode="local"` | `WithMode(ModeLocal)` | Where the application runs: `inproc` in the task itself (the default), `local` as a service started for the experiment, `remote` as a service that is already online. Other values are refused before any request |
| `batch` | `batch="…"` | `WithBatch` | Names the experiments run together to be compared |
| `baseline` | `baseline=True` | `WithBaseline(true)` | The experiment the others of its batch are compared with. Needs `batch`; the platform refuses a second one (`baseline_conflict`) |
| `declared` | `declared={"prompt_version": "…"}` | `WithDeclared(Declared{...})` | Versions under test: `service_version`, `prompt_version`, `model`. The platform checks the ones given against the runs |
| `rule` | `rule="…"` | `WithRule` | The decision rule, written before the results are known |

**What `mode` `local` and `remote` change:**

1. The experiment span also carries the execution number, `<run_index>.1`, and so do spans the task starts in this process. The attempt is always 1: voiding a record and running it again happens outside the runner.
2. Records go to `experiment/record/add` with `"attempt": 1, "link": "mark"` and without `trace_id` and `span_id`; `experiment/evaluate` gets `"attempt": 1` instead of the two IDs (§11.3). Rows keep the experiment span's `trace_id` and `span_id`.
3. Each record has `output`, the task's return value (`null` when the task failed). It is the text that the experiment span records (§11.1), cut at the same 32768 characters and masked with the same rules (§6, L2 and L3, including custom ones). It is sent as a JSON value when the task returned something other than a string and the text is still valid JSON after that, else as a string; a cut text ends with `…[truncated]`. The platform's size limit (`max_item_bytes`, 256 KiB by default) is above what this can produce with the built-in rules. When a platform with a lower limit rejects a record with `output_too_large`, the runner sends that record again with half of the text, until it fits. Rows keep the value as returned.
4. The warnings about content capture and the `prod` environment are not logged: they are about the application's own spans. The service has its own `FLASHCAT_CAPTURE_CONTENT`. The runner's `FLASHCAT_ENVIRONMENT` is recorded as the experiment's environment, so set it to the service's.

The run order, deferred evaluators and local evaluators are the same in every mode.

**The marks in the task.** Both functions work in every mode, only while the task runs and in its Context. Everywhere else (evaluators, threads without the Context, code outside a run) they give nothing.

| Python | Go | Result |
|---|---|---|
| `current_mark()` | `MarkFromContext(ctx)` | The experiment ID (a decimal string), `item_key`, execution number and `run_index` (int); `None` in Python, `false` in Go when there is none |
| `mark_headers()` | `InjectHeaders(ctx, header)` | The two request headers below: a new dict (empty when there is no mark) in Python, set on `header` in Go |

```
baggage: flashcat.experiment.id=12,flashcat.dataset.item_id=it_000000000001,flashcat.experiment.exec=2.1
traceparent: 00-<trace ID of the experiment span>-<span ID of the experiment span>-<flags>
```

- The baggage value is the one of §11.8, in this order, with percent-encoded values. `InjectHeaders` keeps other baggage members already in `header`; `mark_headers()` returns the marks alone. Both write W3C headers whatever the global propagator is.
- `traceparent` names the experiment span even when another span is current, so a service that continues the trace (§11.8) puts its spans under the experiment span. A service that does not, such as one that answers in a background job, is found by the marks alone and the record has several runs.
- An instrumented HTTP client that injects the current Context replaces `traceparent` with its own span, which is in the same trace, and leaves `baggage` alone unless the Context has baggage of its own (such as `session(propagate=True)`): then it overwrites the marks. Do not open such a session around the call.
- Send the headers only to the service under test, never to a model provider.

Not in this version: rerunning voided records from the runner, replaying recorded tool results, and span-level or session-level platform evaluators in experiments.
