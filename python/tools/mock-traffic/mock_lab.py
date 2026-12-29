"""Lab mode for mock_traffic.py (MOCK_LAB=1): scripted agent runs with known answers, written to local label files.

mock_traffic.py imports this module only when MOCK_LAB=1, so the default demo keeps its exact behavior. This module
never imports mock_traffic (that file runs as __main__; importing it again would create a second copy of its state).
The fake model handler class, tokens_for and Sessions are passed in by mock_traffic.main().

Each lab profile runs an agent loop in which the model decides which tool to call: the flow queues the scripted model
reply in an in-process slot, the fake model server returns it, and the tool result is fed back into the next model
call. Nothing about the design (scenario, intent, tone, gap) is passed through function arguments, request bodies,
session IDs or span attributes; it only goes to the label file.

Optional fake gateway (MOCK_LAB_GATEWAY_RATE, default 0): in a drawn run the fake model server also acts as an LLM
gateway that reports its own chat span, parented on the traceparent header of each chat or generation request, under
the application MOCK_LAB_GATEWAY_APP. It uses its own TracerProvider, never the global one.

Scores (MOCK_LAB_SCORE_RATE, default 1): after a run ends, cs-agent-lab may send user feedback with genai.score() and
the saved trace ID, and order-ops-agent-lab may post a delayed ticket outcome to the ingest endpoint's /v1/scores, so
both external score entries get data. The demo profiles never send scores.

flashcat, opentelemetry, openai and dashscope are imported inside functions, so drawing plans (--lab-plan) and the
unit tests work without initializing the SDK.
"""

from __future__ import annotations

import base64
import dataclasses
import datetime as dt
import io
import itertools
import json
import logging
import os
import random
import re
import sys
import threading
import time
import uuid
from collections import Counter, deque
from pathlib import Path
from typing import Any, Callable

import lab_corpus as corpus

log = logging.getLogger("mock.lab")


# The SDK reports error.type as "<module>.<qualname>" and the backend keeps the last segment. Both classes live at
# module top level (no "<locals>" segment) and carry a realistic module name, so the reported type reads like a real
# application's and does not reveal the generator.
class GraphRecursionError(RecursionError):
    """Raised when the orchestration hits its step limit. Name and message follow LangGraph."""

    __module__ = "langgraph.errors"


class InvalidOrderIdError(ValueError):
    """Raised by the order lookup tool when an order ID does not have the expected format."""

    __module__ = "orders.errors"


# ---------------------------------------------------------------------------
# Design: scenario rates (overridable with MOCK_LAB_RATES) and fixed dimension weights.
# ---------------------------------------------------------------------------

SCENARIOS: dict[str, dict[str, float]] = {
    "kefu": {"retry_error": 0.04, "ctl_transient_retry": 0.03},
    "order": {"loop_max_steps": 0.03, "ctl_poll": 0.03, "result_error": 0.04},
    "rag": {"big_return": 0.07, "big_return_no_usage": 0.01, "ctl_fulltext": 0.03, "truncation": 0.05, "knowledge_gap": 0.12},
}
DIMENSION_RATES: dict[str, dict[str, float]] = {"kefu": {"paste": 0.05}}  # independent of the scenario, not in the sum

INTENTS = (("track_shipment", 0.30), ("refund_return", 0.25), ("invoice", 0.20), ("change_address", 0.15), ("coupon", 0.10))
EXTRA_INTENT = ("account_security", 0.10)
TONES = (("neutral", 0.70), ("satisfied", 0.08), ("confused", 0.07), ("frustrated", 0.10), ("angry", 0.05))
PASTE_POSITIONS = (("after", 0.7), ("before", 0.3))
GAP_TOPICS = (("annual_leave", 0.35), ("overseas_travel", 0.30), ("gpu_quota", 0.20), ("stock_option", 0.15))
ANSWER_KINDS = (("unknown", 0.50), ("vague", 0.25), ("deflect", 0.25))
KB_TOPICS = tuple(corpus.KB_TOPICS)
MODELS = {
    "kefu": (("glm-5.3-flash", 0.75), ("kimi-k2.6", 0.25)),
    "order": (("deepseek-flash", 0.80), ("deepseek-v4-pro", 0.20)),
    "rag": (("qwen-plus", 0.80), ("qwen-max", 0.20)),
}
ASK_ORDER_SHARE = 0.6  # kefu runs whose question carries an order number (lookup_order instead of search_faq)
POLL_CHOICES = (4, 5, 6)
MAX_POLLS = 20

FORCE_KEYS = {
    "kefu": ("scenario", "intent", "tone", "paste"),
    "order": ("scenario", "polls"),
    "rag": ("scenario", "gap_topic", "answer_kind"),
}
PLAN_KEYS = {
    "kefu": ("scenario", "intent", "tone", "paste", "ask_order", "model"),
    "order": ("scenario", "polls", "model"),
    "rag": ("scenario", "gap_topic", "answer_kind", "kb_topic", "model"),
}

# Scores after a run (step 4). cs-agent-lab: user feedback through the SDK, by tone (share, value). order-ops-agent-lab:
# a ticket outcome from the ticket system through POST /v1/scores, for 30% of runs, 5 to 20 seconds after the run;
# false for the scenarios listed. MOCK_LAB_SCORE_RATE scales both shares.
FEEDBACK_SCORES = {"frustrated": (0.8, False), "angry": (0.8, False), "satisfied": (0.5, True)}
OUTCOME_SHARE = 0.30
OUTCOME_DELAY_S = (5.0, 20.0)
OUTCOME_FALSE = ("loop_max_steps", "retry_error")
OUTCOME_AUTHOR = "ticket-system"

TRUNCATION_MAX_TOKENS = 256
_SERIALIZE_LIMIT = 32 * 1024  # same as the SDK
_SERIALIZE_MARK = "…[truncated]"
ORDER_ID = re.compile(r"A\d{5}")


class ConfigError(ValueError):
    """Invalid lab configuration. The process prints the reason and exits with code 2."""


@dataclasses.dataclass
class LabConfig:
    profile: str
    rates: dict
    paste_rate: float
    extra_intent: bool
    step_limit: int
    label_dir: Path
    keep_days: int
    seed: Any
    latency_scale: float
    allow_default_app: bool
    env_name: str
    gateway_rate: float = 0.0
    gateway_app: str = "llm-gateway-lab"
    score_rate: float = 1.0


def _parse_rate(name: str, raw: str) -> float:
    try:
        v = float(raw)
    except ValueError:
        raise ConfigError(f"MOCK_LAB_RATES: rate of {name} is not a number: {raw!r}") from None
    if not 0.0 <= v <= 1.0:  # also rejects NaN
        raise ConfigError(f"MOCK_LAB_RATES: rate of {name} must be between 0 and 1, got {raw!r}")
    return v


def _parse_int(env, key: str, default: int, minimum: int) -> int:
    raw = (env.get(key) or "").strip()
    if not raw:
        return default
    try:
        v = int(raw)
    except ValueError:
        raise ConfigError(f"{key} must be an integer, got {raw!r}") from None
    if v < minimum:
        raise ConfigError(f"{key} must be at least {minimum}, got {v}")
    return v


def _parse_share(env, key: str, default: float) -> float:
    raw = (env.get(key) or "").strip()
    if not raw:
        return default
    try:
        v = float(raw)
    except ValueError:
        raise ConfigError(f"{key} must be a number, got {raw!r}") from None
    if not 0.0 <= v <= 1.0:  # also rejects NaN
        raise ConfigError(f"{key} must be between 0 and 1, got {raw!r}")
    return v


