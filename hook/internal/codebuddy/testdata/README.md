# CodeBuddy Code transcript fixtures

Recorded with `@tencent-ai/codebuddy-code` 2.191.3 in interactive mode, on a
custom DeepSeek model from `models.json`. Each session ends with `/exit`.

| File | What it covers |
|---|---|
| `cost-between-turns.jsonl` | two turns with `/cost` between them. `/cost` appended three user messages with `skipRun: true` and the first turn's `conversationRequestId` (lines 9–11: the caveat, `<command-name>`, `<local-command-stdout>`). The Stop hooks read lines 1–7 and 1–14 |
| `exit-after-reply.jsonl` | the Stop hook read the transcript after the reply (lines 1–4). `/exit` then appended a user message with `skipRun: true` and the same `conversationRequestId` (line 8), 10.6 s after the reply |
| `exit-late-reply.jsonl` | the Stop hook read the transcript after the reasoning item (lines 1–5), before the assistant message with the usage (line 7) was written. `/exit` then appended the same `skipRun` message (line 9), 8.35 s after the reply |

## Changes from the recordings

- `cwd` was replaced with `/work/demo`. Nothing else was changed.
