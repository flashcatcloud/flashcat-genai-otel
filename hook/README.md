# flashcat-hook

Send Claude Code, Codex, Cursor, Antigravity (agy), DeepSeek Harness (dsh), OpenCode, and CodeBuddy sessions to Flashcat for AI agent observability. At the end of each turn, a hook reads the coding tool's local session transcript (hook events for Cursor, the session log for DeepSeek Harness, a session snapshot from the flashcat plugin for OpenCode), creates spans using OTel GenAI semantic conventions, and sends them to the Flashcat ingest gateway over OTLP. The standalone binary runs without Node.js or Python.

> The Claude Code, Codex, Cursor, Antigravity, DeepSeek Harness, OpenCode, and CodeBuddy parsers are integrated. Cursor capture is limited to agents running in the local IDE or CLI because cloud and background agents skip user hooks. Antigravity subagents run as separate conversations; their steps are nested under the parent's `invoke_subagent` call, and only the part that finishes before the parent's next prompt is captured. DeepSeek Harness runs hooks only through its experimental `hooks-claude-code` plugin, which you install and mount in your dsh profile (see below); dsh background subagents are captured up to the end of the parent turn. OpenCode support covers OpenCode 2.x (`@opencode/cli`); OpenCode 1.x (`opencode-ai`) uses another plugin API and is not supported. The CodeBuddy parser was written from the CodeBuddy Code 2.191 bundle without a recorded session, and the CodeBuddy IDE's transcript format is unverified.

## Installation

Copy the installation command from “Connect Claude Code, Codex, and other coding tools” on the onboarding page. It looks like this.

```bash
curl -fsSL https://github.com/flashcatcloud/flashcat-genai-otel/releases/download/hook-v<version>/install.sh | sh -s -- \
  claude --endpoint https://<gateway>/v1/traces --key <keyID:secret> --app coding-<name>
```

- The first argument selects the tool: `claude`, `codex`, `cursor`, `agy`, `dsh`, `opencode`, or `codebuddy`. All tools can share an application and are distinguished by `agent_name` (`agy` reports as `antigravity`, `dsh` as `deepseek-harness`).
- `--content none|no_tool_content|full` sets the content level. The default is `none` (see below).
- `--user <email>` sets the user identifier. If omitted, it defaults to `git config user.email` (the signed-in email for Cursor).
- `--base-url <url>` sets the **unversioned base URL** for downloads. The script appends `/hook-v<version>/`. For networks in China or internal networks, an administrator can configure this in settings and the onboarding page will include it automatically.

The script detects the OS and CPU (macOS / Linux, x86_64 / arm64), downloads the binary and `SHA256SUMS`, verifies the checksum, places the binary at `~/.flashcat/bin/flashcat-hook`, and runs `flashcat-hook install <tool> ...`.

Windows (**untested on a Windows machine**)

```powershell
& ([scriptblock]::Create((irm 'https://github.com/flashcatcloud/flashcat-genai-otel/releases/download/hook-v<version>/install.ps1'))) `
  -Tool claude -Endpoint https://<gateway>/v1/traces -Key <keyID:secret> -App coding-<name>
```

If you already have the binary, run `flashcat-hook install claude --endpoint ... --key ... --app ...` directly. Rerunning the command overwrites the configuration without adding duplicate hooks. When installing for a second tool, you can omit arguments you already configured.

### After installation

| Tool | Action |
|---|---|
| Claude Code | Restart Claude Code. Only newly opened sessions load the new hooks |
| Codex | Run `/hooks` in Codex and trust the Flashcat hook. **Trust the hook again after upgrading flashcat-hook.** `codex exec` silently skips untrusted hooks |
| Cursor | Cursor watches `~/.cursor/hooks.json` and reloads it automatically. If the hook fails to load, quit Cursor completely and reopen it |
| Antigravity | Restart agy. The Antigravity app and IDE read the same `~/.gemini/config/hooks.json`, so reopening them is enough. Run `/hooks` in agy to confirm the `flashcat` Stop hook is loaded |
| DeepSeek Harness | Install the hook bridge into each profile you use and mount it, then restart dsh (installation prints both steps with your paths; `web` below is an example profile) |
| OpenCode | OpenCode 2.x loads the new plugin automatically. If nothing arrives, run `opencode service restart` |
| CodeBuddy | Restart CodeBuddy. Only newly opened sessions load the new hooks. The CodeBuddy IDE and the VS Code / JetBrains plugins read the same hooks |

For DeepSeek Harness, `install dsh` writes `${DSH_HOME:-~/.dsh}/hooks.json`. dsh reads it only through the experimental `@deepseek-ai/dsh-hooks-claude-code` plugin. The plugin must have the same version as dsh, so the command reads it from `dsh --version`. The packages' npm `latest` tag is an older release that dsh 0.3 rejects:

```bash
v=$(dsh --version) && dsh plugin --profile web add "@deepseek-ai/dsh-hooks-claude-code@$v" "@deepseek-ai/dsh-hook-protocol@$v"
```

In PowerShell: `$v = dsh --version; dsh plugin --profile web add "@deepseek-ai/dsh-hooks-claude-code@$v" "@deepseek-ai/dsh-hook-protocol@$v"`.

Then edit `~/.dsh/profiles/web/cordis.patch.yml`. In a new profile this file holds only comments and a `[]` line: replace the `[]` with the lines below, because dsh fails to parse a list appended after it. If the file already has entries, add these after them. If the profile already mounts `hooks-claude-code`, point its `configPath` at this file instead.

```yaml
- insert:
    - id: hooks-claude-code
      name: '@deepseek-ai/dsh-hooks-claude-code'
      config:
        configPath: /Users/<you>/.dsh/hooks.json
