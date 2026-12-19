# flashcat-hook contract

`flashcat-hook` is a command-line program that runs as a hook in Claude Code, Codex, Cursor, Google Antigravity (the `agy` CLI, the Antigravity app, and the IDE), DeepSeek Harness (`dsh`), and CodeBuddy, and from a plugin in OpenCode. It reads local session transcripts, hook events, or session snapshots, creates spans using OTel GenAI semantic conventions, and sends them to the Flashcat ingest gateway over OTLP.

If the implementation differs from this document, this document takes precedence.

## 0. Directory layout and responsibilities

```
hook/
  CONTRACT.md            This document (frozen)
  go.mod                 module github.com/flashcatcloud/flashcat-genai-otel/hook
  cmd/flashcat-hook/     main dispatches subcommands
  internal/model/        Data structures shared by the parsers and core (frozen)
  internal/config/       Configuration file, environment variables, identity (Git email)
  internal/state/        Per-session state files and file locks
  internal/otlp/         Turn → ptrace, ID derivation, content levels, truncation, sending, probe
  internal/install/      Adds or removes hook configuration (and the OpenCode plugin) for each tool
  internal/claude/       Claude Code parser (model.Parser)
  internal/codex/        Codex parser (model.Parser)
  internal/cursor/       Cursor parser (model.Parser)
  internal/antigravity/  Antigravity parser (model.Parser)
  internal/deepseek/     DeepSeek Harness parser (model.Parser)
  internal/opencode/     OpenCode parser (model.Parser), reads plugin snapshots
  internal/codebuddy/    CodeBuddy parser (model.Parser)
  scripts/               release.sh, install.sh.tmpl, install.ps1.tmpl
  README.md              User documentation
```

The parsers depend only on the standard library and `internal/model` (`internal/deepseek` also uses `klauspost/compress/zstd` for compressed session logs). They make no network requests and write no files directly. They return state through `CollectResult`.

## 1. Command line

| Subcommand | Description |
|---|---|
| `install <claude\|codex\|cursor\|agy\|dsh\|opencode\|codebuddy> --endpoint <url> --key <keyID:secret> --app <app name> [--content none\|no_tool_content\|full] [--user <email>]` | Writes the configuration file (permissions 600), merges hook entries into the tool's configuration, then sends a probe and prints the result to the terminal (success, or the HTTP status code and reason). Rerunning it overwrites the configuration without adding duplicate hooks |
| `uninstall <tool>` | Removes only the Flashcat hook entries (for OpenCode, the plugin file). The configuration file is kept because other tools may still use it. Add `--purge` to delete the configuration and state |
| `status [--json]` | Shows the configuration (with the key masked), hook registration for each tool, the time and result of the last export, and the log path |
| `test` | Sends a probe using the current configuration and prints the result. Exits with 0 on success or 1 on failure |
| `hook <tool>` | Called by the tool. Reads one JSON event from stdin. **Always exits with 0.** Errors go only to the log. Cursor and Antigravity require a response on stdout first (§3.3, §3.5); `hook dsh` writes nothing to stdout and takes `--dsh-home <dir>` (§3.6). `hook opencode --payload <file>` reads the event from a snapshot file the OpenCode plugin wrote and deletes it (§3.7) |
| `version` | Shows the version |

The `FLASHCAT_HOOK_ENDPOINT`, `FLASHCAT_HOOK_KEY`, `FLASHCAT_HOOK_APP`, `FLASHCAT_HOOK_CONTENT`, and `FLASHCAT_HOOK_USER` environment variables can supply `install` arguments. They also override the configuration file at runtime, which is useful in CI. `FLASHCAT_HOOK_DISABLED=1` disables export.

## 2. Local files

| Purpose | macOS / Linux | Windows |
|---|---|---|
| Configuration | `$XDG_CONFIG_HOME/flashcat/hook.json`, defaults to `~/.config/flashcat/hook.json` | `%APPDATA%\flashcat\hook.json` |
| State, locks, and logs | `$XDG_STATE_HOME/flashcat-hook/`, defaults to `~/.local/state/flashcat-hook/` | `%LOCALAPPDATA%\flashcat-hook\` |
| Binary (placed by install.sh) | `~/.flashcat/bin/flashcat-hook` | `%USERPROFILE%\.flashcat\bin\flashcat-hook.exe` |

Configuration file

```json
{ "endpoint": "https://ingest.example.com/v1/traces", "key": "kid_xxx:secret", "app": "coding-platform",
  "content": "none", "user": "", "enabled": true }
```

- State is stored at `<state>/<tool>/<sha256(session or transcript_path)[:16]>.json`, using the session or transcript path as the hash input. The file contains opaque bytes returned by the parser. A `.lock` file in the same directory provides locking (`github.com/gofrs/flock`).
- Pending replay. When a session's export fails, save the hook event to `<state>/pending/<tool>-<sha256(key)[:16]>.json`, keeping only the latest event per session. Any subsequent hook invocation that processes its current event and sends it successfully (or has nothing to send) replays these events in chronological order. The total budget is about 2 seconds, and replay stops on failure. The backoff for a failed replay starts at 15 seconds and doubles up to 15 minutes. Drop and log events older than 7 days or with 50 failed attempts. This preserves turns from one-shot sessions such as `codex exec` and `claude -p` when the network is down. `status` shows the number of pending events.
- DeepSeek Harness runs hooks in its `workspace-write` sandbox, which only allows writes under the workspace and the temp directories. When the state directory is not writable, `hook dsh` uses `$TMPDIR/flashcat-hook-<uid>/flashcat-hook/` for state, locks, pending events, and the log (`os.TempDir()`; ephemeral under Linux bwrap), but only when `flashcat-hook-<uid>` is a real directory (not a symlink) owned by the user and closed to group and others: under Linux Landlock the temp directory is the shared `/tmp`, where another user could create it first. `status` shows that directory when it exists and takes the last export and pending count from both.
- The DeepSeek Harness parser keeps no state, so a later Stop does not resend an earlier failed turn. Each failed `hook dsh` Stop keeps its own pending entry (key `<session>@<receive time in ms>`), and a later delivery in the session does not remove it. The replay picks the turn by the entry's receive time.
- Logs go to `<state>/hook.log`, which rotates to `hook.log.1` above 5 MB. Each invocation logs one summary line with the tool, event name, number of turns exported, duration, and error.

## 3. Writing tool configuration

General rules

1. **Merge changes and preserve formatting.** Use `tidwall/sjson` to append or remove entries from the original JSON without reformatting the whole file. Create the file if it is missing.
2. **Back up first.** Copy the original to `<file>.bak-<YYYYmmddHHMMSS>` before editing.
3. **Append only at the end of the array and preserve the order of existing entries.** Codex tracks trust by array position (`…:hooks/hooks.json:stop:0:0`). Inserting entries before existing ones causes the user's hooks to lose trust. Uninstall removes only Flashcat entries.
4. **Make writes idempotent.** Skip adding the command string if it is already present. Identify Flashcat entries by `flashcat-hook hook <tool>` in the command.
5. Commands use the absolute path to the binary. Quote the path if it contains spaces.

### 3.1 Claude Code

The file is `${CLAUDE_CONFIG_DIR:-~/.claude}/settings.json`. The events are `Stop` and `SessionEnd`.

```json
{ "hooks": { "Stop": [ { "hooks": [ { "type": "command", "command": "/Users/a/.flashcat/bin/flashcat-hook hook claude" } ] } ],
             "SessionEnd": [ { "hooks": [ { "type": "command", "command": "/Users/a/.flashcat/bin/flashcat-hook hook claude" } ] } ] } }
