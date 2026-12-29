# Demo traffic (mock-traffic)

Continuously sends simulated calls to Flashcat AI agent observability. Most calls succeed, and about 3% include errors. Calls go through the flashcat-genai-otel SDK and its instrumentation.
The model service is an in-process mock, so it makes no real model calls and incurs no charges.

| Application (service.name) | Simulated behavior | Occasional errors |
|---|---|---|
| `cs-agent` | E-commerce customer support with order lookup and FAQ tools, glm-5.3-flash / kimi-k2.6 (OpenAI-compatible SDK), and multi-turn sessions. Content includes mobile phone numbers and email addresses to show masking | 429 rate limits, 503, timeouts, order service timeouts, missing usage |
| `order-ops-agent` | Multi-agent flow (order-planner → logistics-specialist) using deepseek-flash / deepseek-v4-pro, with some streaming calls | 429, 503, timeouts, logistics gateway disconnects, missing usage |
| `kb-qa-agent` | Knowledge base Q&A (DashScope embedding → vector retrieval → qwen-plus / qwen-max) | Rate limits, 500, vector database not loaded, missing usage |

About 3% of requests are also slow (an extra 1.5–2.8 seconds of latency, with no timeout). Multi-turn conversations span 1–5 turns per session.

## Deployment

```bash
python3 -m venv venv
./venv/bin/pip install flashcat_instrumentation_dashscope-*.whl 'flashcat_genai_otel-*.whl[openai,dashscope]' openai
cat > .env <<'ENV'
FLASHCAT_ENDPOINT=http://127.0.0.1:4320/v1/traces
FLASHCAT_API_KEY=<keyID:secret>
MOCK_INTERVAL=4        # average seconds between runs for each application
MOCK_FAULT_RATE=0.03   # fraction of runs with errors
MOCK_ENV=prod
ENV
chmod 600 .env
./ctl.sh start      # stop | restart | status | logs
```

The generator does not start at boot. To run a self-check, use `./venv/bin/python mock_traffic.py --profile kefu --once`.

## Lab mode: scenarios with known answers

`MOCK_LAB=1` switches each profile to a separate flow that produces designed scenarios and records, for every run, a local ground-truth label (what was injected and what the run actually did). It is off by default; without it nothing in this tool changes and `mock_lab.py` is not imported.