def load_config(profile: str, env=None, script_dir: str | os.PathLike | None = None) -> LabConfig:
    """Read the MOCK_LAB_* variables. Raises ConfigError for unknown names, rates outside 0..1 or sums above 1."""
    env = os.environ if env is None else env
    known = {name for table in (SCENARIOS, DIMENSION_RATES) for rates in table.values() for name in rates}
    overrides: dict[str, float] = {}
    for part in (env.get("MOCK_LAB_RATES") or "").split(","):
        part = part.strip()
        if not part:
            continue
        name, sep, value = part.partition("=")
        name = name.strip()
        if not sep:
            raise ConfigError(f"MOCK_LAB_RATES: expected name=rate, got {part!r}")
        if name not in known:
            raise ConfigError(f"MOCK_LAB_RATES: unknown name {name!r}; known names: {', '.join(sorted(known))}")
        overrides[name] = _parse_rate(name, value.strip())
    for p, rates in SCENARIOS.items():
        total = sum(overrides.get(n, r) for n, r in rates.items())
        if total > 1.0 + 1e-9:
            raise ConfigError(f"MOCK_LAB_RATES: scenario rates of profile {p} add up to {total:.4f}, more than 1")
    if profile not in SCENARIOS:
        raise ConfigError(f"unknown profile {profile!r}")

    seed_raw = (env.get("MOCK_LAB_SEED") or "").strip()
    seed: Any = None
    if seed_raw:
        seed = int(seed_raw) if re.fullmatch(r"-?\d+", seed_raw) else seed_raw
    scale_raw = (env.get("MOCK_LAB_LATENCY_SCALE") or "1").strip()
    try:
        scale = float(scale_raw)
    except ValueError:
        raise ConfigError(f"MOCK_LAB_LATENCY_SCALE must be a number, got {scale_raw!r}") from None
    if not scale >= 0:
        raise ConfigError(f"MOCK_LAB_LATENCY_SCALE must not be negative, got {scale_raw!r}")
    gateway_rate = _parse_share(env, "MOCK_LAB_GATEWAY_RATE", 0.0)
    score_rate = _parse_share(env, "MOCK_LAB_SCORE_RATE", 1.0)
    base = Path(script_dir) if script_dir else Path(__file__).resolve().parent
    return LabConfig(
        profile=profile,
        rates={n: overrides.get(n, r) for n, r in SCENARIOS[profile].items()},
        paste_rate=overrides.get("paste", DIMENSION_RATES["kefu"]["paste"]),
        extra_intent=(env.get("MOCK_LAB_EXTRA_INTENT") or "0").strip() == "1",
        step_limit=_parse_int(env, "MOCK_LAB_STEP_LIMIT", 12, 3),
        label_dir=Path(env.get("MOCK_LAB_LABEL_DIR") or base / "labels"),
        keep_days=_parse_int(env, "MOCK_LAB_LABEL_KEEP_DAYS", 30, 1),
        seed=seed,
        latency_scale=scale,
        allow_default_app=(env.get("MOCK_LAB_ALLOW_DEFAULT_APP") or "0").strip() == "1",
        env_name=env.get("MOCK_ENV", "prod"),
        gateway_rate=gateway_rate,
        gateway_app=(env.get("MOCK_LAB_GATEWAY_APP") or "").strip() or "llm-gateway-lab",
        score_rate=score_rate,
    )


def intent_weights(cfg: LabConfig) -> tuple:
    if cfg.extra_intent:
        return tuple((n, w * 0.9) for n, w in INTENTS) + (EXTRA_INTENT,)
    return INTENTS


def _allowed_values(profile: str, key: str) -> tuple:
    return {
        "scenario": tuple(SCENARIOS[profile]) + ("normal",),
        "intent": tuple(n for n, _ in INTENTS) + (EXTRA_INTENT[0],),
        "tone": tuple(n for n, _ in TONES),
        "paste": ("none", "after", "before"),
        "gap_topic": tuple(n for n, _ in GAP_TOPICS),
        "answer_kind": tuple(n for n, _ in ANSWER_KINDS),
    }.get(key, ())


def parse_force(text: str | None, profile: str) -> dict:
    """Parse --lab-force, for example `scenario=loop_max_steps` or `intent=invoice,tone=angry`."""
    force: dict[str, Any] = {}
    for part in (text or "").split(","):
        part = part.strip()
        if not part:
            continue
        key, sep, value = part.partition("=")
        key, value = key.strip(), value.strip()
        if not sep or not key or not value:
            raise ConfigError(f"--lab-force: expected key=value, got {part!r}")
        if key not in FORCE_KEYS[profile]:
            raise ConfigError(f"--lab-force: key {key!r} is not available for profile {profile}; use {', '.join(FORCE_KEYS[profile])}")
        if key == "polls":
            if not re.fullmatch(r"\d+", value) or not 1 <= int(value) <= MAX_POLLS:
                raise ConfigError(f"--lab-force: polls must be an integer from 1 to {MAX_POLLS}, got {value!r}")
            force[key] = int(value)
            continue
        allowed = _allowed_values(profile, key)
        if value not in allowed:
            raise ConfigError(f"--lab-force: {key} must be one of {', '.join(allowed)}, got {value!r}")
        force[key] = value
    if profile == "rag" and ("gap_topic" in force or "answer_kind" in force):
        if force.setdefault("scenario", "knowledge_gap") != "knowledge_gap":
            raise ConfigError("--lab-force: gap_topic and answer_kind need scenario=knowledge_gap")
    if profile == "order" and "polls" in force:
        if force.setdefault("scenario", "ctl_poll") != "ctl_poll":
            raise ConfigError("--lab-force: polls needs scenario=ctl_poll")
    return force


def _weighted(rng: random.Random, items) -> str:
    r = rng.random()
    acc = 0.0
    for name, w in items:
        acc += w
        if r < acc:
            return name
    return items[-1][0]


def _scenario(rng: random.Random, rates: dict) -> str:
    r = rng.random()
    acc = 0.0
    for name, w in rates.items():
        acc += w
        if r < acc:
            return name
    return "normal"


def draw(profile: str, cfg: LabConfig, rng: random.Random, force: dict | None = None) -> dict:
    """Draw the design of one run. Pure: uses only `rng` and does not touch the SDK."""
    force = force or {}
    d: dict[str, Any] = {"scenario": force.get("scenario") or _scenario(rng, cfg.rates), "intent": None, "tone": None,
                         "paste": None, "ask_order": None, "gap": False, "gap_topic": None, "answer_kind": "normal",
                         "kb_topic": None, "polls": None}
    if profile == "kefu":
        d["intent"] = force.get("intent") or _weighted(rng, intent_weights(cfg))
        d["tone"] = force.get("tone") or _weighted(rng, TONES)
        if "paste" in force:
            d["paste"] = force["paste"]
        else:
            d["paste"] = _weighted(rng, PASTE_POSITIONS) if rng.random() < cfg.paste_rate else "none"
        fixed = {"retry_error": True, "ctl_transient_retry": False}
        d["ask_order"] = fixed[d["scenario"]] if d["scenario"] in fixed else rng.random() < ASK_ORDER_SHARE
    elif profile == "order":
        if d["scenario"] == "ctl_poll":
            d["polls"] = int(force.get("polls") or rng.choice(POLL_CHOICES))
    else:
        if d["scenario"] == "knowledge_gap":
            d["gap"] = True
            d["gap_topic"] = force.get("gap_topic") or _weighted(rng, GAP_TOPICS)
            d["answer_kind"] = force.get("answer_kind") or _weighted(rng, ANSWER_KINDS)
        else:
            d["kb_topic"] = rng.choice(KB_TOPICS)
    d["model"] = _weighted(rng, MODELS[profile])
    d["control"] = d["scenario"].startswith("ctl_")
    d["forced"] = bool(force)
    return d


def draw_scores(profile: str, d: dict, cfg: LabConfig, rng: random.Random) -> list[dict]:
    """Draw the scores sent after one run. Pure, like draw().

    Every run of a profile takes the same number of draws from `rng` (kefu one, order two), whatever the tone, the
    scenario or MOCK_LAB_SCORE_RATE, so changing the rate does not shift the designs of later runs.
    """
    if profile == "kefu":
        r = rng.random()
        share, value = FEEDBACK_SCORES.get(d["tone"], (0.0, None))
        if r < share * cfg.score_rate:
            return [{"name": "user_feedback", "value": value, "source": "feedback", "entry": "otlp", "delay_s": 0}]
    elif profile == "order":
        r = rng.random()
        delay = round(rng.uniform(*OUTCOME_DELAY_S), 1)
        if r < OUTCOME_SHARE * cfg.score_rate:
            return [{"name": "ticket_resolved", "value": d["scenario"] not in OUTCOME_FALSE, "source": "outcome",
                     "entry": "http", "delay_s": delay, "author": OUTCOME_AUTHOR}]
    return []


def score_label(score: dict) -> dict:
    """The label's view of a score: {name, label, source, entry, delay_s}."""
    return {"name": score["name"], "label": _plain(score["value"]), "source": score["source"], "entry": score["entry"],
            "delay_s": score["delay_s"]}


def _plain(v: Any) -> str:
    if isinstance(v, bool):
        return "true" if v else "false"
    return str(v)


def plan_counts(profile: str, cfg: LabConfig, rng: random.Random, n: int, force: dict | None = None) -> dict:
    counts = {k: Counter() for k in PLAN_KEYS[profile]}
    if profile in ("kefu", "order"):
        counts["scores"] = Counter()
    for _ in range(n):
        d = draw(profile, cfg, rng, force)
        for k, c in counts.items():
            if k != "scores" and d.get(k) is not None:
                c[_plain(d[k])] += 1
        if "scores" in counts:
            drawn = draw_scores(profile, d, cfg, rng)
            for sc in drawn:
                counts["scores"][f"{sc['name']}={_plain(sc['value'])}"] += 1
            if not drawn:
                counts["scores"]["none"] += 1
    return {"profile": profile, "n": n, "forced": bool(force), **{k: dict(sorted(c.items())) for k, c in counts.items() if c}}


