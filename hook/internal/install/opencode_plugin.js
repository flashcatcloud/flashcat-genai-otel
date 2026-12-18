// flashcat-hook plugin for OpenCode 2.x: sends every turn to Flashcat AI Agent observability.
// Written by `flashcat-hook install opencode`; `flashcat-hook uninstall opencode` removes it. Do not edit.
// Runs: @COMMAND@
//
// At the end of each execution it reads the session through the plugin API (its recent turns and the subagent
// sessions they started), writes that to a private file and starts flashcat-hook, which sends the turn and deletes
// the file. It never throws into OpenCode and never waits for flashcat-hook.
import { spawn } from "node:child_process"
import { mkdirSync, readdirSync, statSync, unlinkSync, writeFileSync } from "node:fs"
import { join } from "node:path"

const BIN = @BIN@
const INBOX = @INBOX@
const TURN_END = ["session.execution.succeeded", "session.execution.failed", "session.execution.interrupted"]
// Turns sent per execution: earlier turns went out when they ended.
const MAX_TURNS = 10
const MAX_DEPTH = 4
// Message types flashcat-hook groups into turns (turnTypes in internal/opencode).
const TURN_TYPES = new Set(["user", "synthetic", "assistant", "compaction", "idle"])
// Longer strings are cut in the snapshot. The exporter keeps at most 20000 characters per attribute anyway, and
// attachments or long tool output could otherwise push a snapshot past the 32 MiB flashcat-hook reads.
const MAX_STRING = 32768
// Snapshots no flashcat-hook run picked up (it could not start) are removed after a day, as the hook does.
const INBOX_MAX_AGE = 24 * 60 * 60 * 1000

const safe = (s) => String(s).replace(/[^A-Za-z0-9_.-]/g, "_").slice(0, 80)
const cut = (_, v) => (typeof v === "string" && v.length > MAX_STRING ? v.slice(0, MAX_STRING) + "…[truncated]" : v)

function sweep(now) {
  let names
  try {
    names = readdirSync(INBOX)
  } catch {
    return
  }
  for (const name of names) {
    if (!name.endsWith(".json")) continue
    const file = join(INBOX, name)
    try {
      if (now - statSync(file).mtimeMs > INBOX_MAX_AGE) unlinkSync(file)
    } catch {}
  }
}

// recent keeps the last MAX_TURNS turns. It cuts only where flashcat-hook starts a turn (a user message
// after an idle, or with no turn open), never at a prompt queued into a running turn: the rest of that
// turn would get the queued prompt's id as its key and be sent again as a new turn.
function recent(messages) {
  if (!Array.isArray(messages)) return []
  const starts = []
  let last = "" // type of the last message of the open turn
  for (let i = 0; i < messages.length; i++) {
    const type = messages[i] && messages[i].type
    if (!TURN_TYPES.has(type)) continue
    if (type === "user" && (last === "" || last === "idle")) starts.push(i)
    else if (last === "" && type !== "assistant") continue
    last = type
  }
  return starts.length > MAX_TURNS ? messages.slice(starts[starts.length - MAX_TURNS]) : messages
}

function childIDs(messages) {
  const ids = []
  for (const m of messages) {
    if (!m || m.type !== "assistant" || !Array.isArray(m.content)) continue
    for (const p of m.content) {
      const id = p && p.type === "tool" && p.state && p.state.metadata && p.state.metadata.sessionID
      if (typeof id === "string" && id) ids.push(id)
    }
  }
  return ids
}

async function collectChildren(ctx, messages, children, depth) {
  if (depth >= MAX_DEPTH) return
  for (const id of childIDs(messages)) {
    if (children[id]) continue
    const [session, msgs] = await Promise.all([
      ctx.session.get({ sessionID: id }).catch(() => null),
      ctx.session.context({ sessionID: id }).catch(() => []),
    ])
    children[id] = { session, messages: Array.isArray(msgs) ? msgs : [] }
    await collectChildren(ctx, children[id].messages, children, depth + 1)
  }
}

async function handle(ctx, ev) {
  const sessionID = ev.data && ev.data.sessionID
  if (!sessionID) return
  const session = await ctx.session.get({ sessionID })
  if (!session || session.parentID) return // subagent sessions go out with their parent
  const messages = recent(await ctx.session.context({ sessionID }))
  const children = {}
  await collectChildren(ctx, messages, children, 0)
  const payload = {
    hook_event_name: ev.type,
    session_id: sessionID,
    cwd: (session.location && session.location.directory) || (ctx.location && ctx.location.directory) || "",
    opencode_version: (ctx.app && ctx.app.version) || "",
    session,
    messages,
    children,
  }
  mkdirSync(INBOX, { recursive: true, mode: 0o700 })
  sweep(Date.now())
  const file = join(INBOX, `${safe(sessionID)}-${safe(ev.id || Date.now())}.json`)
  try {
    // wx: each OpenCode location loads its own copy of the plugin; the first to write the event wins.
    writeFileSync(file, JSON.stringify(payload, cut), { mode: 0o600, flag: "wx" })
  } catch {
    return
  }
  const child = spawn(BIN, ["hook", "opencode", "--payload", file], { stdio: "ignore", detached: true, windowsHide: true })
  child.on("error", () => {
    // flashcat-hook did not start (moved or deleted without uninstall): nothing will read the snapshot.
    try {
      unlinkSync(file)
    } catch {}
  })
  child.unref()
}

export default {
  id: "flashcat-hook",
  async setup(ctx) {
    const ac = new AbortController()
    ;(async () => {
      while (!ac.signal.aborted) {
        try {
          for await (const ev of ctx.event.subscribe({ types: TURN_END, signal: ac.signal })) {
            if (ev && TURN_END.includes(ev.type)) handle(ctx, ev).catch(() => {})
          }
        } catch {}
        if (!ac.signal.aborted) await new Promise((r) => setTimeout(r, 1000))
      }
    })().catch(() => {})
    return () => ac.abort()
  },
}