```

## Installation changes

| File | Changes |
|---|---|
| `~/.config/flashcat/hook.json` (Windows: `%APPDATA%\flashcat\hook.json`) | Endpoint, key, application name, content level, user, and enable switch. Permissions are 600 |
| `${CLAUDE_CONFIG_DIR:-~/.claude}/settings.json` | Appends a `<absolute path to binary> hook claude` entry **to the end** of each of the `hooks.Stop` and `hooks.SessionEnd` arrays |
| `${CODEX_HOME:-~/.codex}/hooks.json` | Appends a `... hook codex` entry to `hooks.Stop`. It leaves `config.toml` intact |
| `~/.cursor/hooks.json` | Appends a `{"command": "... hook cursor"}` entry to each of `beforeSubmitPrompt`, `afterAgentResponse`, `postToolUse`, `postToolUseFailure`, `subagentStop`, `stop`, and `sessionEnd`. If the file is missing, it creates it with `"version": 1` |
| `~/.gemini/config/hooks.json` | Adds a hook named `flashcat` with one `Stop` entry `{"type": "command", "command": "... hook agy", "timeout": 10}`. Other named hooks are left intact |
| `${DSH_HOME:-~/.dsh}/hooks.json` | Appends a `... hook dsh` entry with a 10-second timeout to `hooks.Stop` (Claude Code format). With a custom `DSH_HOME`, the command also passes `--dsh-home <dir>`, because dsh hides `DSH_*` variables from hooks. Installation does not touch dsh profiles |
| `${OPENCODE_CONFIG_DIR:-~/.config/opencode}/plugins/flashcat-hook/server.js` | Writes the flashcat plugin (owned by flashcat-hook, rewritten on reinstall, deleted on uninstall). At the end of each execution it writes a session snapshot to `<state>/opencode-inbox/` and runs `... hook opencode --payload <file>`, which deletes it. `opencode.json` is left intact |
| `${CODEBUDDY_CONFIG_DIR:-~/.codebuddy}/settings.json` | Appends a `... hook codebuddy` entry to `hooks.Stop` and `hooks.SessionEnd`, as for Claude Code |

- Installation appends entries to the original file, preserving its formatting and existing hooks in their original order. Codex tracks trust by array position. Before editing, installation copies the original file to `<file>.bak-<YYYYmmddHHMMSS>`.
- If the file is a symbolic link (for example, when managed by a dotfiles setup), installation edits the target and preserves the link.
- If the binary path changes, for example after reinstalling elsewhere, installation updates the Flashcat hook command in place.
- Installation writes the key only to `hook.json`.

## Content levels

| Level | Content sent |
|---|---|
| `none` (default) | Structure, duration, model, token counts, tool names, and success or failure only |
| `no_tool_content` | Also includes user input, final replies, and model call input and output messages with tool arguments and results removed |
| `full` | Also includes tool arguments and results |

Individual attributes longer than 20,000 characters are truncated, and the span includes `flashcat.content_truncated=true`.

## Exported data

Each turn produces one trace. Under the root span `invoke_agent claude-code` are model calls (`chat <model>`, with token counts, cached token counts, and provider) and tool calls (`execute_tool <tool name>`). A subagent appears as `invoke_agent <type>` under the corresponding tool span. Each span carries the session ID, `user.id`, repository (`flashcat.tag.repo`, taken from the Git remote URL), and branch. Trace and span IDs are derived deterministically from the session and turn, so resending a turn produces no duplicates.

- **When turns are sent.** Claude Code sends each turn when it ends (`Stop`). If background agents are still running, it waits until all have reported back or sends the turn when the session ends (`SessionEnd`). OpenCode sends a turn when its execution ends; when a subagent it started is still running, the turn is sent after the subagent wakes the parent up and the parent goes idle again (or when the next prompt starts). A compaction in the middle of an OpenCode turn drops the steps before it, because the plugin API returns only messages after the last compaction.
- **Installation during an active session.** The first hook invocation sends only the most recent turn. Earlier turns are skipped.
- **Retries.** A send failure leaves the session's progress unchanged. The next hook invocation for that session resends the failed turn along with any new turns. Failed events are also saved in `pending/` under the state directory. After a successful send, a hook invocation from **any** session replays these events in chronological order for up to about 2 seconds. Replay stops on failure, and consecutive failures increase the retry delay. This preserves single-turn sessions such as `codex exec` and `claude -p`. Events older than 7 days or with 50 failed attempts are dropped and logged. `status` shows the number of pending events.
- **Effect on coding tools.** The `hook` subcommand always exits with code 0 and logs any errors. Its total timeout is 3 seconds.

## Commands

| Command | Description |
|---|---|
| `flashcat-hook status [--json]` | Shows the configuration (with the key masked), hook registration for each tool, the time and result of the last export, and the log path |
| `flashcat-hook test` | Sends a test probe using the current configuration. Exits with 0 on success or 1 on failure. A successful probe lights up “Ingest gateway” on the onboarding page |
| `flashcat-hook uninstall <tool> [--purge]` | Removes only the Flashcat hook entries (for OpenCode, the plugin). The configuration is kept because other tools may still use it. `--purge` also deletes the configuration and state directory |
| `flashcat-hook version` | Shows the version |

## Environment variables

`FLASHCAT_HOOK_ENDPOINT`, `FLASHCAT_HOOK_KEY`, `FLASHCAT_HOOK_APP`, `FLASHCAT_HOOK_CONTENT`, and `FLASHCAT_HOOK_USER` can supply `install` arguments and also override the configuration file at runtime, which is useful in CI. `FLASHCAT_HOOK_DISABLED=1` disables export. When the `TRACEPARENT` environment variable is valid, the root span of each turn is attached to the caller's trace. CodeBuddy turns ignore it, because CodeBuddy sets it to its own request context for some hook events only.

## Local files

| Purpose | macOS / Linux | Windows |
|---|---|---|
| Configuration | `$XDG_CONFIG_HOME/flashcat/hook.json`, defaults to `~/.config/flashcat/hook.json` | `%APPDATA%\flashcat\hook.json` |
| State, locks, and logs | `$XDG_STATE_HOME/flashcat-hook/`, defaults to `~/.local/state/flashcat-hook/` | `%LOCALAPPDATA%\flashcat-hook\` |
| Binary | `~/.flashcat/bin/flashcat-hook` | `%USERPROFILE%\.flashcat\bin\flashcat-hook.exe` |

`hook.log` records one line per hook invocation with the tool, event, number of turns sent, duration, and error. It rotates to `hook.log.1` above 5 MB.

## Troubleshooting

1. **Start with `flashcat-hook status`.** Check whether the hook is registered, the configuration is complete, and the last export succeeded.
2. **The connectivity test fails.** `flashcat-hook test` prints the HTTP status code and reason. For 401 or 403, check the key. For connection failures, check the endpoint and network (proxy or internal network).
3. **The turn ended but no data appeared in Flashcat.**
   - Look for the invocation in `hook.log`. A missing entry means the tool skipped the hook. Restart Claude Code, agy, or dsh, or fully restart Cursor. In agy, `/hooks` lists the loaded hooks. In dsh, check that the profile you launch mounts `hooks-claude-code` with this `configPath`. In Codex, use `/hooks` to trust the hook, and do so again after an upgrade. `codex exec` silently skips untrusted hooks.
   - If there is an entry with `turns=0`, the turn is still waiting for a background agent or contained no model call (for example, a local slash command).
   - If there is an `error=` field, follow the error message. An error starting with `send:` indicates a send failure and is retried automatically on the next invocation.
4. **user_id is empty.** Set `git config --global user.email` or pass `--user` at installation time.
5. **Temporarily disable export** with `export FLASHCAT_HOOK_DISABLED=1`. To remove the hook entirely, use `flashcat-hook uninstall <tool>`.
6. **DeepSeek Harness sandbox.** dsh runs hooks in its `workspace-write` sandbox, where `~/.local/state` may not be writable. The hook then keeps its state and `hook.log` under `$TMPDIR/flashcat-hook-<uid>/flashcat-hook/`, and `status` shows that directory. Under Linux bwrap that temp directory is discarded after each hook, so failed sends are not retried later.
7. **Windows.** The binary and `install.ps1` are available. Testing on a Windows machine is still pending. Paths containing spaces are quoted in the hook command. How the tools execute that command remains unverified.

## Development

```bash
cd hook
GOTOOLCHAIN=local go test -race ./...
GOTOOLCHAIN=local go vet ./...

# Convert a session transcript to the OTLP JSON that would be sent (hidden development command, sends nothing).
go run ./cmd/flashcat-hook export claude --transcript ~/.claude/projects/<project>/<session>.jsonl --content none --out /tmp/out.json

# Release artifacts in dist/hook-v<version>/ (6 binaries, install.sh, install.ps1, SHA256SUMS)
sh scripts/release.sh 0.1.0
```

When a `hook-vX.Y.Z` tag is pushed, `.github/workflows/hook-release.yml` runs `release.sh` and uploads the release assets. See [CONTRACT.md](CONTRACT.md) for data structures and parsing rules and the `testdata/README.md` files under `internal/claude/`, `internal/antigravity/`, and `internal/deepseek/` for how the test data was masked or derived.