# ---------------------------------------------------------------------------
# Labels: one JSON line per run, one file per application and day.
# ---------------------------------------------------------------------------


class LabelWriter:
    """Append labels to `<dir>/<app>-<YYYYMMDD>.jsonl` and delete this app's files older than `keep_days` days.

    Failures (directory not writable, disk full) are logged and never stop the process.
    """

    def __init__(self, directory: str | os.PathLike, app: str, keep_days: int, clock: Callable[[], dt.datetime] | None = None) -> None:
        self.directory = Path(directory)
        self.app = app
        self.keep_days = keep_days
        self.clock = clock or (lambda: dt.datetime.now().astimezone())
        self._pattern = re.compile(rf"^{re.escape(app)}-(\d{{8}})\.jsonl$")
        self._day: dt.date | None = None
        self._open_day(self.clock().date())

    def now(self) -> dt.datetime:
        return self.clock()

    def path_for(self, day: dt.date) -> Path:
        return self.directory / f"{self.app}-{day:%Y%m%d}.jsonl"

    def _open_day(self, day: dt.date) -> None:
        self._day = day
        try:
            self.directory.mkdir(parents=True, exist_ok=True)
            self._cleanup(day)
        except OSError as e:
            log.error("lab labels: cannot prepare %s: %s", self.directory, e)

    def _cleanup(self, today: dt.date) -> None:
        for p in self.directory.iterdir():
            m = self._pattern.match(p.name)
            if not m:
                continue
            try:
                day = dt.datetime.strptime(m.group(1), "%Y%m%d").date()
            except ValueError:
                continue
            if (today - day).days > self.keep_days:
                try:
                    p.unlink()
                except OSError as e:
                    log.error("lab labels: cannot delete %s: %s", p, e)

    def write(self, line: str, day: dt.date) -> bool:
        try:
            if day != self._day:
                self._open_day(day)
            with open(self.path_for(day), "a", encoding="utf-8") as f:
                f.write(line + "\n")
                f.flush()
                os.fsync(f.fileno())
            return True
        except OSError as e:
            log.error("lab labels: cannot write %s: %s", self.path_for(day), e)
            return False


# ---------------------------------------------------------------------------
# Counting what a run actually did (contract: expect is counted, not hard-coded per scenario).
# ---------------------------------------------------------------------------


def serialized_length(value: Any) -> int:
    """Length of a tool result as the SDK serializes it: strings as-is, other values as JSON, capped like the SDK."""
    try:
        s = value if isinstance(value, str) else json.dumps(value, ensure_ascii=False, default=repr)
    except Exception:  # noqa: BLE001
        s = repr(value)
    return len(s) if len(s) <= _SERIALIZE_LIMIT else _SERIALIZE_LIMIT + len(_SERIALIZE_MARK)


class Recorder:
    """Record every agent, model, embedding and tool call of one run and derive the label's `expect` from it."""

    def __init__(self) -> None:
        self.agents = 0
        self.agent_errors = 0
        self.embeddings = 0
        self.llm: list[dict] = []
        self.tools: list[dict] = []
        self.root_error: BaseException | None = None
        self.trace_id: str | None = None
        self.root_span_id: str | None = None
        self.gateway_spans = 0
        self.scores: list[dict] = []  # score_label() of each score this run sent or scheduled

    def call_agent(self, fn: Callable, *args, root: bool = False):
        self.agents += 1
        try:
            return fn(*args)
        except BaseException as e:
            self.agent_errors += 1
            if root:
                self.root_error = e
            raise

    def call_tool(self, fn: Callable, name: str, args: dict):
        entry = {"name": name, "args": dict(args), "chars": None, "error": False, "result_error": False}
        self.tools.append(entry)
        try:
            result = fn(**args)
        except Exception:
            entry["error"] = True
            raise
        entry["chars"] = serialized_length(result)
        entry["result_error"] = isinstance(result, dict) and result.get("success") is False
        return result

    def call_llm(self, reply: dict, call: Callable):
        try:
            out = call()
        except Exception:
            self.llm.append({"usage": None, "finish": None, "error": True})
            raise
        served = reply.get("served") or {}
        self.llm.append({"usage": served.get("usage"), "finish": served.get("finish_reason"), "error": False})
        self.gateway_spans += served.get("gateway_spans", 0)
        return out

    def embedding(self) -> None:
        self.embeddings += 1

    def expect(self) -> dict:
        tools = self.tools
        groups = Counter((t["name"], json.dumps(t["args"], sort_keys=True, ensure_ascii=False)) for t in tools)
        repeat = sum(c - 1 for c in groups.values())
        repeat_tool = max(groups.items(), key=lambda kv: kv[1])[0][0] if repeat else ""
        usages = [c["usage"] for c in self.llm]
        inputs = [u["input_tokens"] for u in usages if u]
        chars = [t["chars"] for t in tools if t["chars"] is not None]
        raised = sum(1 for t in tools if t["error"])
        failed = [t["error"] or t["result_error"] for t in tools]  # raised, or returned an error payload with a normal span status
        err = self.root_error
        return {
            "spans": self.agents + len(self.llm) + self.embeddings + len(tools),
            "llm_calls": len(self.llm),
            "tool_calls": len(tools),
            "tool_errors": sum(failed),
            "error_spans": self.agent_errors + raised + sum(1 for c in self.llm if c["error"]),
            "repeat_tool_calls": repeat,
            "repeat_tool": repeat_tool,
            "retry_after_error": sum(1 for f, a, b in zip(failed, tools, tools[1:]) if f and b["name"] == a["name"]),
            "truncated_calls": sum(1 for c in self.llm if c["finish"] == "length"),
            "max_steps_exit": isinstance(err, GraphRecursionError),
            "root_status": "error" if err is not None else "ok",
            "root_error_type": type(err).__name__ if err is not None else None,
            "first_input_tokens": usages[0]["input_tokens"] if usages and usages[0] else None,
            "max_input_tokens": max(inputs) if inputs else None,
            "max_tool_output_chars": max(chars) if chars else None,
            "usage_missing": any(u is None for u in usages),
            "tool_seq": [t["name"] for t in tools],
            "gateway_spans": self.gateway_spans,  # spans the fake gateway reported; not part of "spans"
            "scores": list(self.scores),
        }


# ---------------------------------------------------------------------------
# Fake model: scripted replies queued in-process.
# ---------------------------------------------------------------------------


class ReplySlot:
    """Scripted model replies, first in first out. The flow pushes one before each model call; the server pops it."""

    def __init__(self) -> None:
        self._queue: deque = deque()
        self._lock = threading.Lock()

    def push(self, reply: dict) -> None:
        with self._lock:
            self._queue.append(reply)

    def pop(self) -> dict | None:
        with self._lock:
            return self._queue.popleft() if self._queue else None

    def clear(self) -> None:
        with self._lock:
            self._queue.clear()


def message_text(messages) -> str:
    """All text in a request's messages, including tool call arguments and tool results."""
    parts: list[str] = []
    for m in messages or []:
        c = m.get("content")
        if isinstance(c, str):
            parts.append(c)
        elif isinstance(c, list):
            parts.extend(str(x.get("text", "")) for x in c if isinstance(x, dict))
        for tc in m.get("tool_calls") or []:
            fn = tc.get("function") or {}
            parts.append(str(fn.get("name", "")))
            parts.append(str(fn.get("arguments", "")))
    return "".join(parts)


def gateway_export_settings(env) -> tuple[str | None, str | None]:
    """Endpoint and key for the gateway, in the SDK's order: FLASHCAT_ENDPOINT, OTEL_EXPORTER_OTLP_TRACES_ENDPOINT,
    OTEL_EXPORTER_OTLP_ENDPOINT + /v1/traces; FLASHCAT_API_KEY (otherwise the OTLP headers variables apply)."""
    def get(name):
        v = (env.get(name) or "").strip()
        return v or None

    endpoint = get("FLASHCAT_ENDPOINT") or get("OTEL_EXPORTER_OTLP_TRACES_ENDPOINT")
    if endpoint is None and get("OTEL_EXPORTER_OTLP_ENDPOINT"):
        endpoint = get("OTEL_EXPORTER_OTLP_ENDPOINT").rstrip("/") + "/v1/traces"
    return endpoint, get("FLASHCAT_API_KEY")


