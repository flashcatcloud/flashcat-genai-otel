# DeepSeek Harness session log fixtures

Derived from the session fixtures of
[deepseek-harness](https://github.com/deepseek-ai/deepseek-harness) at commit
`bb6cdc38` (release `dsh-0.3.0-rc.1`), MIT licensed (notice below). They are
plain JSONL (`compression: none`); the tests lay them out as
`<dsh home>/sessions/--<project key>--/<session id>/session.v4.jsonl.zstd`
and compress them into one zstd frame per batch of 4 events, as dsh writes
them.

| File | Source | What it covers |
|---|---|---|
| `bash-tool.jsonl` | `snapshots/sdk/bash-tool/session.v4.jsonl` | one turn, two steps: a `bash` call with `job/registered` / `job/settled`, usage with cache reads and reasoning |
| `hook-stop.jsonl` | `snapshots/session/hook-cc-stop-continue/session.v4.jsonl` | a Stop hook that blocks once: two `hook/invoked` / `hook/result` pairs in turn 1, the injected `hooks-claude-code` message, `turn/end` last |
| `subagent-parent.jsonl`, `subagent-child.jsonl` | `snapshots/sdk/subagent-spawn-in-process/session.v4.jsonl`, `session.1.v4.jsonl` | a `subagent` call, `subagent/catalog.childId`, the child log (`parentSession`, `origin: subagent`, no usage) |
| `turns.jsonl` | `packages/experimental/webworker-runtime/tests/fixtures/vfs-example/home/sessions/--dsh-workspace--/preview-turn-spacing/session.v4.jsonl` | three turns: turn 1 completed after a passing Stop hook, turn 2 failed (no Stop), turn 3 waiting on its running Stop hook (`hook/invoked` without `hook/result`, no `turn/end`) |

## Changes from the sources

The script is not committed; these are all the changes:

- Snapshot fixtures carry no envelope `seq` / `time`. `seq` is the row index
  after the header. `time` is synthetic and agrees with the recorded stream
  times: the first row is 200 ms (subagent child: 30 ms) before the first
  recorded time, rows are 3 ms apart, an `assistant/message` row is 1 ms
  after its last stream record, and `job/registered` / `job/settled` rows
  are at the job's `startedAt` / `finishedAt`. The header's `createdAt` is
  1 ms before the first row.
- Placeholders: `{{session:1}}` / `{{session:2}}` became `session-bash`,
  `session-stop`, `session-parent` and `session-child`; `{{cwd}}` became
  `/work/demo`; `{{message:N}}` became `msg-N`; `{{id:N}}` became `job-N`.
  `{{system}}` and `{{tools}}` are kept.
- The subagent child was recorded separately: all its recorded times are
  shifted so that the first one is 40 ms after the parent's `tool/call`,
  and the parent's rows after
  `subagent/catalog` are moved after the child's last row. The catalog's
  `childCreatedAt` matches the child header.
- `turns.jsonl`: the header id and cwd are `session-turns` and `/work/demo`,
  rows are 250 ms apart, assistant messages get a `deepseek-official` /
  `deepseek-v4-pro` source and a usage, the Stop hook rows above are
  inserted, turn 2 ends with `{"kind":"error"}`, and turn 3's `turn/end` is
  replaced by a `hook/invoked`.

## License of the source fixtures

```
MIT License

Copyright (c) 2026 DeepSeek

Permission is hereby granted, free of charge, to any person obtaining a copy
of this software and associated documentation files (the "Software"), to deal
in the Software without restriction, including without limitation the rights
to use, copy, modify, merge, publish, distribute, sublicense, and/or sell
copies of the Software, and to permit persons to whom the Software is
furnished to do so, subject to the following conditions:

The above copyright notice and this permission notice shall be included in all
copies or substantial portions of the Software.

THE SOFTWARE IS PROVIDED "AS IS", WITHOUT WARRANTY OF ANY KIND, EXPRESS OR
IMPLIED, INCLUDING BUT NOT LIMITED TO THE WARRANTIES OF MERCHANTABILITY,
FITNESS FOR A PARTICULAR PURPOSE AND NONINFRINGEMENT. IN NO EVENT SHALL THE
AUTHORS OR COPYRIGHT HOLDERS BE LIABLE FOR ANY CLAIM, DAMAGES OR OTHER
LIABILITY, WHETHER IN AN ACTION OF CONTRACT, TORT OR OTHERWISE, ARISING FROM,
OUT OF OR IN CONNECTION WITH THE SOFTWARE OR THE USE OR OTHER DEALINGS IN THE
SOFTWARE.
```
