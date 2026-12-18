# Antigravity transcript fixtures

Real Antigravity CLI transcripts (agy 1.5.30, macOS), sanitized. They keep the
`brain/<conversation id>/.system_generated/logs/transcript_full.jsonl` layout so
that subagent lookup by conversation id under the app directory is exercised.

| Conversation | What it covers |
|---|---|
| `82ba2d72-…` | root conversation, one turn: planner responses with parallel tool calls, `invoke_subagent` called at step 18 (`TypeName: research`) with its result at step 26, then repeated `manage_subagents` polling |
| `b688ac8c-…` | that subagent: starts with a `SYSTEM_MESSAGE` carrying `sender=<parent id>`, ends `CANCELED` |
| `dfbb38c6-…` | four turns (`USER_INPUT` at steps 0, 29, 67, 88): background tasks (`RUNNING` at 53 and 102), async `SYSTEM_MESSAGE` continuations (55, 58, 104), `ERROR_MESSAGE` runs (85–87, 89–95) |

## Sanitization

Every line was decoded and re-encoded with these rules (the script is not
committed; the rules below are complete):

- **Kept as is**: `step_index`, `source`, `type`, `status`, `created_at`,
  `model`, all numbers (`input_tokens`, `cache_read_tokens`, `output_tokens`,
  `exit_code`), tool call `name`s, the `TypeName` argument of
  `invoke_subagent`, non-string tool arguments, and the `Created At:` /
  `Completed At:` header lines of `GENERIC` results.
- **Replaced by placeholders** `[<kind>:<n>]` (the same original text always
  maps to the same placeholder): user prompts (`prompt`, still wrapped in
  `<USER_REQUEST>`; `<ADDITIONAL_METADATA>` reduced to `[metadata]`), planner
  text (`text`), `thinking`, `error`, string tool arguments and JSON-encoded
  non-scalar arguments (`arg`), `GENERIC` result bodies (`result`), background
  task descriptions (`task`), and `SYSTEM_MESSAGE` bodies (`message` after
  `content=`, otherwise `system`; the `<SYSTEM_MESSAGE>` tags and the
  `[Message] … sender=<id>` prefix are kept).
- **Rewritten**: `invoke_subagent` results keep the child `conversationId`;
  `logAbsoluteUri` and `workspaceUris` point under `file:///tmp/redacted/`, so
  the parser falls back to `<app dir>/brain/<id>/…`. `media` URIs become
  `file:///tmp/redacted/media.png` (MIME type kept).

Check after regenerating: the files must not contain home directory paths,
user names, repository or company names, or e-mail addresses.