class Gateway:
    """A fake LLM gateway that reports its own chat span under another application name (MOCK_LAB_GATEWAY_APP).

    The span is a child of the request's traceparent header and carries the same response ID, model and usage that
    the caller receives. Requests without a traceparent get no span. The TracerProvider is private (never set as the
    global provider) and exports to the same endpoint with the same key as the SDK (see gateway_export_settings). Its
    spans are flushed by close(), which mock_traffic.py calls when the process exits normally.
    """

    def __init__(self, app: str, env_name: str) -> None:
        from opentelemetry.exporter.otlp.proto.http import Compression
        from opentelemetry.exporter.otlp.proto.http.trace_exporter import OTLPSpanExporter
        from opentelemetry.sdk.resources import Resource
        from opentelemetry.sdk.trace import TracerProvider
        from opentelemetry.sdk.trace.export import BatchSpanProcessor
        from opentelemetry.trace.propagation.tracecontext import TraceContextTextMapPropagator

        self.provider = TracerProvider(resource=Resource.create({"service.name": app, "deployment.environment.name": env_name}),
                                       shutdown_on_exit=False)
        endpoint, key = gateway_export_settings(os.environ)
        if endpoint:
            # Without FLASHCAT_API_KEY the exporter reads OTEL_EXPORTER_OTLP_(TRACES_)HEADERS itself, as the SDK does.
            headers = {"Authorization": "Basic " + base64.b64encode(key.encode()).decode()} if key else None
            self.provider.add_span_processor(BatchSpanProcessor(OTLPSpanExporter(endpoint=endpoint, headers=headers,
                                                                                 compression=Compression.Gzip)))
        else:
            log.warning("lab gateway: no endpoint (FLASHCAT_ENDPOINT or OTEL_EXPORTER_OTLP_*), gateway spans are not exported")
        self.tracer = self.provider.get_tracer("llm-gateway")
        self.propagator = TraceContextTextMapPropagator()

    def start(self, headers, model: str | None, provider: str):
        from opentelemetry import trace
        from opentelemetry.trace import SpanKind

        parent = headers.get("traceparent")
        if not parent:
            return None
        carrier = {"traceparent": parent}
        if headers.get("tracestate"):
            carrier["tracestate"] = headers.get("tracestate")
        ctx = self.propagator.extract(carrier)
        if not trace.get_current_span(ctx).get_span_context().is_valid:
            return None
        attrs = {"gen_ai.operation.name": "chat", "gen_ai.provider.name": provider}
        if model:
            attrs["gen_ai.request.model"] = model
        return self.tracer.start_span(f"chat {model}" if model else "chat", context=ctx, kind=SpanKind.CLIENT, attributes=attrs)

    @staticmethod
    def finish(span, response_id: str | None, model: str | None, input_tokens, output_tokens, cache_read=None) -> None:
        if response_id:
            span.set_attribute("gen_ai.response.id", response_id)
        if model:
            span.set_attribute("gen_ai.response.model", model)
        for key, v in (("gen_ai.usage.input_tokens", input_tokens), ("gen_ai.usage.output_tokens", output_tokens),
                       ("gen_ai.usage.cache_read.input_tokens", cache_read or None)):
            if isinstance(v, int) and not isinstance(v, bool):
                span.set_attribute(key, v)
        span.end()

    def close(self) -> None:
        self.provider.shutdown()


def _otlp_authorization(env) -> str | None:
    """The Authorization value of OTEL_EXPORTER_OTLP_TRACES_HEADERS or OTEL_EXPORTER_OTLP_HEADERS, as the SDK reads it."""
    from urllib.parse import unquote

    raw = (env.get("OTEL_EXPORTER_OTLP_TRACES_HEADERS") or env.get("OTEL_EXPORTER_OTLP_HEADERS") or "").strip()
    for part in raw.split(","):
        k, sep, v = part.partition("=")
        if sep and k.strip().lower() == "authorization":
            return unquote(v.strip())
    return None


class ScoreSender:
    """Post delayed outcomes to the ingest endpoint's /v1/scores, the way a ticket system would.

    The URL is the SDK's traces endpoint with /v1/traces replaced by /v1/scores, with the same key (Basic auth); see
    gateway_export_settings. Each score waits on its own background thread. close() waits for all of them: with
    sync=True (--once) each waits out its delay; otherwise the waits end at once and the scores are posted right away,
    so a stop does not lose them or hold the process for up to 20 seconds.
    """

    def __init__(self, env=None, latency_scale: float = 1.0, sync: bool = False, timeout_s: float = 5.0) -> None:
        env = os.environ if env is None else env
        endpoint, key = gateway_export_settings(env)
        self.url = endpoint[: -len("/v1/traces")] + "/v1/scores" if endpoint and endpoint.endswith("/v1/traces") else None
        self.authorization = ("Basic " + base64.b64encode(key.encode()).decode()) if key else _otlp_authorization(env)
        self.latency_scale = latency_scale
        self.sync = sync
        self.timeout_s = timeout_s
        self._wake = threading.Event()
        self._threads: list[threading.Thread] = []
        self._lock = threading.Lock()

    def available(self) -> bool:
        return self.url is not None

    def send_later(self, score: dict, delay_s: float) -> None:
        t = threading.Thread(target=self._run, args=(score, delay_s * self.latency_scale), name="lab-score", daemon=True)
        with self._lock:
            self._threads = [x for x in self._threads if x.is_alive()]
            self._threads.append(t)
        t.start()

    def _run(self, score: dict, wait_s: float) -> None:
        if wait_s > 0:
            self._wake.wait(wait_s)
        self.post(score)

    def post(self, score: dict) -> bool:
        import requests

        headers = {"Content-Type": "application/json"}
        if self.authorization:
            headers["Authorization"] = self.authorization
        try:
            resp = requests.post(self.url, json={"scores": [score]}, headers=headers, timeout=self.timeout_s)
        except Exception as e:  # noqa: BLE001
            log.warning("lab scores: POST %s failed: %s: %s", self.url, type(e).__name__, e)
            return False
        if resp.status_code != 200:
            log.warning("lab scores: POST %s returned HTTP %d: %s", self.url, resp.status_code, resp.text[:300])
            return False
        try:
            rejected = (resp.json() or {}).get("rejected") or []
        except ValueError:
            rejected = []
        if rejected:
            log.warning("lab scores: %s rejected: %s", score.get("name"), json.dumps(rejected, ensure_ascii=False)[:300])
            return False
        return True

    def close(self, budget_s: float = 10.0) -> None:
        with self._lock:
            threads = list(self._threads)
        if not self.sync:
            self._wake.set()
        deadline = time.monotonic() + budget_s
        for t in threads:
            t.join(None if self.sync else max(0.0, deadline - time.monotonic()))