```

### 3.2 Codex

The file is `${CODEX_HOME:-~/.codex}/hooks.json`, with the same format as above, and the event is `Stop`. At the end of `install`, the user is prompted to run `/hooks` in Codex to trust the Flashcat hook and to trust it again after an upgrade. `codex exec` silently skips untrusted hooks. **Installation leaves `config.toml` intact.**

### 3.3 Cursor

The file is `~/.cursor/hooks.json`.

```json
{ "version": 1, "hooks": {
    "beforeSubmitPrompt": [ { "command": "/Users/a/.flashcat/bin/flashcat-hook hook cursor" } ],
    "afterAgentResponse": [ ... ], "postToolUse": [ ... ], "postToolUseFailure": [ ... ],
    "subagentStop": [ ... ], "stop": [ ... ], "sessionEnd": [ ... ] } }
```

If the file is missing, create it with `"version": 1`. Cursor watches the file and reloads it automatically when it changes.

Skip registering `subagentStart` because it is a permissions hook and an incorrect response blocks the subagent. `subagentStop` supplies the required type and ID. Remove any entries older versions added to `subagentStart` during `install` or `uninstall`.

**Response. `hook cursor` must write to stdout before any other processing. Invalid JSON blocks the action.**

| Event | stdout |
|---|---|
| `beforeSubmitPrompt` | `{"continue":true}` |
| `subagentStart` | `{"permission":"allow"}` |
| Other | `{}` |

### 3.4 Identifying the event source

Cursor also runs hooks configured in the Claude Code format. If the event JSON contains `cursor_version`, only `hook cursor` processes it. The other tools' hooks exit immediately with 0. CodeBuddy reads only its own settings, never `~/.claude/settings.json`, so its events never reach `hook claude`.

### 3.5 Antigravity

The file is `~/.gemini/config/hooks.json`, shared by the `agy` CLI, the Antigravity app, and the IDE. Its top-level keys are **hook names**. flashcat-hook owns the hook named `flashcat` and registers `Stop`, whose array holds handler objects directly (no `matcher`/`hooks` group). The timeout is 10 seconds (Antigravity's default is 30).

```json
{ "flashcat": { "Stop": [ { "type": "command", "command": "/Users/a/.flashcat/bin/flashcat-hook hook agy", "timeout": 10 } ] } }
```

Other named hooks are left untouched. Uninstall removes our entries and then the `flashcat` object if it is empty. Antigravity parses hook stdout strictly as a JSON object, so `hook agy` writes `{}` before doing anything else (an empty decision lets the agent stop). Hook input uses camelCase keys (`conversationId`, `rootConversationId`, `transcriptPath`, `hookEventName`, `cwd`, `terminationReason`, `error`); the core reads `conversationId` as the session and `transcriptPath` as the transcript.

### 3.6 DeepSeek Harness

DeepSeek Harness runs Claude Code style hooks only through its experimental `@deepseek-ai/dsh-hooks-claude-code` plugin, which reads one hooks file named by its `configPath`. The file is `${DSH_HOME:-~/.dsh}/hooks.json` in the Claude Code format (§3.1) with the event `Stop` and a timeout of 10 seconds (dsh's default is 600 and the turn waits for the hook):

```json
{ "hooks": { "Stop": [ { "hooks": [ { "type": "command", "command": "/Users/a/.flashcat/bin/flashcat-hook hook dsh", "timeout": 10 } ] } ] } }
```

- `install` writes only this file. Installing the plugin into a profile at dsh's own version (`dsh plugin --profile <p> add "@deepseek-ai/dsh-hooks-claude-code@$v" "@deepseek-ai/dsh-hook-protocol@$v"` with `v=$(dsh --version)`; the packages' npm `latest` tag is an older release that dsh 0.3 rejects) and mounting it (an `insert` row with `configPath` in `$DSH_HOME/profiles/<p>/cordis.patch.yml`, replacing the `[]` a new profile's file holds) is left to the user: a row for a package the profile lacks would stop dsh from booting. `install` prints both steps with the file's absolute path.
- dsh strips `DSH_*` variables from hook environments. When `DSH_HOME` is set at install time, the command is `... hook dsh --dsh-home <dir>` (quoted if it contains spaces); the core adds it to the payload as `dsh_home`, so pending replays keep it.
- Payload: `{"session_id","transcript_path":"","hook_event_name":"Stop","stop_hook_active":false,"cwd"}`. `transcript_path` is always empty; `cwd` is the session's current directory.
- stdout: dsh parses output that starts with `{` as a hook decision and exit code 2 as "block" (another model step). `hook dsh` prints nothing and exits with 0.

### 3.7 OpenCode

OpenCode 2.x (`@opencode/cli`, the `anomalyco/opencode` line) has no command hooks. Its only extension point is plugins that run inside the OpenCode service. `install opencode` writes a plugin that flashcat-hook owns to `${OPENCODE_CONFIG_DIR:-${XDG_CONFIG_HOME:-~/.config}/opencode}/plugins/flashcat-hook/server.js`. OpenCode discovers plugin directories there and loads them without an entry in `opencode.json`, which installation leaves intact. The plugin source is generated from `internal/install/opencode_plugin.js` with the binary path and the snapshot directory baked in. A comment line containing `<binary> hook opencode` identifies it (§3 rule 4). Reinstalling rewrites the file without a backup. If a file at that path was not written by flashcat-hook, installation stops with an error, and uninstallation deletes only our file (and the directory when it becomes empty). OpenCode 1.x (`opencode-ai`) has an incompatible plugin API and does not load this plugin.

- **Trigger.** The plugin subscribes to `session.execution.succeeded`, `session.execution.failed`, and `session.execution.interrupted`. Events for sessions with a `parentID` (subagent sessions) are skipped because they are sent with their parent.
- **Snapshot.** For the session it reads `session.get` and `session.context` (the messages after the last compaction), keeps its last 10 turns (it cuts only at a user message that starts a turn as §5.6 groups them, never at a prompt queued into a running turn, so a turn keeps its key), and reads every child session named by a tool part's `state.metadata.sessionID` the same way, without the cut, up to 4 levels. Strings longer than 32768 characters are cut and end in `…[truncated]` (the exporter keeps at most 20000 per attribute, §4.4), so attachments and long tool output do not push a snapshot past the 32 MiB `--payload` reads. It writes `{hook_event_name, session_id, cwd, opencode_version, session, messages, children: {<id>: {session, messages}}}` to `<state>/opencode-inbox/<session>-<event id>.json` (directory 700, file 600, exclusive create, so the copies of the plugin that several OpenCode locations load handle each event once). It then starts `<binary> hook opencode --payload <file>` detached, without waiting. If the binary cannot be started it deletes the file, and before each write it deletes snapshots in the directory older than 24 hours. A file is used instead of stdin because OpenCode run with `--standalone` exits as soon as the run ends, which could cut a pipe short.
- **The plugin never throws into OpenCode.** Every step catches its errors, and a dropped event subscription is reopened after 1 second.
- `hook opencode --payload` only reads files with a `.json` extension in a directory named `opencode-inbox`. It deletes the file after reading it and deletes snapshots older than 24 hours in the same directory. A file over 32 MiB is rejected with an error that says so. Without `--payload` it reads stdin like other tools.
- OpenCode has no session-end event (`Final` is never set). The service's environment is fixed when it starts, so `FLASHCAT_HOOK_*` overrides set later in a shell do not apply. Use the configuration file.

### 3.8 CodeBuddy

The file is `${CODEBUDDY_CONFIG_DIR:-~/.codebuddy}/settings.json`, in the Claude Code format (§3.1), with the events `Stop` and `SessionEnd`. CodeBuddy Code (the CLI) and the CodeBuddy IDE and VS Code / JetBrains plugins read the same user-level hooks.

## 4. OTLP output

Use pdata to build `ptrace.Traces`, convert it to `ptraceotlp.ExportRequest` protobuf, gzip it, and send it with `POST <endpoint>` and the headers `Content-Type: application/x-protobuf`, `Content-Encoding: gzip`, and `Authorization: Basic base64(key)`. The total timeout is 3 seconds. Success requires a 2xx response and `partial_success.rejected_spans == 0`. State advances only on success. All turns from one hook invocation go into a single request unless it exceeds 4 MiB, in which case it is split.

### 4.1 Resource (same for every request)

| Attribute | Value |
|---|---|
| `service.name` | The configured `app` (such as `coding-platform`). The page generates this value without hard-coding the tool name |
| `service.version` | Tool version (Claude Code `version`, Codex `cli_version`, Cursor `cursor_version`, Antigravity CLI `Language server version` from `<app dir>/cli.log`, OpenCode `opencode_version` from the plugin, CodeBuddy `version` in the hook payload; empty for the Antigravity app and IDE and for DeepSeek Harness, whose log has no version) |
| `telemetry.sdk.name` / `telemetry.sdk.version` | `flashcat-hook` / hook version |
| `flashcat.source` | `coding_agent` marks the data as coming from a coding agent. Probes also require it |
| `flashcat.tag.coding_tool` | `claude-code` / `codex` / `cursor` / `antigravity` / `deepseek-harness` / `opencode` / `codebuddy` |
| `host.name` | Hostname |

### 4.2 Attributes on every span (set these on each span, not on the resource)

| Attribute | Value |
|---|---|
| `gen_ai.agent.name` | `claude-code` / `codex` / `cursor` / `antigravity` / `deepseek-harness` / `opencode` / `codebuddy` (also used in subagent subtrees) |
| `gen_ai.conversation.id` | `Turn.SessionID` |
| `user.id` | `Turn.UserID` → configured `user` → `git config user.email` (run in `Turn.Cwd`) → empty |
| `flashcat.tag.repo` | `Turn.Repo`. If empty, use the remote URL of the Git repository at `Cwd` with the protocol and `.git` removed. If there is no remote, use the directory name |
| `flashcat.tag.git_branch` | `Turn.GitBranch` |

### 4.3 Span types

| Span | Name | Kind | Attributes |
|---|---|---|---|
| Turn (root) | `invoke_agent <tool>` | INTERNAL | `gen_ai.operation.name=invoke_agent`. `StatusError` and `StatusAborted` set status to ERROR and use `StatusMessage` as the message (`aborted` for an interruption) |
| Model call | `chat <model>` | CLIENT | `gen_ai.operation.name=chat`, `gen_ai.provider.name` (required), `gen_ai.request.model`, `gen_ai.response.model`, `gen_ai.response.id`, `gen_ai.response.finish_reasons`, `gen_ai.usage.input_tokens` (**includes cache reads and writes**), `gen_ai.usage.output_tokens`, `gen_ai.usage.cache_read.input_tokens`, `gen_ai.usage.cache_write.input_tokens`, `gen_ai.usage.reasoning.output_tokens`. **Omit `gen_ai.usage.total_tokens`**. When `ReportedCostUSD>0`, set `llm.cost.total` (in USD) |
| Tool call | `execute_tool <name>` | INTERNAL | `gen_ai.operation.name=execute_tool`, `gen_ai.tool.name`, `gen_ai.tool.call.id`. Set status to ERROR on failure |
| Subagent | `invoke_agent <type>` | INTERNAL | The corresponding tool span is the parent. Set `gen_ai.operation.name=invoke_agent` and `flashcat.tag.subagent=<type>`. Its Steps are its child spans |

Omit token attributes with a value of 0 (unknown ≠ 0). If either `input_tokens` or `output_tokens` is nonzero, write both. When `LLMCall.UsageInOtherCall=true`, Cursor reports tokens per turn and records the total usage on the last model call, leaving the other calls without their own usage. In this case, explicitly set `input_tokens=0`, `output_tokens=0`, and `flashcat.usage.aggregated=true`. This marks the call's usage as known and already included in the turn total on the last model call, rather than missing.

### 4.4 Content levels

| Level | What gets written |
|---|---|
| `none` (default) | No content |
| `no_tool_content` | `gen_ai.input.messages` (user input) and `gen_ai.output.messages` (final reply) on root and subagent spans, model call input and output messages (with arguments removed from tool_call and responses removed from tool_call_response), and `gen_ai.system_instructions` |
| `full` | Everything above plus tool arguments and results in model calls and `gen_ai.tool.call.arguments` and `gen_ai.tool.call.result` on tool spans |

Serialize messages as OTel GenAI JSON, `[{"role":"user","parts":[{"type":"text","content":"..."}]}]`. Truncate individual attribute values longer than 20,000 characters and set `flashcat.content_truncated=true` on the span.

### 4.5 IDs and timing

- `trace_id = sha256("<tool>|<SessionID>|<TurnKey>")[:16]`
- For `span_id`, the root uses `sha256(trace_id || "root")[:8]` and a Step uses `sha256(trace_id || "step|" + path)[:8]`. The path is the chain of Keys from the root to the Step (prefix Steps inside a subagent with the parent tool's Key). Resending the same turn produces the same IDs so the backend can deduplicate them.
- If the `TRACEPARENT` environment variable is valid, use its context as the root span's parent and use its trace ID. CodeBuddy turns ignore it (§5.7).
- If timing is missing, infer a Step's timing from adjacent Steps with a minimum duration of 1 ms. The root span covers all child spans.

### 4.6 Probe (`test` and the end of `install`)

Send one span named `flashcat-hook probe` with `flashcat.span.kind=onboarding_probe` and `gen_ai.agent.name=<most recently installed tool, or claude-code>`. It uses the resource in §4.1, including `flashcat.source=coding_agent`. The probe verifies connectivity to the ingest gateway and that the key is accepted.

### 4.7 Provider

Claude Code uses `anthropic`. Codex uses `openai` unless `session_meta.model_provider` is set to a nonempty value other than openai, in which case it uses that value. Antigravity maps `claude*` → `anthropic`, `gpt*`, `o1*`, `o3*`, and `o4*` → `openai`, and everything else (the Gemini family) → `google`. DeepSeek Harness maps its provider routes `deepseek-official` and `deepseek-account` (and an empty route) → `deepseek` and passes other route names (user-configured gateways) through. Cursor maps model names as follows. `claude*` → `anthropic`, `gpt*`, `o1*`, `o3*`, `o4*`, and `codex*` → `openai`, `gemini*` → `google`, `grok*` → `xai`, `deepseek*` → `deepseek`, and all others → `cursor`. OpenCode uses the message's `model.providerID` (such as `anthropic`, `deepseek`, `openrouter`, `github-copilot`, or `opencode` for OpenCode Zen), and `opencode` when it is empty. CodeBuddy routes every vendor through its own gateway, so the vendor is read from the model id (the part after the last `/`): the Cursor mapping above plus `glm*` → `zhipu`, `kimi*` / `moonshot*` → `moonshot_ai`, `hunyuan*` / `hy*` → `tencent`, `minimax*` → `minimax`, `qwen*` → `dashscope`, `doubao*` → `volcengine`, and all others, including aliases such as `default-model`, → `codebuddy`. The names follow the provider aliases of the Flashcat price table.

## 5. Parsers

### 5.0 Rules shared by the parsers

- **The first Collect skips historical turns.** When a session or rollout triggers a hook for the first time and has no entry in state, export only the turn that the current hook invocation ended. Mark earlier turns as sent and skip them. Without this rule, installing mid-session could put hundreds of turns in one request, which would keep timing out after 3 seconds and retrying without advancing state. If the initial export fails, `StateOnFailure` marks only the earlier turns as sent so the next invocation retries the current turn.
- **Stop ends the turn.** Claude Code writes `turn_duration` and Codex writes `task_complete` **after** the Stop hook runs. End the turn at Stop without waiting for the end record. Waiting would delay every turn by one hook invocation and leave the final turn unsent.
- Parsers write detailed messages to Go's standard-library `log`. The core routes them to `hook.log`.
- Keep the most recently exported turn in the read window. If more data arrives for it later (notification turns or partially written messages), resend it with the same IDs to replace the original. Cursor discards late events for turns already sent, so a reconstructed partial turn cannot overwrite a complete one (see §5.3).

### 5.1 Claude Code (`internal/claude`)

- Events are `Stop` (skip if `stop_hook_active=true`) and `SessionEnd` (`Final=true`).
- Read `transcript_path` incrementally by byte offset. Leave an incomplete last line for the next read. Treat a shorter file as rotation and reset.
- A turn starts with a `type=user` record containing human input (`origin.kind=="human"`, `promptSource=="typed"`, or `promptSource=="sdk"` for headless `claude -p` or the Agent SDK). Exclude `isCompactSummary` and `isMeta` records and records whose `message.content` consists entirely of `tool_result` entries. Set `TurnKey` to that line's `uuid` unless `promptId` is present, in which case use `promptId`.
- At Stop, a transcript ending in `end_turn` (or an API error) ends the turn (§5.0). If `turn_duration` has yet to be written, check for an agent call that returned `async_launched` and has no corresponding `task-notification`. If one exists, a background agent is still running. Defer export until Stop after the background agent completes or until `Final`. Mark interrupted turns and turns that end without `end_turn` as Aborted. Mark API errors as Error. Skip turns with neither model calls nor tool calls, such as `/model`.
- Merge lines with the same `message.id` into one model call Step (Key=`message.id`) and take usage once. Use `input = input_tokens + cache_read_input_tokens + cache_creation_input_tokens` and `reasoning` = `output_tokens_details.thinking_tokens` if present. The model is `message.model`, and the response ID is `message.id`. The end time is the last line's `timestamp`. The start time is the latest end time of any previous step in the same turn or subagent, including tool results and task-notification. For the first call, use the turn start time. The start time must be no later than the first line.
- Pair the assistant's `tool_use{id,name,input}` with a later user line containing `tool_result{tool_use_id,is_error,content}` (a missing `is_error` is treated as false). Start and End are the times on the tool_use and tool_result lines, respectively.
- Subagent files are `<transcript dir>/<sessionId>/subagents/agent-<id>.jsonl` and `agent-<id>.meta.json`. `meta.toolUseId` matches the parent agent tool call's `tool_use.id`. Parse each subagent file into Steps using the same rules. The entire file is one subagent run. Type is `meta.agentType`.
- Map `version` to `ToolVersion` and `cwd` and `gitBranch` to Turn.
- Skip unknown `type` values and log the count.

### 5.2 Codex (`internal/codex`)

- The event is `Stop`. Its payload contains `turn_id` and `transcript_path`, which points to the rollout file. At Stop, `task_complete` has yet to be written. End the turn using the `turn_id` from Stop and take Output from the last `final_answer`. Ignore the later `task_complete` event, which means `task_complete.error` is unavailable for these turns.
- Read the rollout (`{timestamp,type,payload}` per line) incrementally by byte offset.
- For the session, use `session_meta.payload.session_id` (the root session) as `SessionID`. `id` is the thread ID. Map `cli_version` to `ToolVersion`, `git.branch` / `git.repository_url` and `cwd` to Turn, and `base_instructions.text` to `SystemInstructions`.
- A turn runs from `event_msg/task_started` to `event_msg/task_complete` (OK) or `turn_aborted` (Aborted). `TurnKey` = `turn_id`, and model = the turn's `turn_context.payload.model`. Output = `task_complete.last_agent_message`, and Input is the first user message in the turn with a content type beginning with `user.` (the first `role=user` usually contains AGENTS.md or environment context, so it does not qualify as user input). Normalize `Repo` to `host/org/repo` by removing credentials, the protocol, and `.git`.
- Each `token_usage_record` (deduplicated by `payload.response_id`) produces one model call Step (Key = response_id). Take usage from `payload.usage`, including `input_tokens` (already includes cache tokens) and `output_tokens`. Map `cached_input_tokens` to cache_read, `cache_write_input_tokens` to cache_write, and `reasoning_output_tokens` to reasoning. The Step runs from the end of the previous model call (or turn start) to the record's `timestamp`. Older versions without `token_usage_record` fall back to `event_msg/token_count.info.last_token_usage`.
- Pair `response_item/function_call` and `custom_tool_call` with the corresponding `*_output` by `call_id`. Use `event_msg/item_completed` records for `CommandExecution` (exit_code, status, duration) and `McpToolCall` (`item.id == call_id`, `result.isError`) to fill in duration and outcome. Status `failed`/`declined` or exit_code≠0 means Error. A `custom_tool_call(exec)` runs a script that can execute many commands. Each exec call is one Step, timed from the call to its output. Count it as failed only when the output begins with `Script failed`, regardless of nonzero exit codes from individual commands. Tool errors include only the status word and omit tool output.
- For subagents, `SubAgentActivity(kind=started).id == spawn_agent.call_id`, and `agent_thread_id` identifies `*-<thread_id>.jsonl` in the same directory tree. Attach only subturns that **start within the parent turn's time window** to that spawn call. Attach subturns that start during a later parent turn to that turn's `send_message` / `followup_task` call. A Stop on the child rollout skips standalone export to avoid counting tokens twice. Forked subagents replay the parent session history (the parent's `session_meta`, in-progress parent turn, and `inherited_user_message`). Skip all of it.
- Skip unknown types and count them.

### 5.3 Cursor (`internal/cursor`)

The parser follows events observed in Cursor 3.29.9 (see `internal/cursor/testdata/` for field shapes). Session transcripts lack IDs, timing, usage, and tool results, so **the parser relies entirely on hook events**. Cloud and background agents skip user hooks, so their events are unavailable.

- **Routing (core).** If an event has `parent_agent_id` (subagent events and `subagentStart`/`subagentStop` on the parent session), use it as the state key and `SessionID`. Store subagent events in the parent session's state and put the parent session ID on the spans. Respond to events whose `conversation_id` / `session_id` starts with `draft-` (placeholder sessions for new conversations), then ignore them.
- For **nonterminal events** (`beforeSubmitPrompt`, `afterAgentResponse`, `postToolUse`, `postToolUseFailure`, and `subagentStop`, plus `subagentStart` and `afterAgentThought` if received), retain only the fields needed for parsing and append them to the stored event list in order of receipt (`Now`). Return the updated state for both outcomes (`StateOnSuccess = StateOnFailure = <state after appending>`) and produce no Turn. Ignore other events, such as `sessionStart` and `afterShellExecution`.
- **Deduplication.** Keep one `beforeSubmitPrompt` and one `stop` per generation, and one event per `tool_use_id` / `subagent_id`. For the remaining events, discard identical content received within 1 second. Each `afterAgentThought` arrives twice (one copy has a generation_id with a `-<n>-<4 chars>` suffix and a different model). Strip the suffix before comparing.
- **Turn assignment.** Assign parent session events to turn G by `generation_id`. Subagent events (`parent_agent_id != conversation_id`, with their own session and generation) belong to G when `parent_tool_call_id` matches the Task call's `tool_use_id` in G (= `subagentStop.subagent_id`). For events without `parent_tool_call_id` (thoughts), use a sibling event in the same session or generation, or `subagentStop.child_conversation_id`. If none matches (the turn was interrupted and neither Task's `postToolUse` nor `subagentStop` arrived), assign the event to the turn running at the time.
- **`stop`** ends the turn with `generation_id` = G and retries stored turns that have a stop event and whose last send failed. `TurnKey = generation_id`. Start is the `beforeSubmitPrompt` time. If absent, use the earliest event or tool start time and export as usual. End is the `stop` time. Status mappings are `completed` → OK, `aborted` → Aborted, and `error` → Error. Input = `prompt` and Output = the last `afterAgentResponse.text`. Map `user_email` to `UserID`, `cursor_version` to `ToolVersion`, and `workspace_roots[0]` to `Cwd`.
- **Tools.** Each `postToolUse` / `postToolUseFailure` produces one Step, with Key = CallID = `tool_use_id` (preserve embedded newlines). End is the receipt time and Start = End − `duration` (milliseconds, including fractions). Arguments = `tool_input` (JSON) and Result = `tool_output`. On failure, set Status to Error (Aborted if `is_interrupt=true`) and ErrorMessage to `failure_type` (a status word emitted at every content level). Put `error_message` in Result, which is emitted only at the `full` level.
- **Subagents** are attached to the Task call's Step. Type = `subagentStop.subagent_type` (default `subagent`), ID = `child_conversation_id` (default `subagent_id`), and Input = `task`. Use the Task Step's time window because `subagentStop` arrives after Task's `postToolUse`. Take Status from `subagentStop.status`. Steps are the subagent's tool and model call Steps. If the Task's `postToolUse` is missing after an interruption, synthesize a `Task` Step using timing from `subagentStop` (receipt time − `duration_ms`) or the subagent's events.
- **Model calls.** Cursor lacks per-call data, so split at tool boundaries. Create a Step with Key = `llm-<n>` for each of the following intervals. [Turn start → first tool start], each gap between adjacent tool blocks, and [last tool end → last `afterAgentResponse` (or `stop` if absent)]. Treat overlapping parallel tools and tools less than 500 ms apart as one block, since the gap is hook latency. Split subagent calls the same way within their own time windows. For the model, use `model_id` (or `model` if empty). For the parent turn, take it from `stop` / `afterAgentResponse` / `beforeSubmitPrompt` because the parent session's Task `postToolUse` and `subagentStop` carry the subagent's model. For a subagent, take it from its own events. Determine provider as in §4.7. The first call's input is the prompt (the task for a subagent). Later calls use the previous tool block's results. Output contains the next block's tool calls, with the reply as the last call's output.
- **Tokens.** The `input_tokens`, `output_tokens`, `cache_read_tokens`, and `cache_write_tokens` in `stop` are **totals for the whole turn** (fall back to `afterAgentResponse` if absent from `stop`). Attach them only to the final model call of the parent turn. Treat `input_tokens` as already including cache tokens and add `cache_read + cache_write` only if that sum is greater than the input token count. Map `estimated_cost.raw_cost_cents` to `ReportedCostUSD = cents/100` (this field is absent in 3.29.9). Subagent model calls have no token counts.
- **After sending.** On success, remove the turn's events, including subagent events, from state and record its generation, child generations, and Task call IDs for up to 64 turns. Discard later events for the same generation and duplicate `stop` events to prevent an incomplete turn with the same trace ID from overwriting the original. Also discard events from background subagents (Task returns immediately, `isBackground`) that occur after the parent turn is sent, so they are excluded from the next turn. On failure, `StateOnFailure` holds the event list with the stop event. The next `stop` or `sessionEnd` retries the failed turn along with new turns.
- **`sessionEnd` (`Final`).** Export turns with a stop event using their status and turns without one as Aborted (End is the time of their last event). Then delete the state file. Keep state if sending fails.
- **State limits.** Drop events older than 24 hours and keep at most 2,000. Truncate text fields to 20,001 characters (the core then truncates to 20,000 and marks the truncation). Once tool arguments and results exceed a combined 4 MiB, omit those fields from new events.
- The first Collect rule (§5.0) follows from how state is populated. Events from before installation are absent.

### 5.4 Antigravity (`internal/antigravity`)

The parser follows `agy` 1.5.x transcripts (see `internal/antigravity/testdata/`).

- The event is `Stop` (`hook agy`). `transcriptPath` points to `<app dir>/brain/<conversation id>/.system_generated/logs/transcript.jsonl`. Read the sibling `transcript_full.jsonl` when it exists: same steps, content not truncated. Each line is one step: `{step_index, source, type, status, created_at, ...}`.
- **Subagents are separate conversations.** Skip a Stop whose `rootConversationId` is set and differs from `conversationId`, and a transcript whose first step is a `SYSTEM_MESSAGE` from a `sender=<uuid>` (a parent's message). Their steps are nested under the parent's `invoke_subagent` call instead (below).
- **Turns.** A turn starts at a `USER_INPUT` step (`TurnKey = step-<step_index>`) and runs until the next one. Steps before the first `USER_INPUT` of a file form a turn of their own. The agent loop also restarts without user input (a background task or a subagent reporting back through a `SYSTEM_MESSAGE`), so the latest turn can grow after its Stop. State keeps the byte offset of the latest turn and its end offset when sent: every Collect reads from that offset, resends the latest turn with the same ids if it has grown, and sends the turns after it. A file shorter than what was read (`/rewind`) is read again as a first Collect.
- **Status.** For the turn the Stop ends, `terminationReason` decides: `USER_CANCELED` → Aborted, `ERROR` → Error (message `error`), `MAX_INVOCATIONS` / `MAX_FORCED_INVOCATIONS` / `MAX_TOKEN_BUDGET_EXCEEDED` → Error, others OK. Earlier turns are Error when they end on `ERROR_MESSAGE` steps or a `PLANNER_RESPONSE` with status `ERROR`, Aborted when they end on a canceled step. Its End is the Stop time; earlier turns end at their last step. Skip turns without model or tool calls.
- **Model calls.** Each `PLANNER_RESPONSE` is one Step (Key = `llm-<step_index>`), from its `created_at` to the next step's. `input_tokens` excludes cache reads: Input = `input_tokens + cache_read_tokens`, CacheRead = `cache_read_tokens`, Output = `output_tokens`. Model = `model`. Output messages are `thinking` (reasoning), `content` (text), and `tool_calls`. Input messages are the prompt, `SYSTEM_MESSAGE` texts, and the previous tool results. A `CHECKPOINT` step (compaction) is a model call too (Key = `compact-<step_index>`, ending at its `created_at`, using the latest model).
- **Tools.** The `tool_calls` (`{name, args}`, no id) of a `PLANNER_RESPONSE` are matched, in order, with the following `GENERIC` steps. CallID = `<planner step_index>-<n>`. Start is the result's `created_at`, End its `Completed At:` header line. Status `ERROR`/`INVALID` or a nonzero `exit_code` → Error, `CANCELED` → Aborted, `DONE`/`RUNNING` (moved to a background task) → OK. A call without a result is Aborted.
- **Subagents.** The result of `invoke_subagent` holds the child's `conversationId` and `logAbsoluteUri`. Read the child transcript (`logAbsoluteUri`, else `brain/<id>/` next to the parent's) and nest the steps created between the call and the end of the parent turn (for the latest turn, the Stop time). Type = `args.TypeName` (else `Role`), Input = `args.Prompt`. Subagents run asynchronously: what a child does after the parent's next `USER_INPUT` is not exported. Nesting goes up to 4 levels.
- Count steps that match nothing and log the count.

### 5.5 DeepSeek Harness (`internal/deepseek`)

The parser follows dsh 0.3 session logs, format version 4 (see `internal/deepseek/testdata/`).

- **Finding the log.** `<home>/sessions` where home is `dsh_home` from the payload, else `$DSH_HOME`, else `~/.dsh`. The log of a session is `<root>/--<projectKey(cwd at creation)>--/<encodeSegment(session_id)>/session.vN.jsonl[.zstd]`; take the highest N and ignore `*.tmp` and `session.lock`. Try `projectKey(payload cwd)` first, then scan every project directory (the session's cwd may have changed). `projectKey` and `encodeSegment` follow dsh: over UTF-16 units, `[A-Za-z0-9._-]` stay, `/`, `\`, and `:` become one `-` per run (projectKey only), anything else becomes `~XXXX`; the key is truncated to 251 characters and wrapped in `--`.
- **Reading.** A zstd log is a series of independent frames with content checksums: the header line, then one frame per durable batch of whole lines. Walk the frame structure (magic, frame header, block headers, checksum), decode each complete frame, and leave a torn last frame for the next read. A plain log (`compression: none`) leaves an unterminated last line. Line 1 is the header `{type:"session", version, id, createdAt, cwd, parentSession, origin, isSeeded, agentPreset}`, then events `{type, seq, time (unix ms, append time), data}`. In a seeded log (fork, rewind, side chat), skip events up to the last `session/end-seed` with `inherited: true`.
- **Waiting for the flush.** Stop fires before the turn's last events are on disk (dsh batches writes for 200 ms). For a `Stop`, re-read the log every 50 ms, for up to 2 seconds, until it holds a Stop `hook/invoked` without a later `hook/result` with its `handlerId` in the latest turn (the running hook), or an event later than the hook's receive time (a replayed event). After 2 seconds, export what is there.
- **Which turns.** A turn runs from `turn/start` to `turn/end` (`TurnKey = turn-<n>`). The Stop's turn is the latest turn that started before the hook's receive time. The turns right before it that ended without a Stop `hook/invoked` and without `completed` (errors and aborts skip Stop hooks) are sent with it, up to 10. **No state is kept**: the state directory may not be writable in dsh's sandbox, and a turn sent again keeps its ids. Skip a log whose header has `parentSession` (a subagent: its steps are nested in the parent) and events other than `Stop`.
- **Turn.** Start = `turn/start`, End = `turn/end`, else the last Stop `hook/invoked`. Status from `turn/end.reason.kind`: `completed` / `forked` → OK, `aborted` / `interrupted` → Aborted, `error` → Error (`error.message`), `max-tokens` / `blocked` → Error; a running turn is OK. Input = the first `user/message` with `source.kind == "user"`, Output = the last assistant text. SessionID = header `id`, Cwd = header `cwd`.
- **Model calls.** Each `assistant/message` is one Step (Key = `llm-<seq>`). Start = the latest `step/start`, `system/message`, `user/message`, `developer/message`, `request/header`, `request/context`, `model/selection`, or `llm/retry-started` before it; End = its `time`. `usage` (or the stream's `usage` chunk) is disjoint: Input = `inputTokens + cacheReadTokens + cacheWriteTokens`, plus CacheRead, CacheWrite, Output, Reasoning. Provider and ResponseModel come from `message.source`; RequestModel from the latest `request/header.config` / `request/context` / `model/selection`. Finish reasons from the stream's `finish` chunk: `stop`, `tool-calls` → `tool_calls`, `max-tokens` → `length`, `aborted` → `cancelled`, `error`. A failed `assistant/attempt` is a Step with finish reason `error` or `cancelled` and no usage. Input messages are the `user/message` texts (except `runtime-context` and `skill-catalog` injections) and tool results since the previous call. A compaction (`compaction/start` → `compaction/end`, provider, model and usage from `compaction/summary`) is a Step with Key `compact-<seq>`.
- **Tools.** `tool/call {callId, name, arguments}` is a Step (Key = `tool-<callId>`), paired with `tool/result` by `message.toolCallId`. End is the result's `time`, or the `finishedAt` of the call's `job/settled` (results commit in call order). `data.error` → Error (`code: reason`), Aborted for `ABORTED*` codes; `message.isError` → Error. A call without a result is Aborted.
- **Subagents.** A `subagent/catalog {childId, name}` links a call to a child session: the call whose `tool/result` has `meta {kind: "activation", name}` with the same name, else the `tool/call` logged right before the catalog (parallel calls are all logged before any child exists, so order alone can pick a later call). Read the child log (scan for `childId`), take its events from 1 second before the call to the end of the parent turn, and nest their Steps. Type = the child header's `agentPreset` (else `subagent`), Input = `arguments.prompt`, Status from the child's `turn/end`. Subagents run in the background: work after the parent turn ends is not exported. Nesting goes up to 4 levels.

### 5.6 OpenCode (`internal/opencode`)

Follows OpenCode 2.5.1 (`session.context` output, `SessionMessage.Info`). Field shapes were checked against the `session_message` / `session_part` rows of a local `opencode.db`. The input is the snapshot of §3.7; the parser reads no files.

- Skip a snapshot whose `session.parentID` is set. `SessionID` is `session_id`, `Cwd` is `session.location.directory`, and `ToolVersion` is `opencode_version`.
- **Turns.** Only `user`, `synthetic`, `assistant`, `compaction`, and `idle` messages take part (system notes, shell commands and agent/model/location switches are skipped). A `user` message after an `idle` (or the first one) starts a turn, `TurnKey` = its id. A `user` message sent while the agent is busy (before the idle) joins the running turn. A `synthetic` message after the idle (a subagent finished in the background and woke the parent up) and the parent's following steps and idle join the same turn. Messages before the first prompt (the window starts after a compaction) form a turn keyed `c:<first assistant id>` with an empty Input.
- **Completion.** A turn followed by another is complete. The newest is complete once its last message is an `idle` and none of its subagent sessions is due to wake it up: a child whose last message is not an `idle` (still running), or whose last idle is later than the turn's last idle (the parent will run again). An `interrupted` turn is not woken up and is complete at its idle. Status follows the last idle's `outcome`: `succeeded` → OK, `failed` → Error (`idle.error.message`, else the last assistant error), `interrupted` → Aborted. A turn closed by the next prompt without an idle is Aborted. Start and End cover the turn's messages and steps.
- **State.** Per TurnKey, a signature of the turn (message count, last message id, and the message count of its subagent sessions). A turn is sent when its signature changes, so a turn that grew (a wake-up) is re-sent with the same IDs and an unchanged one is not. The first-Collect rule (§5.0) marks every earlier complete turn of the snapshot as sent.
- **Failed deliveries.** The session keeps one pending entry, and a snapshot holds only the last 10 turns. While delivery fails, each new event merges the pending snapshot into its own before parsing (the pending messages it no longer has go in front, child sessions of both are kept), and a failure stores the merged snapshot as the pending entry. Turns that slid out of the window during an outage are sent when delivery works again. The state does not advance while delivery fails, so turns sent before the outage are not sent again. A merge that would exceed 32 MiB keeps only the new snapshot.
- **Model calls.** Each `assistant` message is one model call, Key = ResponseID = message id. Start = `time.created`, End = `time.completed` (else `streamed`, `firstToken`). Model = `model.id`, provider per §4.7, FinishReasons = [`finish`]. OpenCode's counts are disjoint, so `input_tokens = input + cache.read + cache.write`, `output_tokens = output + reasoning`, cache_read / cache_write / reasoning as given. `cost` (USD) is `ReportedCostUSD`. A `compaction` message that reports `tokens` and `model` is also a model call. The first call's input is the prompt; later calls use the previous call's tool results and any synthetic or queued user text in between.
- **Tools.** Each `tool` content part is one Step, Key = CallID = part `id`. Start = `time.ran` (else `created`), End = `time.completed`. Arguments = `state.input` (JSON), Result = the text of `state.content`. `completed` → OK, except `metadata.interrupted` → Aborted and a nonzero `metadata.exit` → Error `exit <n>`. `error` → Aborted when `metadata.interrupted` or `error.type == "aborted"`, otherwise Error with the first line of `error.message`. A tool still `streaming` / `running` when the execution ended is Aborted.
- **Subagents.** A tool part whose `state.metadata.sessionID` names a child in `children` gets a Subagent: Type = `input.agent` (else the child's assistant `agent`, else `subagent`), ID = the child session id, Input = `input.prompt`, Output = the child's last assistant text, Status from the child's last idle, Steps from the child's messages with the same rules (nested children recurse, up to 4 levels). The `subagent` tool returns as soon as the child starts, so the tool Step is widened to cover the child's run.

### 5.7 CodeBuddy (`internal/codebuddy`)

Follows `@tencent-ai/codebuddy-code` 2.191.3, read from its bundle (`LocalJsonlSessionStore`, the Agents SDK `AgentInputItem` types), so the field names come from the code. `internal/codebuddy/testdata` holds three recorded interactive sessions that end with `/exit`, one with `/cost` between two turns; their user prompts carry no `startsNewUserRequest`.

- Events are `Stop` and `SessionEnd` (`Final=true`). `transcript_path` is `~/.codebuddy/projects/<compressed cwd>/<sessionId>.jsonl`. It is read incrementally by byte offset like Claude Code's (§5.1), with the same state and resend rules.
- Each line is one item: `message` (`role` user / assistant, `content` a string or `input_text` / `output_text` parts), `function_call` (`callId`, `name`, `arguments` as a JSON string), `function_call_result` (`callId`, `status`, `output.text`), or `reasoning`. `timestamp` is epoch milliseconds. CodeBuddy's own items (`session-meta`, `turn-metrics`, `file-history-snapshot`, …) are skipped without logging; other unknown types are counted in the log.
- **Turns.** A turn starts at a user `message` that starts a new request: `providerData.startsNewUserRequest == true`, or, when that field is absent, not `providerData.isMeta`. Compaction summaries (`isCompactInternal`, `isCompacted`, `isSummary`, `agent == "compact"`), `isAdditionalData` and `skipRun` items never start a turn. A user message with `providerData.skipRun` is a local command record (`/exit` appends one with the finished turn's request id), a background task notice or an injected reminder: it does not move the turn's end time and does not make a sent turn count as grown. `TurnKey` = `providerData.conversationRequestId` (CodeBuddy sends the same id as the Stop `generation_id`), else the item id. A prompt with the running turn's key stays in it.
- **Completion.** Earlier turns are complete. The newest is complete on `SessionEnd`, or on a `Stop` whose `generation_id` is empty, equals its key, or matches no turn in the read window. A truncation retry fires Stop again for the same request; the turn is re-sent with the same IDs.
- **Trace IDs.** `TRACEPARENT` is ignored: CodeBuddy sets it to the context of its own request for the Stop hook (not always, and never for SessionEnd), and that request's spans are not exported to Flashcat. Honoring it would put a turn re-sent on SessionEnd in another trace and hang every root under a parent that never arrives. The trace ID is always the derived one (§4.5).
- **Model calls.** All output items of one model response share `providerData.messageId` and make one Step (Key = ResponseID = messageId). The response's last item carries the usage in `message.usage` (`input_tokens`, `output_tokens`, `cache_read_input_tokens`, `cache_creation_input_tokens`), else `providerData.usage` (`inputTokens`, `outputTokens`, `inputTokensDetails.cached_tokens`). **`input_tokens` already includes cache reads** (OpenAI semantics, and CodeBuddy's own context accounting uses it alone), so cache tokens are added only when they exceed it, as for Cursor. Reasoning = `outputTokensDetails.reasoning_tokens`. Model = `providerData.model` (RequestModel = `requestModelId`), provider per §4.7. Timing follows the Claude Code rule (§5.1): a call starts at the end of the previous step or the latest tool result and ends at its last item. `providerData.error` on a response makes the turn Error with its message.
- **Tools.** Pair `function_call` and `function_call_result` by `callId`. Start and End are their timestamps. `providerData.toolResult.isError` / `toolResult.error`, or a `status` other than `completed`, means Error. Items with `providerData.isReferenceRead` (UI notices with fresh call ids) are skipped.
- **Status.** A turn whose last item is a tool call or result (it never got a final reply) is Aborted. Output = the last assistant text, else the Stop's `last_assistant_message` for that request. `ToolVersion` = the payload's `version`. Items carry no git branch, so `GitBranch` stays empty.
- **Subagents.** The `Agent` call's result carries `providerData.toolResult.subAgent` (`sessionId` such as `agent-<id>`, `role` = agent type, `mode` attached / background). The child transcript is `<transcript dir>/<sessionId>/subagents/<child sessionId>.jsonl`; when the descriptor is missing, `agent-*.meta.json` (or its `meta`) with `parentToolCallId == callId` names it. The whole child file is one subagent run: Type = `role`, else the call's `subagent_type` argument, else `general-purpose`; Input = its first user message. Nested agents recurse up to 4 levels. A background subagent's work after the parent turn was sent is not re-sent.
- The CodeBuddy IDE runs the same hooks, but its transcript format is unverified. A transcript the parser cannot read produces no turns.

## 6. Releasing

- Use the tag `hook-vX.Y.Z`. The repository contains multiple languages, so releases do not use `releases/latest`.
- `scripts/release.sh <version>` cross-compiles for `darwin/{amd64,arm64}`, `linux/{amd64,arm64}`, and `windows/{amd64,arm64}` (`CGO_ENABLED=0 -trimpath -ldflags "-s -w -X main.version=<version>"`). It names the artifacts `flashcat-hook_<os>_<arch>[.exe]`, generates `SHA256SUMS`, and generates `install.sh` / `install.ps1` from templates with the default URL `https://github.com/flashcatcloud/flashcat-genai-otel/releases/download/hook-v<version>`. Output goes to `dist/hook-v<version>/`.
- `install.sh <tool> [install args...] [--base-url <base url>]` accepts an **unversioned** base URL in `--base-url` and appends `/hook-v<version>/`. It detects the platform with `uname -s/-m` (Darwin/Linux, x86_64/amd64/arm64/aarch64), downloads the binary and `SHA256SUMS`, and verifies the checksum (`shasum -a 256` or `sha256sum`). It places the binary in `~/.flashcat/bin/`, runs `chmod +x`, then runs `exec flashcat-hook install <tool> ...`. It uses only POSIX sh.
- `install.ps1` follows the same logic and accepts `-Tool -Endpoint -Key -App [-Content] [-User] [-BaseUrl]`. The page calls it with `& ([scriptblock]::Create((irm '<url>/install.ps1'))) -Tool claude -Endpoint ...`. **Untested on a Windows machine.**
- `.github/workflows/hook-release.yml` runs `release.sh` and uploads the release assets when a `hook-v*` tag is pushed.