Lab runs must not mix with the demo applications, so lab mode refuses to start (exit code 2, no SDK initialization) when the application name is `cs-agent`, `order-ops-agent` or `kb-qa-agent`. Give it a separate name with `--app` or with `MOCK_APP_SUFFIX` (appended to the profile's default name, which also works with `ctl.sh`).

| Profile | Lab application | Flow |
|---|---|---|
| `kefu` | `cs-agent-lab` | OpenAI-compatible, tools `lookup_order(order_id)` and `search_faq(query)`. The model asks for one tool call, the result goes back into the next call, then it answers (4 spans) |
| `order` | `order-ops-agent-lab` | `order-planner` plans (no tools), `logistics-specialist` calls `query_logistics`, `submit_redirect` or `get_task_status` as the model asks, then the planner calls `notify_user` (7 spans) |
| `rag` | `kb-qa-agent-lab` | Native DashScope SDK: rewrite the question (max_tokens 64), embed, `vector_search(query, top_k)`, answer (max_tokens 256) (5 spans) |

Every model call sets `max_tokens` and `temperature`; the two OpenAI-compatible flows also send tool definitions. Model replies are scripted in-process. Input tokens are estimated from all message text, including tool results, plus 100, so usage grows as tool results are fed back. Errors come only from the scenarios below: `MOCK_FAULT_RATE` does not apply in lab mode.

| Scenario | Profile | Default rate | What happens |
|---|---|---|---|
| `retry_error` | kefu | 4% | `lookup_order` gets `订单A12345` instead of `A12345`, fails with `InvalidOrderIdError`, is retried once with the same argument, fails again; the answer apologizes |
| `ctl_transient_retry` | kefu | 3% | `search_faq` times out once (`TimeoutError`) and succeeds on the retry |
| `loop_max_steps` | order | 3% | `query_logistics` is called with the same argument and gets the same stale result for `MOCK_LAB_STEP_LIMIT` rounds, then `GraphRecursionError`; both agent spans fail |
| `ctl_poll` | order | 3% | `submit_redirect`, then 4 to 6 `get_task_status` polls whose status moves forward until `succeeded` |
| `result_error` | order | 4% | `query_logistics` returns `{"success": false, "error_code": "CARRIER_GATEWAY_TIMEOUT", …}` without raising, so the span status stays normal; the reply says the shipment cannot be looked up right now |
| `big_return` | rag | 7% | `vector_search` returns three full documents (28,000 to 31,000 characters serialized); the answer call's input exceeds 25,000 tokens |
| `big_return_no_usage` | rag | 1% | Same, but neither model response reports usage |
| `ctl_fulltext` | rag | 3% | The user asks for a whole handbook; `get_document(doc, mode="full")` returns 12 chapters and the answer (max_tokens 1024) covers each |
| `truncation` | rag | 5% | The user asks for a complete procedure; the answer stops at 256 output tokens with finish reason `length`, mid-sentence |
| `knowledge_gap` | rag | 12% | The question is outside the knowledge base; low-score unrelated passages; the answer says it does not know, is vague or deflects |

Scenarios are exclusive within a profile; the rest are `normal`. `kefu` runs also carry an intent (five order-related intents at 30/25/20/15/10%, plus `account_security` at 10% with `MOCK_LAB_EXTRA_INTENT=1`), a tone (`neutral` 70%, `satisfied` 8%, `confused` 7%, `frustrated` 10%, `angry` 5%) and, in 5% of runs, 600 to 1500 characters of pasted content after (70%) or before (30%) the question. Knowledge gaps have a topic (`annual_leave` 35%, `overseas_travel` 30%, `gpu_quota` 20%, `stock_option` 15%) and an answer kind (`unknown` 50%, `vague` 25%, `deflect` 25%). None of this reaches the reported data: function arguments, request bodies, session IDs and span attributes carry no design information, and the root span input is the user's words only.

| Variable | Meaning | Default |
|---|---|---|
| `MOCK_LAB` | `1` turns lab mode on | `0` |
| `MOCK_APP_SUFFIX` | Suffix for the default application name when `--app` is not given (read in every mode) | empty |
| `MOCK_LAB_RATES` | Scenario rates, `name=rate` separated by commas, e.g. `retry_error=0,ctl_poll=0.05`; `paste` sets the pasted-content rate. Names of all three profiles are accepted, so the processes can share one `.env`. Unknown names, rates outside 0..1 and scenario rates of a profile adding up to more than 1 stop the process at startup | empty |
| `MOCK_LAB_EXTRA_INTENT` | `1` adds the sixth intent | `0` |
| `MOCK_LAB_STEP_LIMIT` | Rounds in `loop_max_steps`, at least 3 | `12` |
| `MOCK_LAB_LABEL_DIR` | Label directory | `labels/` next to `mock_traffic.py` |
| `MOCK_LAB_LABEL_KEEP_DAYS` | Label files of this application older than this many days are deleted | `30` |
| `MOCK_LAB_SEED` | Random seed for the designs (tests) | random |
| `MOCK_LAB_LATENCY_SCALE` | Multiplier for the lab's model and tool latency; `0` in tests | `1` |
| `MOCK_LAB_ALLOW_DEFAULT_APP` | `1` allows lab mode under a demo application name. Unit tests only | `0` |
| `MOCK_LAB_GATEWAY_RATE` | Share of runs (0 to 1) whose model requests also go through the fake gateway (below). A value outside 0..1 stops the process at startup | `0` |
| `MOCK_LAB_GATEWAY_APP` | Application name (`service.name`) of the fake gateway's spans | `llm-gateway-lab` |
| `MOCK_LAB_SCORE_RATE` | Multiplier (0 to 1) for the shares of runs that send a score (below); `0` turns scores off. A value outside 0..1 stops the process at startup | `1` |

Lab mode also defaults `FLASHCAT_CODE_LOCATION` to `false` (an explicit value in the environment wins): the lab flows live in `mock_lab.py`, and `code.*` attributes would show the file and function names of the generator. For the same reason, while code location is off, exception events of lab runs keep `exception.type` and `exception.message` but carry a one-line `exception.stacktrace` (`<type>: <message>`, from `traceback.format_exception_only`) instead of the stack. The demo profiles, and lab runs with `FLASHCAT_CODE_LOCATION=true`, keep full stack traces.

### Fake gateway

With `MOCK_LAB_GATEWAY_RATE` above 0, the drawn runs simulate an application that calls its models through an LLM gateway which reports its own spans. For each chat or generation request of such a run, the fake model server reads the request's `traceparent` header (the SDK adds it inside model spans) and reports one `chat` span as its child under `MOCK_LAB_GATEWAY_APP`, with the same `gen_ai.response.id`, model and usage (input, output and cached tokens) that the caller receives. Requests without a `traceparent` get no gateway span, and embedding requests never get one (the gateway span is a chat span). The gateway uses its own `TracerProvider`, never the global one, and exports to the same endpoint with the same key as the SDK (`FLASHCAT_ENDPOINT`, otherwise `OTEL_EXPORTER_OTLP_TRACES_ENDPOINT` or `OTEL_EXPORTER_OTLP_ENDPOINT`; `FLASHCAT_API_KEY`, otherwise the `OTEL_EXPORTER_OTLP_(TRACES_)HEADERS` variables). Its spans are flushed only when the process exits normally (`--once`, SIGTERM, SIGINT): after `kill -9` or a crash the last batch of gateway spans is lost while the labels are already written, so when the last runs before a stop do not match, check this first. The draw uses its own random generator, so with `MOCK_LAB_SEED` the designed runs are the same whatever the gateway rate. With the rate unset or 0 the reported spans are unchanged.

### Scores

After a run ends, two lab applications send an evaluation result for it, so both external score entries of the ingest endpoint get data:

| Application | Score | Entry | Which runs |
|---|---|---|---|
| `cs-agent-lab` | `user_feedback` (boolean, `source=feedback`) | `genai.score()` with the trace ID saved during the run, called after the run outside its spans (like a thumbs-down sent later by the front end); an OTLP log event on `/v1/logs` | `frustrated` and `angry` runs: 80%, `false`. `satisfied`: 50%, `true`. Other tones: none |
| `order-ops-agent-lab` | `ticket_resolved` (boolean, `source=outcome`, `author=ticket-system`) | `POST /v1/scores` with `requests`: the SDK's traces endpoint with `/v1/traces` replaced by `/v1/scores`, the same key (Basic auth), `app` set to the application name | 30% of runs, 5 to 20 seconds after the run ends; `false` for `loop_max_steps` (and `retry_error`), otherwise `true` |

`MOCK_LAB_SCORE_RATE` scales both shares; `kb-qa-agent-lab` and the demo profiles never send scores. The draws use the lab's design random generator with a fixed number of draws per run, so with `MOCK_LAB_SEED` the results are reproducible and the rate does not change the designed runs. Delayed outcomes wait on background threads: the actual wait is the designed delay times `MOCK_LAB_LATENCY_SCALE` (no wait in tests, where the scale is 0). With `--once` the process waits for them before it exits; on SIGTERM or SIGINT the pending ones are posted at once. A run forced with `--lab-force` still draws its score, so `--once --lab-force tone=angry` sends feedback in about 80% of runs and `--lab-force scenario=loop_max_steps` an outcome in about 30%: check `expect.scores` in the `LAB_LABEL` line, or pick a `MOCK_LAB_SEED` that sends one.

Command line options in lab mode:

- `--once` runs one run and also prints its label as one `LAB_LABEL {...}` line.
- `--lab-force KEY=VALUE[,...]` pins dimensions: `scenario`, `intent`, `tone`, `paste` (`none`, `after`, `before`), `gap_topic`, `answer_kind`, `polls`. Such runs are labeled `"forced": true` and are left out of the share statistics.
- `--lab-plan N` draws N designs without starting the SDK or reporting anything and prints one `LAB_PLAN {...}` line with the counts.

```bash
MOCK_LAB=1 MOCK_APP_SUFFIX=-lab ./venv/bin/python mock_traffic.py --profile order --once --lab-force scenario=loop_max_steps
MOCK_LAB=1 ./venv/bin/python mock_traffic.py --profile kefu --app cs-agent-lab --once --lab-force intent=invoice,tone=angry
MOCK_LAB=1 ./venv/bin/python mock_traffic.py --profile rag --app kb-qa-agent-lab --once --lab-force scenario=knowledge_gap,answer_kind=vague
MOCK_LAB=1 ./venv/bin/python mock_traffic.py --profile rag --app kb-qa-agent-lab --lab-plan 20000
```

### Label files

One JSON line per run, appended and flushed when the run ends (also when it raises, as `loop_max_steps` does), in `<label dir>/<application>-<YYYYMMDD>.jsonl` using the local date at the start of the run. A new file starts each day; at startup and at each new file the application's files older than `MOCK_LAB_LABEL_KEEP_DAYS` days are deleted. If a label cannot be written, the process logs an error and keeps running.

Each line has `v`, `ts`, `app`, `env`, `profile`, `trace_id` and `root_span_id` (from the root agent span, lowercase hex), `session_id`, `user_id`, `seq`, `forced`, `scenario`, `control` (scenario starts with `ctl_`), `intent`, `tone`, `paste`, `gap`, `gap_topic`, `answer_kind`, `kb_topic`, `model`, `input` (identical to the root span input) and `expect`. `expect` is counted while the run executes, not derived from the scenario name: `spans`, `llm_calls` (chat calls, embeddings excluded), `tool_calls`, `tool_errors`, `error_spans`, `repeat_tool_calls` (per tool name and key-sorted JSON arguments, count minus one, summed), `repeat_tool`, `retry_after_error` (failed tool calls followed by a call to the same tool), `truncated_calls` (finish reason `length`), `max_steps_exit`, `root_status`, `root_error_type`, `first_input_tokens` and `max_input_tokens` (from the usage the fake model returned; null without usage), `max_tool_output_chars` (serialized like the SDK; null when no tool returned), `usage_missing`, `tool_seq`, `gateway_spans` (spans the fake gateway reported for this run; 0 without the gateway) and `scores`: one `{name, label, source, entry, delay_s}` per score the run sent through the SDK or scheduled for `/v1/scores` (`entry` is `otlp` or `http`, `label` is `true` or `false`, `delay_s` the designed delay in seconds, 0 for feedback), an empty list without scores. `expect.spans` and `expect.llm_calls` never count gateway spans. The last field of each line, `gateway`, says whether the run was drawn for the fake gateway (`false` when `MOCK_LAB_GATEWAY_RATE` is unset). The format version `v` is 2 since `expect.scores` was added; `gateway` and `expect.gateway_spans` are optional fields that older (v1) label files may not have.

`lab_labels.py` reads the files (standard library only):

```bash
python lab_labels.py stats --dir labels --app cs-agent-lab        # per day: runs and share of each value, forced runs excluded
python lab_labels.py ids --dir labels --where scenario=loop_max_steps   # matching trace IDs, one per line
python lab_labels.py ids --dir labels --where expect.max_steps_exit=true --exclude-forced
python lab_labels.py ids --dir labels --where expect.scores.name=user_feedback   # a key through a list matches any element
```

`stats` also reports a `scores` dimension: the share of `<name>=<label>` (and `none`) over the runs whose labels have `expect.scores`.

### Running the lab next to the demo

Use a separate directory with its own `.env`, so the demo processes keep running untouched. Copy `mock_traffic.py`, `mock_lab.py`, `lab_corpus.py`, `lab_labels.py` and `ctl.sh`, install the same packages as for the demo, and add to `.env`:

```bash
MOCK_LAB=1
MOCK_APP_SUFFIX=-lab
MOCK_INTERVAL=20
MOCK_ENV=prod
```

`./ctl.sh start` then runs `cs-agent-lab`, `order-ops-agent-lab` and `kb-qa-agent-lab`. To stop injecting a scenario, set its rate to 0 in `MOCK_LAB_RATES` and run `./ctl.sh restart`.