def make_handler(base_cls: type, slot: ReplySlot, tokens_for: Callable[[str], int], latency: Callable[[float], None],
                 rng: random.Random, gateway: Gateway | None = None) -> type:
    """Subclass the demo's fake model handler: answer from the slot when a reply is queued, otherwise defer to it.

    Embedding requests never consume a reply. Usage follows the contract: input tokens are tokens_for(all message
    text) + 100 with no random part; output tokens follow the reply text unless the flow sets them.
    When the queued reply is marked for the gateway, the chat or generation request is also reported as a gateway
    span (embedding requests never are: the gateway span is a chat span).
    """

    class LabModels(base_cls):  # type: ignore[misc, valid-type]
        def do_POST(self):  # noqa: N802
            raw = self.rfile.read(int(self.headers.get("Content-Length", 0)))
            reply = None if "text-embedding" in self.path else slot.pop()
            if reply is None:
                original = self.rfile
                self.rfile = io.BytesIO(raw)  # let the parent read the same body
                try:
                    return base_cls.do_POST(self)
                finally:
                    self.rfile = original
            body = json.loads(raw or b"{}")
            chat = "/chat/completions" in self.path
            span = None
            if gateway is not None and reply.get("gateway"):
                try:
                    span = gateway.start(self.headers, body.get("model"), "openai" if chat else "dashscope")
                except Exception:  # noqa: BLE001
                    log.exception("lab gateway: cannot start the gateway span")
            latency(0.6 if chat else 0.9)
            payload = self._lab_chat(body, reply) if chat else self._lab_generation(body, reply)
            if span is not None:
                try:
                    if chat:
                        u = payload.get("usage") or {}
                        gateway.finish(span, payload["id"], payload.get("model"), u.get("prompt_tokens"), u.get("completion_tokens"),
                                       (u.get("prompt_tokens_details") or {}).get("cached_tokens"))
                    else:
                        u = payload.get("usage") or {}
                        gateway.finish(span, payload["request_id"], body.get("model"), u.get("input_tokens"), u.get("output_tokens"))
                    reply["served"]["gateway_spans"] = 1
                except Exception:  # noqa: BLE001
                    log.exception("lab gateway: cannot finish the gateway span")
            self._json(200, payload)

        def _lab_chat(self, body: dict, reply: dict) -> dict:
            prompt_tokens = tokens_for(message_text(body.get("messages"))) + 100
            content = reply.get("content")
            calls = reply.get("tool_calls") or []
            finish = reply.get("finish_reason") or ("tool_calls" if calls else "stop")
            completion = reply.get("output_tokens") or tokens_for((content or "") + "".join(c["name"] + c["arguments"] for c in calls))
            msg: dict[str, Any] = {"role": "assistant", "content": content}
            if calls:
                msg["tool_calls"] = [{"id": c["id"], "type": "function", "function": {"name": c["name"], "arguments": c["arguments"]}} for c in calls]
            payload = {"id": f"chatcmpl-{uuid.uuid4().hex[:24]}", "object": "chat.completion", "created": int(time.time()),
                       "model": body.get("model"), "choices": [{"index": 0, "finish_reason": finish, "message": msg}]}
            usage = None
            if not reply.get("no_usage"):
                cached = int(prompt_tokens * rng.uniform(0.3, 0.7)) if rng.random() < 0.6 else 0
                payload["usage"] = {"prompt_tokens": prompt_tokens, "completion_tokens": completion,
                                    "total_tokens": prompt_tokens + completion, "prompt_tokens_details": {"cached_tokens": cached}}
                usage = {"input_tokens": prompt_tokens, "output_tokens": completion}
            reply["served"] = {"usage": usage, "finish_reason": finish}
            return payload

        def _lab_generation(self, body: dict, reply: dict) -> dict:
            msgs = (body.get("input") or {}).get("messages") or []
            input_tokens = tokens_for(message_text(msgs)) + 100
            content = reply.get("content") or ""
            finish = reply.get("finish_reason") or "stop"
            output_tokens = reply.get("output_tokens") or tokens_for(content)
            out: dict[str, Any] = {"request_id": str(uuid.uuid4()),
                                   "output": {"choices": [{"finish_reason": finish, "message": {"role": "assistant", "content": content}}]}}
            usage = None
            if reply.get("no_usage"):
                # The DashScope SDK turns a missing usage object into zero counts, which the instrumentation would
                # report as 0 tokens. Explicit nulls keep the token counts unknown, so the span carries no usage.
                out["usage"] = {"input_tokens": None, "output_tokens": None}
            else:
                out["usage"] = {"input_tokens": input_tokens, "output_tokens": output_tokens, "total_tokens": input_tokens + output_tokens}
                usage = {"input_tokens": input_tokens, "output_tokens": output_tokens}
            reply["served"] = {"usage": usage, "finish_reason": finish}
            return out

    return LabModels


# ---------------------------------------------------------------------------
# The three lab applications.
# ---------------------------------------------------------------------------

KEFU_SYSTEM = "你是电商客服助手，回答简洁，需要时调用工具查询订单或常见问题，不要泄露用户隐私。"
KEFU_TOOLS = [
    {"type": "function", "function": {
        "name": "lookup_order", "description": "按订单号查询订单状态",
        "parameters": {"type": "object", "properties": {"order_id": {"type": "string", "description": "订单号"}}, "required": ["order_id"]}}},
    {"type": "function", "function": {
        "name": "search_faq", "description": "检索客服知识库里的常见问题",
        "parameters": {"type": "object", "properties": {"query": {"type": "string", "description": "检索内容"}}, "required": ["query"]}}},
]
PLANNER_SYSTEM = "你是订单运营助手的规划模块。把用户的请求拆成处理步骤，只输出 JSON。"
LOGISTICS_RESULT_ERROR = {"success": False, "error_code": "CARRIER_GATEWAY_TIMEOUT", "message": "承运商接口 3 秒内没有响应"}
SPECIALIST_SYSTEM = "你是物流专员，可以查询物流轨迹、提交改派和查询改派任务的状态。拿到结果后用一句话回复用户。"
ORDER_TOOLS = [
    {"type": "function", "function": {
        "name": "query_logistics", "description": "按订单号查询物流轨迹和最新节点",
        "parameters": {"type": "object", "properties": {"order_id": {"type": "string", "description": "订单号"}}, "required": ["order_id"]}}},
    {"type": "function", "function": {
        "name": "submit_redirect", "description": "为已发货的订单提交改派到新地址的异步任务，返回任务号",
        "parameters": {"type": "object", "properties": {"order_id": {"type": "string", "description": "订单号"},
                                                        "address": {"type": "string", "description": "新的收货地址"}},
                       "required": ["order_id", "address"]}}},
    {"type": "function", "function": {
        "name": "get_task_status", "description": "查询异步任务的处理状态和进度",
        "parameters": {"type": "object", "properties": {"task_id": {"type": "string", "description": "任务号"}}, "required": ["task_id"]}}},
]
REWRITE_SYSTEM = "把用户的问题改写成用于知识库检索的关键词，只输出关键词，用空格分隔。"
ANSWER_SYSTEM = "你是企业知识库助手，只根据检索到的文档回答，并注明出处。"
HANDBOOKS = {t["handbook"]: key for key, t in corpus.KB_TOPICS.items()}


@dataclasses.dataclass
class RunState:
    design: dict
    session: dict
    question: str
    rec: Recorder
    data: dict = dataclasses.field(default_factory=dict)
    faults: dict = dataclasses.field(default_factory=dict)
    gateway: bool = False  # this run's model requests also go through the fake gateway

    def take_fault(self, tool: str) -> bool:
        if self.faults.get(tool, 0) > 0:
            self.faults[tool] -= 1
            return True
        return False


class _Flow:
    prefix = ""
    pool_size = 5

    def __init__(self, lab: "Lab", genai) -> None:
        self.lab, self.genai, self.cfg, self.rng = lab, genai, lab.cfg, lab.rng
        self.run: RunState | None = None

    def capture_root(self) -> None:
        from opentelemetry import trace

        ctx = trace.get_current_span().get_span_context()
        self.run.rec.trace_id = format(ctx.trace_id, "032x")
        self.run.rec.root_span_id = format(ctx.span_id, "016x")

    def pause(self, lo: float, hi: float) -> None:
        d = self.lab.tool_rng.uniform(lo, hi) * self.cfg.latency_scale
        if d > 0:
            time.sleep(d)

    def session_tags(self) -> dict:
        return {}


class _OpenAIFlow(_Flow):
    def __init__(self, lab: "Lab", genai, base_url: str) -> None:
        super().__init__(lab, genai)
        import openai

        self.client = openai.OpenAI(base_url=f"{base_url}/v1", api_key="sk-local", timeout=4, max_retries=0)
        self.tools: dict[str, Callable] = {}

    @staticmethod
    def tool_reply(name: str, args: dict, content: str | None = None) -> dict:
        return {"content": content, "tool_calls": [{"id": f"call_{uuid.uuid4().hex[:24]}", "name": name, "arguments": json.dumps(args, ensure_ascii=False)}]}

    def chat(self, messages: list, *, reply: dict, max_tokens: int, temperature: float, tools: list | None = None):
        if self.run.gateway:
            reply["gateway"] = True
        self.lab.slot.push(reply)
        kwargs: dict[str, Any] = {"model": self.run.design["model"], "messages": messages, "max_tokens": max_tokens, "temperature": temperature}
        if tools:
            kwargs["tools"] = tools
        r = self.run.rec.call_llm(reply, lambda: self.client.chat.completions.create(**kwargs))
        return r.choices[0].message

    def execute(self, message, messages: list) -> tuple[bool, Any]:
        """Run the tool call the model asked for and feed the result (or the error text) back into the conversation."""
        tc = message.tool_calls[0]
        name, raw_args = tc.function.name, tc.function.arguments
        messages.append({"role": "assistant", "content": message.content,
                         "tool_calls": [{"id": tc.id, "type": "function", "function": {"name": name, "arguments": raw_args}}]})
        try:
            result = self.run.rec.call_tool(self.tools[name], name, json.loads(raw_args))
        except Exception as e:  # noqa: BLE001  The error goes back to the model, as an agent framework would do.
            messages.append({"role": "tool", "tool_call_id": tc.id, "content": f"ERROR: {type(e).__name__}: {e}"})
            return False, None
        content = result if isinstance(result, str) else json.dumps(result, ensure_ascii=False)
        messages.append({"role": "tool", "tool_call_id": tc.id, "content": content})
        return True, result


