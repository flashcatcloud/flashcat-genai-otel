# flashcat-genai-otel (Go)

The Go version of the Flashcat GenAI OTel SDK provides observability for AI agents. It supports one-line initialization, export to Flashcat, business semantics (agents, tools, workflows, and sessions), masking and truncation, and diagnostics.
Model call spans come from instrumentation submodules (`openai-go` middleware and Eino callbacks) or from instrumentation built into the model SDK (Anthropic Go SDK).

Requires Go ≥ 1.25.0. Both the core and instrumentation modules depend on OTel Go v1.46.0, whose `go.mod` requires `go 1.25.0`. Projects using Go 1.24 must upgrade their toolchain even if they use an older version of Eino.

| Module | Purpose |
|---|---|
| `github.com/flashcatcloud/flashcat-genai-otel/go` | Core module with `flashcatgenai.Init`, the semantic API, sessions, masking, and diagnostics. Its subpackage `experiments` is the experiment runner (see [Experiments](#experiments)) |
| `github.com/flashcatcloud/flashcat-genai-otel/go/instrumentation/openai` | Middleware for `github.com/openai/openai-go/v3` (also works with OpenAI-compatible APIs such as DeepSeek and Qwen) |
| `github.com/flashcatcloud/flashcat-genai-otel/go/instrumentation/eino` | Callbacks for CloudWeGo Eino |
| `github.com/flashcatcloud/flashcat-genai-otel/go/instrumentation/mcp` | Server middleware for the MCP Go SDK (`github.com/modelcontextprotocol/go-sdk`) |

## Installation

```bash
go get github.com/flashcatcloud/flashcat-genai-otel/go@v0.5.0
go get github.com/flashcatcloud/flashcat-genai-otel/go/instrumentation/openai@v0.5.0   # if you use openai-go
go get github.com/flashcatcloud/flashcat-genai-otel/go/instrumentation/eino@v0.5.0     # if you use Eino
go get github.com/flashcatcloud/flashcat-genai-otel/go/instrumentation/mcp@v0.5.0      # if you use the MCP Go SDK
```

```bash
export OTEL_SERVICE_NAME=kefu-agent
export FLASHCAT_ENDPOINT=https://ingest.example.com/v1/traces   # full URL including /v1/traces
export FLASHCAT_API_KEY=keyID:secret                              # the SDK encodes this for Basic authentication
```

## Initialization

```go
package main

import (
	"context"
	"log"

	flashcatgenai "github.com/flashcatcloud/flashcat-genai-otel/go"
)

func main() {
	ctx := context.Background()
	// Initialize before creating model clients.
	sdk, err := flashcatgenai.Init(ctx,
		flashcatgenai.WithServiceName("kefu-agent"),
		flashcatgenai.WithCaptureContent(flashcatgenai.ContentOff), // Content capture is off by default. Use ContentSpan to enable it.
	)
	if err != nil {
		log.Fatal(err) // Only invalid explicit options, such as WithCaptureContent("true"), reach this branch.
	}
	defer sdk.Shutdown(context.Background()) // Go has no process exit hook. Use defer to export the remaining data.

	d := sdk.Diagnostics() // Stable structure. After json.Marshal, the fields match those in the other SDKs.
	log.Printf("flashcat enabled=%v problems=%v", d.Enabled, d.Problems)
}
```

`Init` returns an error only for invalid explicit options. It records issues such as a missing endpoint, missing credentials, or an invalid application name in `problems` in the diagnostics. In those cases, the returned `*SDK` remains usable and the application keeps running normally. A second call to `Init` returns the `*SDK` from the first call without performing initialization again.

Available options are `WithServiceName`, `WithEnvironment`, `WithEndpoint`, `WithAPIKey`, `WithExporter`, `WithCaptureContent`, `WithMetrics`, `WithMasking`, `WithResourceAttributes`, `WithExportTimeout`, `WithShutdownTimeout`, and `WithDebug`.
The precedence order is explicit arguments > `FLASHCAT_*` > `OTEL_*` > defaults.

| Existing setup | `WithExporter` | Behavior |
|---|---|---|
| No TracerProvider in the process | `auto` → add | Creates a provider, exports to Flashcat, and sets the W3C propagator |
| Existing provider from another OTel SDK | `auto` → add | Reuses the provider and adds the Flashcat export pipeline (Go supports adding processors after setup) |
| Already exporting to Flashcat (`OTEL_EXPORTER_OTLP_ENDPOINT` points to Flashcat) | `auto` → reuse | Adds only session processing |

`sdk.Shutdown` shuts down providers created by the SDK and only flushes providers already in the process. Call `sdk.Flush(ctx)` before a short-lived script or serverless function exits.

`Flush` / `Shutdown` wait up to 5 seconds in total by default when the context has no deadline. Set `FLASHCAT_SHUTDOWN_TIMEOUT=2.5` to adjust the timeout in seconds (fractional values are supported),
or override it explicitly with `WithShutdownTimeout(2500*time.Millisecond)`. If the environment variable is invalid, non-positive, or outside the range of `time.Duration`, the SDK records the issue in `problems` and uses the default.
If the context already has a deadline, that deadline takes precedence. Flushing and shutting down traces and metrics share one deadline, including exports that drain the queue in the background.
Once `Shutdown` begins, retries stop. Each export can wait up to the smaller of the export timeout (10 seconds by default) and the remaining shutdown time. Data dropped due to a timeout counts as an export failure.
Go has no automatic exit hook, so use `defer sdk.Shutdown(context.Background())` in `main`. `os.Exit` skips deferred calls.

## openai-go middleware

```go
import (
	"github.com/openai/openai-go/v3"
	"github.com/openai/openai-go/v3/option"

	flashcatopenai "github.com/flashcatcloud/flashcat-genai-otel/go/instrumentation/openai"
)

client := openai.NewClient(option.WithMiddleware(flashcatopenai.Middleware()))
resp, err := client.Chat.Completions.New(ctx, openai.ChatCompletionNewParams{
	Model:    "gpt-4o",
	Messages: []openai.ChatCompletionMessageParamUnion{openai.UserMessage("Where is my order?")},
})
```

The middleware covers chat completions, embeddings, legacy completions, and the Responses API. Both non-streaming and streaming (SSE) requests produce spans with
`gen_ai.operation.name`, `gen_ai.provider.name`, `gen_ai.request.model`, usage, and `gen_ai.response.finish_reasons`. Streaming spans also include `gen_ai.request.stream` and the time to first chunk, `gen_ai.response.time_to_first_chunk`.
When the content capture switch is on, the middleware records `gen_ai.input.messages` / `gen_ai.output.messages` (JSON). You can create the middleware before calling `Init`.

For **OpenAI-compatible APIs such as DeepSeek and Qwen**, change the base URL. The middleware infers `gen_ai.provider.name` from the hostname (for example, `deepseek`, `dashscope`, `zhipu`, or `moonshot_ai`) and falls back to `openai` if it cannot infer the provider.

```go
deepseek := openai.NewClient(
	option.WithBaseURL("https://api.deepseek.com/v1/"),
	option.WithAPIKey(os.Getenv("DEEPSEEK_API_KEY")),
	option.WithMiddleware(flashcatopenai.Middleware()),
)
qwen := openai.NewClient(
	option.WithBaseURL("https://dashscope.aliyuncs.com/compatible-mode/v1/"),
	option.WithAPIKey(os.Getenv("DASHSCOPE_API_KEY")),
	option.WithMiddleware(flashcatopenai.Middleware()),
)
_, err := qwen.Chat.Completions.New(ctx, openai.ChatCompletionNewParams{
	Model:    "qwen-plus",
	Messages: []openai.ChatCompletionMessageParamUnion{openai.UserMessage("Hello")},
})
```

## Anthropic Go SDK (built-in instrumentation, no additional installation)

`github.com/anthropics/anthropic-sdk-go/v2` (verified with v2.9.0) creates OTel spans and defaults to the global TracerProvider set by `flashcatgenai.Init`.
You can use that provider without setting `option.WithTracerProvider` or installing any instrumentation.

```go
import (
	"github.com/anthropics/anthropic-sdk-go/v2"
	"github.com/anthropics/anthropic-sdk-go/v2/option"
)

client := anthropic.NewClient() // Reads ANTHROPIC_API_KEY.
msg, err := client.Messages.New(ctx, anthropic.MessageNewParams{
	Model:     anthropic.ModelClaudeSonnet4_5,
	MaxTokens: 1024,
	Messages:  []anthropic.MessageParam{anthropic.NewUserMessage(anthropic.NewTextBlock("Where is my order?"))},
}, option.WithOpenTelemetryConversationID("c-123")) // Optional. Adds the session ID to this call's span.
```

If `ANTHROPIC_OPEN_TELEMETRY_TRACES_CONTENT_MODE` is unset, `Init` sets it to `metadata_only` when the content capture switch is off or `content` when it is on. The Anthropic SDK reads this variable on every request.
You can also set the mode explicitly on the client with `option.WithOpenTelemetryTracesContentMode(option.OpenTelemetryContentModeContent)`.
To disable Anthropic spans, use `option.WithoutOpenTelemetry()` or `ANTHROPIC_OPEN_TELEMETRY=false`.

## Eino

Supports stable Eino releases starting at v0.8.0. Versions v0.8.0, v0.9.0, v0.9.22, and v0.9.23 have been verified. The minimum dependency version is v0.8.0, so projects on v0.9.22 can stay on that version.
Stable releases v0.7.37 and earlier lack the ADK Agent callback API needed to provide the current instrumentation features. Prereleases are outside the supported range.

```go
import (
	"github.com/cloudwego/eino/callbacks"
	"github.com/cloudwego/eino/compose"

	flashcateino "github.com/flashcatcloud/flashcat-genai-otel/go/instrumentation/eino"
)

callbacks.AppendGlobalHandlers(flashcateino.NewHandler()) // Call once during program initialization. Concurrent calls are unsafe.
// Or apply the handler to a single invocation:
out, err := runnable.Invoke(ctx, input, compose.WithCallbacks(flashcateino.NewHandler()))
```

ChatModel → `chat`, Tool → `execute_tool`, Graph / Chain / Workflow → `invoke_workflow`, ADK Agent → `invoke_agent`, Retriever → `retrieval`, Embedding → `embeddings`. Components such as Lambda, ChatTemplate, and ToolsNode produce no spans.
If Eino's model component uses openai-go with the middleware above, one call produces two levels of spans (one chat span from Eino and one from the HTTP layer). Keep just one if needed.

## MCP server (github.com/modelcontextprotocol/go-sdk)

```bash
go get github.com/flashcatcloud/flashcat-genai-otel/go/instrumentation/mcp@v0.5.0
```

```go
import flashcatmcp "github.com/flashcatcloud/flashcat-genai-otel/go/instrumentation/mcp"

server := mcp.NewServer(&mcp.Implementation{Name: "orders", Version: "1.0.0"}, nil)
server.AddReceivingMiddleware(flashcatmcp.Middleware())
```

- Each `tools/call` produces a `tools/call {tool name}` SERVER span with `mcp.method.name`, `gen_ai.operation.name=execute_tool`, and `gen_ai.tool.name`, following the OTel MCP semantic conventions. Other methods, such as initialize and tools/list, produce no spans.
- When the content capture switch is on, the middleware records `gen_ai.tool.call.arguments` / `gen_ai.tool.call.result`. When the tool returns `IsError`, it records `error.type=tool_error` and sets the span status to ERROR. For JSON-RPC errors, it records the error code.
- When the client includes a W3C traceparent in the request's `_meta`, the client span becomes the parent of the server span. Flashcat's Python and Node.js client instrumentation and mcp Python 2.x include it.
- You can create the middleware before calling `flashcatgenai.Init` and override the defaults with `WithTracerProvider` and `WithCaptureContent`. The diagnostics list `{"lib":"mcp","source":"flashcat"}` in `instrumentations`.
- Supports go-sdk v1.8. Support for mark3labs/mcp-go is currently unavailable.

## Semantic API for business logic

```go
err := flashcatgenai.Agent(ctx, "kefu", func(ctx context.Context) error {
	return flashcatgenai.Tool(ctx, "search_kb", func(ctx context.Context) error {
		/* Existing business logic */
		return nil
	}, flashcatgenai.WithDescription("Search the knowledge base"))
})
```

- `Agent` / `Tool` / `Workflow` run the function inside an `invoke_agent {name}` / `execute_tool {name}` / `invoke_workflow {name}` span, respectively. If the function returns an error, the SDK returns the same error value without wrapping it and sets the span status to ERROR. If the function panics, the SDK ends the span before the panic continues.
- `Trace(ctx, name, fn, attrs...)` creates a regular root span for scripts and tasks.
- Use explicit start and end calls for streaming or spans that cross function boundaries.

```go
ctx, span := flashcatgenai.StartAgent(ctx, "kefu")
span.SetInput(question) // Records input only when the content capture switch is on.
go func() {
	var answer strings.Builder
	defer func() { span.SetOutput(answer.String()); span.End(nil) }()
	/* Write to answer as it is generated. */
}()
```

`StartTool` and `StartWorkflow` work the same way. Only the first call to `End(err)` takes effect. If `err` is non-nil, it sets the span status to ERROR.

Use `Agent` / `Workflow` / `Trace` at the entry point to give model call spans a parent. The SDK never creates implicit root spans.

### Uninstrumented model calls

Use `LLM` / `Embedding` / `Retrieval` to mark model calls and retrievals made through custom gateways, private SDKs, or direct HTTP requests. Then use `Annotate` to add usage, the response model, and messages.

```go
err := flashcatgenai.LLM(ctx, "qwen-max", func(ctx context.Context) error {
	resp, err := gateway.Chat(ctx, msgs)
	if err != nil {
		return err
	}
	flashcatgenai.Annotate(ctx, flashcatgenai.Annotation{
		Input:         []flashcatgenai.Message{{Role: "user", Content: question}},
		Output:        resp.Text,
		Model:         resp.Model,
		Usage:         &flashcatgenai.Usage{InputTokens: resp.Usage.In, OutputTokens: resp.Usage.Out},
		FinishReasons: []string{"stop"},
	})
	return nil
}, flashcatgenai.WithProvider("dashscope"))

_ = flashcatgenai.Retrieval(ctx, "kb-orders", func(ctx context.Context) error {
	docs := search(query)
	flashcatgenai.Annotate(ctx, flashcatgenai.Annotation{Input: query, Output: docs}) // Array of documents.
	return nil
})
```

- These produce `chat {model}`, `embeddings {model}` (without input content), and `retrieval {name}` spans, all of kind CLIENT. For explicit start and end calls, use `StartLLM` / `StartEmbedding` / `StartRetrieval`. The returned handles also provide `Annotate`.
- `Annotate(ctx, …)` applies only to the innermost `Agent / Tool / Workflow / LLM / Embedding / Retrieval` span in ctx and has no effect if there is no such span. Input and Output follow the content capture switch. A zero value in `Usage` is treated as unset. Embedding records only `InputTokens`.
- Avoid calling instrumented model clients (such as openai-go with the middleware) inside `LLM` / `Embedding`. The SDK reports both span levels and counts the same call twice. When this happens, the diagnostics increment `nested_inference_spans` and record the issue in `problems`.

## Sessions

```go
ctx = flashcatgenai.WithSession(ctx, flashcatgenai.Session{
	ConversationID: "c-123",
	UserID:         "u-9",
	Tags:           map[string]string{"tenant": "a"},
})
_ = flashcatgenai.Agent(ctx, "kefu", answer)
```

**Every** span started in this context or a context derived from it carries `gen_ai.conversation.id` (any value already on the span takes precedence), `user.id`, and `flashcat.tag.<k>`.
Child spans also inherit these three kinds of attributes from parent spans in the same process. By default, the SDK leaves session data out of baggage because baggage travels in HTTP headers to downstream services, including model providers. Set `Propagate: true` to correlate spans across services.

GenAI spans carry a boolean `flashcat.genai.root` attribute. It is `true` when the span has no GenAI ancestor in the same process. The Flashcat export pipeline adds the marker to spans that gain GenAI attributes later. When reusing an external exporter, the SDK applies the marker only at span start. On the MCP server, the marker is `false` when the middleware gets a parent span from the request's `_meta`.

## Masking and truncation

These rules apply only to Flashcat's own export pipeline. It replaces values with `[REDACTED]` when attribute keys look like credentials (such as `authorization`, `api_key`, or `token`). When the content capture switch is on, and always on experiment spans, it masks email addresses, identity card numbers, bank card numbers, and mobile phone numbers in content attributes. It truncates individual string attributes larger than 512 KiB and sets `flashcat.content_truncated=true`.
To add custom rules, use the following configuration.

```go
flashcatgenai.WithMasking(flashcatgenai.MaskingConfig{
	ExtraPatterns: []flashcatgenai.MaskingPattern{{Name: "order", Pattern: `ORD-\d+`, Replacement: "[REDACTED:order]"}},
})
```

## Experiments

Since 0.3.0, the subpackage `github.com/flashcatcloud/flashcat-genai-otel/go/experiments` runs your application over a dataset kept on the Flashcat platform, on your machine or in CI, and reports one result per sample: the platform shows pass rates, every run's full trace, and a sample-by-sample comparison of two experiments. Write the experiment as a small `main` program in the application's repository, next to the code it calls. The runner uses only the standard library and the SDK; the core package never imports it, so applications that do not import it are unaffected.

```bash
export FLASHCAT_ENDPOINT=<ingest endpoint>/v1/traces   # spans, as in production
export FLASHCAT_API_KEY=<the application's ingest key>
export FLASHCAT_PLATFORM_URL=<platform address>         # datasets and experiments
export FLASHCAT_USER_TOKEN=<your personal token>
export FLASHCAT_ENVIRONMENT=experiment                  # keep experiment traffic apart from prod
go run ./experiments/retry_fix
```

```go
import (
	flashcatgenai "github.com/flashcatcloud/flashcat-genai-otel/go"
	"github.com/flashcatcloud/flashcat-genai-otel/go/experiments"
)

sdk, _ := flashcatgenai.Init(ctx)                                    // as the application does; the runner calls Init itself when nothing did
defer sdk.Shutdown(ctx)

ds, err := experiments.PullDataset(ctx, "order-regression")          // options: experiments.WithVersion(3), experiments.WithApp("order-ops-agent")
ds, err = experiments.CreateDataset(ctx, "name", []experiments.Record{{Input: map[string]any{"question": "…"}, ExpectedOutput: "…"}},
	experiments.WithUnit("run"), experiments.WithDescription(""))
ds, err = experiments.CreateDatasetFromCSV(ctx, "name", "cases.csv", experiments.CSVColumns{Input: []string{"question"}, ExpectedOutput: []string{"answer"}})

task := func(ctx context.Context, input any, config map[string]any) (any, error) { // pass ctx down: that is how the application's spans join the run
	return myAgent(ctx, input.(map[string]any)["question"].(string))
}
exact := experiments.NewEvaluator("exact_match", func(ctx context.Context, input, output, expected any) (any, error) {
	return reflect.DeepEqual(output, expected), nil                  // bool / number / string / map / experiments.EvaluationResult
})

exp, err := experiments.New("retry-fix", task, ds,
	experiments.WithEvaluators(exact, experiments.RemoteEvaluator("answer_relevance"), experiments.RemoteEvaluator("tool_selection")),
	experiments.WithSummaryEvaluators(experiments.NewSummaryEvaluator("overall", func(ctx context.Context, rows []experiments.Row) (any, error) { return 0.8, nil })),
	experiments.WithConfig(map[string]any{"prompt": "v2"}), experiments.WithDescription(""))
results, err := exp.Run(ctx, experiments.WithMaxConcurrency(4), experiments.WithRuns(1), experiments.WithAbortOnError(false),
	experiments.WithSampleSize(0), experiments.WithWaitTimeout(120*time.Second))
fmt.Println(exp.URL())                                               // the experiment page
for _, r := range results.Rows {
	if r.Evaluations["exact_match"].Assessment == "fail" { /* … */ }
}
```

- **`Run` options**: `WithMaxConcurrency` goroutines (default 1), `WithRuns` repetitions per sample (1 to 20), `WithAbortOnError(true)` stops at the first task error and finishes the experiment as failed (default: record the error and go on), `WithSampleSize` runs only the first N samples for a trial run (0 runs all), `WithWaitTimeout` is how long to wait at the end for deferred platform evaluators (default 120 seconds, 0 does not wait).
- **Each record is its own trace**, rooted at an experiment span started from `context.Background()`, so the caller's span and session do not leak in. Spans the application creates from the `ctx` the task receives (model calls, tools) are part of it and carry `flashcat.experiment.id` and `flashcat.dataset.item_id`, which keep them out of production views, metrics and online evaluation. **Pass `ctx` down**: a part of the application that starts spans from another context is not part of the run and counts as production traffic, which is also why a non-production `FLASHCAT_ENVIRONMENT` is recommended. Services the task calls are not marked either; when the application is such a service, see [Run it with the runner](#run-it-with-the-runner). The experiment span always records the sample input and the task output (masked like content); spans inside the task follow `FLASHCAT_CAPTURE_CONTENT`, so set it to `span` to see every step.
- **Tools really run.** Point tools that write (orders, refunds, messages) at a test environment or replace them.
- **Evaluators.** Local evaluators run in your process after the experiment span ends: `true` / `false` is pass / fail, a number is a score, a string is a label, and a `map[string]any` or `experiments.EvaluationResult` can combine `value` or `label` with `assessment` (`pass` / `fail`) and `explanation`; a returned error, a panic, `nil` or other types are recorded as evaluator errors. Names are normalized to lower case with `_`. `experiments.RemoteEvaluator("name")` uses a platform evaluator of the application's business group. One that reads only the input and output (and the sample's expected output) is evaluated right away. One that reads the run's steps (tool calls, retrieved context) is **deferred**: the platform evaluates it once the run is stored, and `Run` waits for those results at the end, up to `WithWaitTimeout`. Results still missing then are `Status == "pending"` with `StatusReason == "wait_timeout"` (not evaluated in time, not a failure; `results.Unevaluated` counts them and `results.WaitSeconds` is how long the run waited); the platform keeps evaluating them and the experiment page fills them in. Summary evaluators get all rows once at the end, after the deferred results. Evaluators are skipped for records whose task failed.
- **Evaluator declarations** (since 0.5.0). Say what a local evaluator's results mean, so the platform can tell better from worse when it compares two experiments: `experiments.NewEvaluator("steps", countSteps).WithSpec(experiments.EvaluatorSpec{DataType: "numeric", HigherIsBetter: experiments.Bool(false), MinDelta: 1})`, where differences up to `MinDelta` count as no change, or `DataType: "categorical"` with the `Labels` from worst to best. `Revision` is the version of your scoring criteria and `JudgeModel` the model that judges. All are optional, and return values are read as before.
- **Results.** `results.Rows` has, per record, `ItemKey`, `RunIndex`, `TraceID`, `SpanID`, `Input`, `Output`, `ExpectedOutput`, `Evaluations` (name to `EvaluationResult`), `Error` and `DurationMs`; `results.Summary` is the platform's summary at finish. A summary with pass rates is printed to stderr. Decide the exit code in CI yourself.
- **Errors.** A missing platform address or token, a disabled SDK and platform refusals (unknown or unsupported evaluator, no permission) return an `*experiments.Error` with `Code`, `Message` and `Hint` before the first record runs. Rate limits and transient platform errors are retried. If the runner fails or `ctx` is cancelled after the experiment was created, the experiment is finished as failed.

See §11 of the [contract](../spec/contract.md) for the span attributes and the platform API.

### Experiments on a running service

Since 0.4.0, a service that is already running, online or started locally, can take part in an experiment. Whoever drives the experiment sends three marks with each call: the experiment ID, the sample's `item_key` and the execution number `<run_index>.<attempt>` (which repetition, and which attempt at it). The service writes them on every span of that call, so the platform can find the run and keep it out of production views, metrics and online evaluation.

**Marks in the request headers.** The caller sends them as W3C baggage:

```
baggage: flashcat.experiment.id=12,flashcat.dataset.item_id=it_000000000001,flashcat.experiment.exec=2.1
```

Turn on `FLASHCAT_ACCEPT_EXPERIMENT` in the service and add the middleware:

```bash
export FLASHCAT_ACCEPT_EXPERIMENT=true
```

```go
sdk, _ := flashcatgenai.Init(ctx)
defer sdk.Shutdown(context.Background())
http.ListenAndServe(":8080", flashcatgenai.HTTPMiddleware(mux)) // any http.Handler, such as a *gin.Engine; start spans from r.Context()
```

- **The switch is off by default**, and baggage is not read while it is off. With it on, anyone who can send the header can mark their traffic as an experiment, and that traffic disappears from production views and metrics. Who may send marks is decided by the service's own authentication: **turn it on for internal entry points only**. If the same process also serves the public, drop the `baggage` header at the public gateway, or leave the switch off and use `WithExperimentMark` after your own check. `sdk.Diagnostics().AcceptExperiment` shows whether it is on.
- The middleware only puts the caller's `traceparent` and `baggage` into `r.Context()`, with the global propagator (W3C Trace Context and Baggage when none is set). A server with `otelhttp` already has that and needs only the switch, provided that the global propagator includes `propagation.Baggage{}`.
- With the middleware, spans of the request join the caller's trace, and the caller's sampling decision applies: a request whose `traceparent` is not sampled records no spans.
- The accepted baggage stays in the request's context, so OpenTelemetry HTTP client instrumentations forward it to the services the request calls.

**Marks from somewhere else.** A chat session, a queue job or any other service that gets the marks in its own way enters them in code. The switch does not apply:

```go
if m := msg.Experiment; m != nil { // your own field
	ctx = flashcatgenai.WithExperimentMark(ctx, m.ID, m.ItemKey, m.Exec) // "12", "it_000000000001", "2.1"
}
_ = flashcatgenai.Agent(ctx, "kefu", answer)
```

`WithExperimentMark` keeps the current span and session in `ctx`. With an invalid argument it returns `ctx` unchanged and logs a warning. In both ways, code that starts spans from another context is not marked.

#### Run it with the runner

Since 0.5.0, the runner can drive such an experiment: pass `WithMode`, and let the task call the service with `experiments.InjectHeaders`.

```go
task := func(ctx context.Context, input any, config map[string]any) (any, error) {
	body, _ := json.Marshal(input)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, "http://127.0.0.1:8080/ask", bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	experiments.InjectHeaders(ctx, req.Header)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return nil, err // a returned error marks the record as failed
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("the service answered %s", resp.Status)
	}
	var out struct{ Answer string }
	err = json.NewDecoder(resp.Body).Decode(&out)
	return out.Answer, err
}
rootCause := experiments.NewEvaluator("root_cause", judge). // returns "wrong", "partial" or "correct"
	WithSpec(experiments.EvaluatorSpec{DataType: "categorical", Revision: "r1", Labels: []experiments.Label{
		{Key: "wrong", Pass: experiments.Bool(false)}, {Key: "partial", Pass: experiments.Bool(false)}, {Key: "correct", Pass: experiments.Bool(true)}}})

ds, err := experiments.PullDataset(ctx, "order-regression", experiments.WithApp("order-ops-agent"))
exp, err := experiments.New("prompt-v2", task, ds, experiments.WithEvaluators(rootCause),
	experiments.WithMode(experiments.ModeLocal), experiments.WithBatch("1230-prompt-v2"),
	experiments.WithDeclared(experiments.Declared{PromptVersion: "triage@v2"}))
results, err := exp.Run(ctx, experiments.WithMaxConcurrency(4))
```

- **`WithMode`** says where the application runs: `ModeInproc` in the task itself (the default), `ModeLocal` as a service started for the experiment, `ModeRemote` as a service that is already online. With the last two the platform finds a record's runs by the marks instead of the experiment span's trace.
- **`InjectHeaders(ctx, header)`** sets the `baggage` header above, keeping other baggage already in `header`, and a `traceparent` that puts the service's spans under the experiment span. Use it only for the service under test, never for a model provider.
- **A service that does not take the marks from the headers**, such as a chat session: `m, ok := experiments.MarkFromContext(ctx)` has `m.ExperimentID`, `m.ItemKey`, `m.Exec` and `m.RunIndex`. Put the first three in the request that creates the session and call `flashcatgenai.WithExperimentMark` in the service.
- Both need the `ctx` the task receives, or one derived from it. With any other context, such as an evaluator's, `InjectHeaders` does nothing and `MarkFromContext` reports `false`.
- **The answer** the task returns is stored with the record, masked and cut like content on spans (`WithMasking` rules included). `results.Rows` keeps the original.
- **Settings that are only recorded**, in every mode: `WithBatch` names the experiments you run together, `WithBaseline(true)` marks the one the others are compared with, `WithDeclared` has the versions under test (`ServiceVersion`, `PromptVersion`, `Model`), which the platform checks against the runs, and `WithRule` is your decision rule.
- **Environment.** `FLASHCAT_ENVIRONMENT` of the program is recorded as the experiment's environment, so set it to the service's. The service's content follows its own `FLASHCAT_CAPTURE_CONTENT`. Try one sample first (`WithSampleSize(1)`) and check on the experiment page that the service's spans are there.

See §11.8 and §11.9 of the contract for the exact rules.

## Using an existing OTel setup

- If you already registered an SDK provider using `otel.SetTracerProvider`, call `flashcatgenai.Init` as usual. The SDK adds the Flashcat export pipeline to your provider (situation B).
- To manage the provider yourself, add the Flashcat processor to it before calling `Init`. The SDK recognizes this as situation C and skips adding a duplicate pipeline.

```go
tp := sdktrace.NewTracerProvider(
	sdktrace.WithResource(myResource),
	sdktrace.WithSpanProcessor(flashcatgenai.NewSpanProcessor()), // Session processing + masking + batching + OTLP export
)
otel.SetTracerProvider(tp)
sdk, _ := flashcatgenai.Init(ctx, flashcatgenai.WithServiceName("kefu-agent"))
```

`NewSpanProcessor` reads configuration using the same rules as `Init`. If the endpoint or credentials are missing, it only processes sessions and logs one warning line.

## Diagnostics

`sdk.Diagnostics()` / `flashcatgenai.GetDiagnostics()` return a struct with JSON tags. After `json.Marshal`, the fields match the Python, Node.js, and Java SDKs.
`sdk.language` is `go`. The `provider` field reports situation A, B, or C. The `accept_experiment` field reports the `FLASHCAT_ACCEPT_EXPERIMENT` switch. The `instrumentations` field lists instrumentation you have configured (the Go SDK does not scan directories, so unconfigured libraries are absent). The `export` field reports export counts (`ok`, `http_401`, `http_5xx`, `network`, `last_error`). The `semantics` field reports counts for orphan inference spans, masking, and truncation.
During `Init`, the SDK logs a one-line INFO summary through `log/slog`. Use `WithDebug(true)` to log the full diagnostics.

## Zero-code instrumentation at compile time (without this SDK)

To keep your application code as is, use compile-time instrumentation to inject OTel code during `go build`, then use standard OTel environment variables to point to Flashcat.

- With the official OTel tool `otelc` (opentelemetry-go-compile-instrumentation, requires Go 1.26+), run `otelc go build -o app .`
- With LoongSuite Go (`alibaba/loongsuite-go`), run `otel go build -o app .` This covers more libraries, including eino, langchaingo, and mcp.

```bash
export OTEL_SERVICE_NAME=kefu-agent
export OTEL_EXPORTER_OTLP_PROTOCOL=http/protobuf
export OTEL_EXPORTER_OTLP_TRACES_ENDPOINT=https://ingest.example.com/v1/traces
export OTEL_EXPORTER_OTLP_HEADERS="Authorization=Basic%20$(printf '%s' 'keyID:secret' | base64 | tr -d '\n')"
export OTEL_EXPORTER_OTLP_COMPRESSION=gzip
export OTEL_INSTRUMENTATION_GENAI_CAPTURE_MESSAGE_CONTENT=false   # otelc captures content only when set to true
./app
```

This approach runs without the SDK's masking, session attributes, and diagnostics. To avoid duplicate spans, use only one form of instrumentation per library, either compile-time instrumentation or the middleware and callbacks above.