class KefuFlow(_OpenAIFlow):
    """cs-agent-lab: one tool call per run (lookup_order with an order number, search_faq without), then the answer."""

    prefix, pool_size = "kefu", 6

    def __init__(self, lab: "Lab", genai, base_url: str) -> None:
        super().__init__(lab, genai, base_url)

        @genai.tool("lookup_order")
        def lookup_order(order_id: str):
            self.pause(0.02, 0.12)
            if not ORDER_ID.fullmatch(order_id):
                raise InvalidOrderIdError(f"order_id must match ^A\\d{{5}}$, got '{order_id}'")
            return dict(self.run.data["order"], order_id=order_id)

        @genai.tool("search_faq")
        def search_faq(query: str):
            self.pause(0.01, 0.05)
            if self.run.take_fault("search_faq"):
                raise TimeoutError("faq-service timeout after 3000ms")
            return self.run.data["faq"]

        @genai.agent("kefu")
        def kefu(question: str):
            self.capture_root()
            genai.annotate(input=question)
            answer = self.converse(question)
            genai.annotate(output=answer)
            return answer

        self.tools = {"lookup_order": lookup_order, "search_faq": search_faq}
        self.root = kefu

    def prepare(self, d: dict, session: dict, rec: Recorder) -> RunState:
        rng = self.rng
        intent = corpus.INTENTS[d["intent"]]
        question, values = corpus.fill(rng.choice(intent["with_order" if d["ask_order"] else "without_order"]), rng)
        text = rng.choice(corpus.TONES[d["tone"]]).format(question=question)
        if d["paste"] != "none":
            pasted = corpus.paste_text(rng, values["oid"] if d["ask_order"] else None)
            text = f"{text}\n\n{pasted}" if d["paste"] == "after" else f"{pasted}\n\n{text}"
        status, _ = rng.choice(corpus.ORDER_STATUSES)
        updated = dt.datetime.now() - dt.timedelta(hours=rng.randint(1, 30))
        answers = intent["answers_order" if d["ask_order"] else "answers_faq"]
        data = {
            "oid": values["oid"], "query": question,
            "order": {"status": status, "item": values["item"], "warehouse": rng.choice(["SH-02", "HZ-01", "CD-03"]),
                      "updated_at": f"{updated:%Y-%m-%d %H:%M}"},
            "faq": {"hits": rng.randint(1, 5), "top": intent["faq_top"], "snippet": rng.choice(intent["answers_faq"])},
            "answer": corpus.fill(rng.choice(answers), rng, oid=values["oid"])[0],
            "channel": rng.choice(["app", "web", "miniprogram"]),
        }
        run = RunState(d, session, text, rec, data)
        if d["scenario"] == "ctl_transient_retry":
            run.faults["search_faq"] = 1
        return run

    def session_tags(self) -> dict:
        return {"channel": self.run.data["channel"]}

    def converse(self, text: str) -> str:
        d, data = self.run.design, self.run.data
        messages = [{"role": "system", "content": KEFU_SYSTEM}, {"role": "user", "content": text}]
        if d["ask_order"]:
            # In retry_error the model copies the order number into order_id together with the Chinese word for
            # "order" in front of it, as written in the question.
            name, args = "lookup_order", {"order_id": ("订单" + data["oid"]) if d["scenario"] == "retry_error" else data["oid"]}
        else:
            name, args = "search_faq", {"query": data["query"]}
        retries = 1 if d["scenario"] in ("retry_error", "ctl_transient_retry") else 0
        opts = {"tools": KEFU_TOOLS, "max_tokens": 512, "temperature": 0.2}
        message = self.chat(messages, reply=self.tool_reply(name, args), **opts)
        while True:
            ok, _ = self.execute(message, messages)
            if not ok and retries > 0:
                retries -= 1
                message = self.chat(messages, reply=self.tool_reply(name, args), **opts)  # same call, arguments unchanged
                continue
            final = data["answer"] if ok else self.rng.choice(corpus.ORDER_LOOKUP_FAILED)
            self.chat(messages, reply={"content": final}, **opts)
            return final


class OrderFlow(_OpenAIFlow):
    """order-ops-agent-lab: order-planner plans, logistics-specialist loops over tool calls, then notify_user."""

    prefix, pool_size = "order", 4

    def __init__(self, lab: "Lab", genai, base_url: str) -> None:
        super().__init__(lab, genai, base_url)

        @genai.tool("query_logistics")
        def query_logistics(order_id: str):
            self.pause(0.05, 0.3)
            if self.run.design["scenario"] == "result_error":
                return dict(LOGISTICS_RESULT_ERROR)
            return dict({"order_id": order_id}, **self.run.data["logistics"])

        @genai.tool("submit_redirect")
        def submit_redirect(order_id: str, address: str):
            self.pause(0.05, 0.2)
            return {"task_id": self.run.data["task_id"], "status": "queued"}

        @genai.tool("get_task_status")
        def get_task_status(task_id: str):
            self.pause(0.02, 0.08)
            return self.run.data["statuses"].pop(0)

        @genai.tool("notify_user")
        def notify_user(user: str, text: str):
            self.pause(0.01, 0.04)
            return {"sent": True, "channel": "app_push"}

        @genai.agent("logistics-specialist")
        def specialist(question: str):
            genai.annotate(input=question)
            reply = self.handle(question)
            genai.annotate(output=reply)
            return reply

        @genai.agent("order-planner")
        def planner(question: str):
            self.capture_root()
            genai.annotate(input=question)
            self.chat([{"role": "system", "content": PLANNER_SYSTEM}, {"role": "user", "content": question}],
                      reply={"content": self.run.data["plan"]}, max_tokens=256, temperature=0.0)
            reply = self.run.rec.call_agent(specialist, question)
            self.run.rec.call_tool(notify_user, "notify_user", {"user": self.run.session["user"], "text": reply})
            genai.annotate(output=reply)
            return reply

        self.tools = {"query_logistics": query_logistics, "submit_redirect": submit_redirect, "get_task_status": get_task_status}
        self.root = planner

    def prepare(self, d: dict, session: dict, rec: Recorder) -> RunState:
        rng = self.rng
        oid = corpus.order_id(rng)
        city = rng.choice(corpus.CITIES)
        data: dict[str, Any] = {"oid": oid, "tier": rng.choice(["vip", "standard", "standard"])}
        if d["scenario"] == "ctl_poll":
            addr = corpus.address(rng)
            question = rng.choice(corpus.REDIRECT_QUESTIONS).format(oid=oid, address=addr)
            task_id = f"T-{rng.getrandbits(24):06x}"
            data.update(address=addr, task_id=task_id, statuses=self._statuses(d["polls"], task_id, oid, addr),
                        final=rng.choice(corpus.REDIRECT_REPLIES).format(address=addr),
                        plan=json.dumps({"steps": ["submit_redirect", "get_task_status", "reply_user", "notify_user"],
                                         "owner": "logistics-specialist"}, ensure_ascii=False))
        else:
            question, _ = corpus.fill(rng.choice(corpus.SHIPMENT_QUESTIONS), rng, oid=oid)
            stuck = d["scenario"] == "loop_max_steps"
            updated = dt.datetime.now() - (dt.timedelta(days=3, hours=rng.randint(0, 8)) if stuck else dt.timedelta(hours=rng.randint(1, 12)))
            data.update(
                logistics={"carrier": rng.choice(["顺丰", "中通", "京东物流"]), "node": f"{city}转运中心",
                           "status": "in_transit" if stuck else rng.choice(["in_transit", "out_for_delivery"]),
                           "updated_at": f"{updated:%Y-%m-%d %H:%M}"},
                final=rng.choice(corpus.LOGISTICS_FAILED if d["scenario"] == "result_error" else corpus.LOGISTICS_REPLIES).format(city=city),
                plan=json.dumps({"steps": ["query_logistics", "reply_user", "notify_user"], "owner": "logistics-specialist"}, ensure_ascii=False))
        return RunState(d, session, question, rec, data)

    def _statuses(self, n: int, task_id: str, oid: str, addr: str) -> list[dict]:
        """Poll results that always move forward and end with succeeded."""
        done = {"task_id": task_id, "status": "succeeded", "progress": 100,
                "result": {"order_id": oid, "new_address": addr, "carrier": "顺丰", "eta": "后天"}}
        if n == 1:
            return [done]
        middle = sorted(self.rng.sample(range(10, 96, 5), n - 2))
        return ([{"task_id": task_id, "status": "queued", "progress": 0}]
                + [{"task_id": task_id, "status": "running", "progress": p} for p in middle] + [done])

    def session_tags(self) -> dict:
        return {"channel": "app", "tier": self.run.data["tier"]}

    def handle(self, question: str) -> str:
        d, data = self.run.design, self.run.data
        messages = [{"role": "system", "content": SPECIALIST_SYSTEM}, {"role": "user", "content": question}]
        opts = {"tools": ORDER_TOOLS, "max_tokens": 512, "temperature": 0.2}
        if d["scenario"] == "loop_max_steps":
            limit = self.cfg.step_limit
            for _ in range(limit):
                message = self.chat(messages, reply=self.tool_reply("query_logistics", {"order_id": data["oid"]}, "物流还没有更新，我再查一次。"), **opts)
                self.execute(message, messages)
            raise GraphRecursionError(f"Recursion limit of {2 * limit + 1} reached without hitting a stop condition. "
                                      "You can increase the limit by setting the recursion_limit config key.")
        if d["scenario"] == "ctl_poll":
            message = self.chat(messages, reply=self.tool_reply("submit_redirect", {"order_id": data["oid"], "address": data["address"]}), **opts)
            _, task = self.execute(message, messages)
            for i in range(d["polls"]):
                if i:
                    self.pause(0.2, 0.5)  # back off between polls
                message = self.chat(messages, reply=self.tool_reply("get_task_status", {"task_id": task["task_id"]}), **opts)
                self.execute(message, messages)
        else:
            message = self.chat(messages, reply=self.tool_reply("query_logistics", {"order_id": data["oid"]}), **opts)
            self.execute(message, messages)
        self.chat(messages, reply={"content": data["final"]}, **opts)
        return data["final"]


class RagFlow(_Flow):
    """kb-qa-agent-lab: a fixed pipeline on the native DashScope SDK: rewrite, embed, search, answer."""

    prefix, pool_size = "rag", 5

    def __init__(self, lab: "Lab", genai, base_url: str) -> None:
        super().__init__(lab, genai)
        import dashscope
        from dashscope import Generation, TextEmbedding

        dashscope.base_http_api_url = f"{base_url}/api/v1"
        dashscope.api_key = "sk-local"
        self.Generation, self.TextEmbedding = Generation, TextEmbedding

        @genai.tool("vector_search")
        def vector_search(query: str, top_k: int):
            self.pause(0.03, 0.2)
            return self.run.data["hits"][:top_k]

        @genai.tool("get_document")
        def get_document(doc: str, mode: str):
            self.pause(0.05, 0.3)
            return corpus.fulltext_result(HANDBOOKS[doc])

        @genai.agent("kb-assistant")
        def kb_assistant(question: str):
            self.capture_root()
            genai.annotate(input=question)
            answer = self.answer(question)
            genai.annotate(output=answer)
            return answer

        self.vector_search, self.get_document, self.root = vector_search, get_document, kb_assistant

    def _snippets(self, top: tuple[str, str] | None, low: bool) -> list[dict]:
        """Three short passages: the matching one first (if any), then unrelated ones."""
        rng = self.rng
        facts = [(t["doc"], fact) for t in corpus.KB_TOPICS.values() for _, _, fact, _ in t["qa"] if top is None or fact != top[1]]
        others = rng.sample(facts, 3 if top is None else 2)
        if low:
            scores = sorted((round(rng.uniform(0.18, 0.35), 3) for _ in others), reverse=True)
        else:
            scores = sorted((round(rng.uniform(0.62, 0.79), 3) for _ in others), reverse=True)
        hits = [{"doc": doc, "score": s, "content": fact} for (doc, fact), s in zip(others, scores)]
        if top is not None:
            hits.insert(0, {"doc": top[0], "score": round(rng.uniform(0.80, 0.93), 3), "content": top[1]})
        return hits

    def prepare(self, d: dict, session: dict, rec: Recorder) -> RunState:
        rng = self.rng
        data: dict[str, Any] = {"dept": rng.choice(corpus.KB_SYSTEM_DEPTS)}
        scenario = d["scenario"]
        if scenario == "knowledge_gap":
            question, keywords = rng.choice(corpus.GAP_TOPICS[d["gap_topic"]])
            data.update(keywords=keywords, hits=self._snippets(None, low=True), answer=rng.choice(corpus.GAP_ANSWERS[d["answer_kind"]]))
            return RunState(d, session, question, rec, data)
        topic = corpus.KB_TOPICS[d["kb_topic"]]
        if scenario == "ctl_fulltext":
            question = rng.choice(corpus.FULLTEXT_QUESTIONS).format(title=topic["handbook_title"])
            data.update(keywords=f"{topic['handbook_title']} 全文", doc=topic["handbook"], answer=corpus.fulltext_summary(d["kb_topic"]))
        elif scenario == "truncation":
            question, keywords = rng.choice(topic["long"])
            _, _, fact, _ = rng.choice(topic["qa"])
            data.update(keywords=keywords, hits=self._snippets((topic["doc"], fact), low=False),
                        answer=corpus.truncated_answer(d["kb_topic"], TRUNCATION_MAX_TOKENS))
        else:
            question, keywords, fact, answer = rng.choice(topic["qa"])
            if scenario in ("big_return", "big_return_no_usage"):
                # The search returns the full text of three documents instead of passages.
                others = rng.sample([k for k in corpus.KB_TOPICS if k != d["kb_topic"]], 2)
                scores = [round(rng.uniform(0.80, 0.93), 3)] + sorted((round(rng.uniform(0.62, 0.79), 3) for _ in others), reverse=True)
                hits = [{"doc": corpus.KB_TOPICS[k]["doc"], "score": s, "content": corpus.kb_document(k)}
                        for k, s in zip([d["kb_topic"]] + others, scores)]
            else:
                hits = self._snippets((topic["doc"], fact), low=False)
            data.update(keywords=keywords, hits=hits, answer=answer)
        return RunState(d, session, question, rec, data)

    def session_tags(self) -> dict:
        return {"dept": self.run.data["dept"]}

    def generate(self, messages: list, *, reply: dict, max_tokens: int, temperature: float) -> str:
        if self.run.gateway:
            reply["gateway"] = True
        self.lab.slot.push(reply)

        def call():
            r = self.Generation.call(model=self.run.design["model"], result_format="message", messages=messages,
                                     max_tokens=max_tokens, temperature=temperature)
            if r.status_code != 200:
                raise RuntimeError(f"dashscope {r.code}: {r.message}")
            return r

        return self.run.rec.call_llm(reply, call).output.choices[0].message.content

    def answer(self, question: str) -> str:
        d, data, rec = self.run.design, self.run.data, self.run.rec
        no_usage = d["scenario"] == "big_return_no_usage"
        keywords = self.generate([{"role": "system", "content": REWRITE_SYSTEM}, {"role": "user", "content": question}],
                                 reply={"content": data["keywords"], "no_usage": no_usage}, max_tokens=64, temperature=0.1)
        if d["scenario"] == "ctl_fulltext":
            doc = rec.call_tool(self.get_document, "get_document", {"doc": data["doc"], "mode": "full"})
            context = f"{question}\n\n文档全文：{json.dumps(doc, ensure_ascii=False)}"
            return self.generate([{"role": "system", "content": ANSWER_SYSTEM}, {"role": "user", "content": context}],
                                 reply={"content": data["answer"]}, max_tokens=1024, temperature=0.3)
        rec.embedding()
        self.TextEmbedding.call(model="text-embedding-v3", input=keywords)
        hits = rec.call_tool(self.vector_search, "vector_search", {"query": keywords, "top_k": 3})
        context = f"{question}\n\n检索结果：{json.dumps(hits, ensure_ascii=False)}"
        reply: dict[str, Any] = {"content": data["answer"], "no_usage": no_usage}
        if d["scenario"] == "truncation":
            reply.update(finish_reason="length", output_tokens=TRUNCATION_MAX_TOKENS)
        return self.generate([{"role": "system", "content": ANSWER_SYSTEM}, {"role": "user", "content": context}],
                             reply=reply, max_tokens=TRUNCATION_MAX_TOKENS, temperature=0.3)


FLOWS = {"kefu": KefuFlow, "order": OrderFlow, "rag": RagFlow}


# ---------------------------------------------------------------------------
# Entry points used by mock_traffic.main().
# ---------------------------------------------------------------------------


def mask_exception_stacktraces() -> None:
    """Lab mode with code location off: exception events keep exception.type and exception.message, but
    exception.stacktrace becomes the one line from traceback.format_exception_only ("<type>: <message>"). The full stack
    would name mock_lab.py and its functions, revealing the generator.

    Wraps the OTel SDK's Span.record_exception once per process (the SDK applies the attributes passed in over its
    defaults); the lab process runs only lab flows.
    """
    import traceback

    from opentelemetry.sdk.trace import Span

    original = Span.record_exception
    if getattr(original, "_lab_masked", False):
        return

    def record_exception(self, exception, attributes=None, timestamp=None, escaped=False):
        attrs = dict(attributes or {})
        try:
            attrs["exception.stacktrace"] = "".join(traceback.format_exception_only(type(exception), exception)).strip()
        except Exception:  # noqa: BLE001
            attrs["exception.stacktrace"] = type(exception).__qualname__
        return original(self, exception, attributes=attrs, timestamp=timestamp, escaped=escaped)

    record_exception._lab_masked = True  # type: ignore[attr-defined]
    Span.record_exception = record_exception  # type: ignore[method-assign]


def quiet_http_logs() -> None:
    """One INFO line per HTTP request adds up to hundreds of MB a month; keep HTTP client logs at WARNING."""
    for name in ("httpx", "httpx2", "httpcore", "httpcore2", "urllib3", "requests", "aiohttp", "openai", "dashscope"):
        logging.getLogger(name).setLevel(logging.WARNING)


class Lab:
    def __init__(self, profile: str, app: str, cfg: LabConfig, force: dict) -> None:
        self.profile, self.app, self.cfg, self.force = profile, app, cfg, force
        seed = cfg.seed
        self.rng = random.Random(seed)  # design draws and run content, caller thread only
        self.tool_rng = random.Random(None if seed is None else f"{seed}/tools")  # tool latency, caller thread
        self.server_rng = random.Random(None if seed is None else f"{seed}/server")  # model latency and cache hits, server thread
        # Gateway draws use their own generator, so turning the gateway on or off never shifts the design draws.
        self.gateway_rng = random.Random(None if seed is None else f"{seed}/gateway")
        self.gateway: Gateway | None = None
        self.score_sender: ScoreSender | None = None
        self.slot = ReplySlot()
        self._score_warned: set[str] = set()

    def plan(self, n: int) -> str:
        return json.dumps(plan_counts(self.profile, self.cfg, self.rng, n, self.force), ensure_ascii=False, sort_keys=False)

    def _model_latency(self, base: float) -> None:
        d = min(self.server_rng.lognormvariate(0, 0.35) * base * self.cfg.latency_scale, 3.6)
        if d > 0:
            time.sleep(d)

    def handler(self, base_cls: type, tokens_for: Callable[[str], int]) -> type:
        if self.cfg.gateway_rate > 0 and self.gateway is None:
            self.gateway = Gateway(self.cfg.gateway_app, self.cfg.env_name)
        return make_handler(base_cls, self.slot, tokens_for, self._model_latency, self.server_rng, self.gateway)

    def _draw_gateway(self) -> bool:
        rate = self.cfg.gateway_rate
        if self.gateway is None or rate <= 0:
            return False
        return rate >= 1 or self.gateway_rng.random() < rate

    def close(self) -> None:
        """Send the pending delayed scores and flush the gateway's spans before the process exits."""
        if self.score_sender is not None:
            try:
                self.score_sender.close()
            except Exception:  # noqa: BLE001
                log.exception("lab scores: close failed")
        if self.gateway is not None:
            try:
                self.gateway.close()
            except Exception:  # noqa: BLE001
                log.exception("lab gateway: shutdown failed")

    def build(self, genai, base_url: str, *, sessions: type, echo: bool, clock: Callable[[], dt.datetime] | None = None) -> Callable[[float], None]:
        """Return run_once(fault_rate). MOCK_FAULT_RATE is ignored: lab errors come only from the designed scenarios."""
        if genai.diagnostics().get("code_location") is False:  # lab defaults FLASHCAT_CODE_LOCATION to false
            mask_exception_stacktraces()
        flow = FLOWS[self.profile](self, genai, base_url)
        pool = sessions(flow.prefix, flow.pool_size)
        writer = LabelWriter(self.cfg.label_dir, self.app, self.cfg.keep_days, clock)
        counter = itertools.count(1)
        if self.profile == "order" and self.cfg.score_rate > 0:
            self.score_sender = ScoreSender(latency_scale=self.cfg.latency_scale, sync=echo)
            if not self.score_sender.available():
                log.warning("lab scores: the endpoint does not end with /v1/traces (FLASHCAT_ENDPOINT or "
                            "OTEL_EXPORTER_OTLP_*), ticket_resolved scores are not sent")

        def run_once(_fault_rate: float) -> None:
            self.slot.clear()
            design = draw(self.profile, self.cfg, self.rng, self.force)
            started = writer.now()
            seq = next(counter)
            session = pool.pick()
            rec = Recorder()
            run = flow.prepare(design, session, rec)
            run.gateway = self._draw_gateway()
            flow.run = run
            try:
                with genai.session(conversation_id=session["id"], user_id=session["user"], tags=flow.session_tags()):
                    rec.call_agent(flow.root, run.question, root=True)
            finally:
                # After the run, outside its spans; also when it raised (loop_max_steps).
                later = self._send_scores(genai, run)
                self._finish(writer, run, started, seq, echo)
                for score, delay in later:
                    self.score_sender.send_later(score, delay)

        return run_once

    def _warn_score(self, key: str, message: str, *args) -> None:
        if key not in self._score_warned:
            self._score_warned.add(key)
            log.warning(message, *args)

    def _send_scores(self, genai, run: RunState) -> list[tuple[dict, float]]:
        """Draw this run's scores, send the SDK ones now and return the /v1/scores ones to post later.

        Only scores that were handed to the SDK or scheduled go into the label's expect.scores.
        """
        later: list[tuple[dict, float]] = []
        try:
            drawn = draw_scores(self.profile, run.design, self.cfg, self.rng)
            rec = run.rec
            for sc in drawn:
                if not rec.trace_id:
                    continue
                if sc["entry"] == "otlp":
                    # A thumbs-down arriving after the answer: the saved trace ID, no active span.
                    if genai.score(sc["name"], value=sc["value"], source=sc["source"], trace_id=rec.trace_id,
                                   session_id=run.session["id"]):
                        rec.scores.append(score_label(sc))
                    else:
                        self._warn_score("sdk", "lab scores: genai.score() returned False, see diagnostics()['scores']")
                elif self.score_sender is not None and self.score_sender.available():
                    body = {"trace_id": rec.trace_id, "session_id": run.session["id"], "app": self.app,
                            "env": self.cfg.env_name, "name": sc["name"], "value": sc["value"], "source": sc["source"],
                            "author": sc["author"]}
                    later.append((body, sc["delay_s"]))
                    rec.scores.append(score_label(sc))
        except Exception:  # noqa: BLE001  Scores never break a run.
            log.exception("lab scores: cannot send the scores of this run")
        return later

    def _finish(self, writer: LabelWriter, run: RunState, started: dt.datetime, seq: int, echo: bool) -> None:
        try:
            line = json.dumps(self.label(run, started, seq), ensure_ascii=False)
        except Exception:  # noqa: BLE001
            log.exception("lab labels: cannot build the label")
            return
        writer.write(line, started.date())
        if echo:
            print(f"LAB_LABEL {line}", flush=True)

    def label(self, run: RunState, started: dt.datetime, seq: int) -> dict:
        d, rec = run.design, run.rec
        return {
            "v": 2, "ts": started.isoformat(timespec="milliseconds"), "app": self.app, "env": self.cfg.env_name,
            "profile": self.profile, "trace_id": rec.trace_id, "root_span_id": rec.root_span_id,
            "session_id": run.session["id"], "user_id": run.session["user"], "seq": seq, "forced": d["forced"],
            "scenario": d["scenario"], "control": d["control"], "intent": d["intent"], "tone": d["tone"], "paste": d["paste"],
            "gap": d["gap"], "gap_topic": d["gap_topic"], "answer_kind": d["answer_kind"], "kb_topic": d["kb_topic"],
            "model": d["model"], "input": run.question, "expect": rec.expect(),
            "gateway": run.gateway,
        }


def prepare(profile: str, app: str, force_text: str | None, *, default_apps, script_dir: str | None = None) -> Lab:
    """Validate the lab configuration and the application name. Exits with code 2 on any problem, before the SDK starts."""
    quiet_http_logs()
    try:
        cfg = load_config(profile, os.environ, script_dir)
        force = parse_force(force_text, profile)
    except ConfigError as e:
        print(f"lab mode: {e}", file=sys.stderr)
        raise SystemExit(2) from None
    if app in default_apps and not cfg.allow_default_app:
        print(f"lab mode: refusing to report lab runs as the demo application {app!r}; "
              f"pass --app (for example --app {app}-lab) or set MOCK_APP_SUFFIX=-lab", file=sys.stderr)
        raise SystemExit(2)
    return Lab(profile, app, cfg, force)
