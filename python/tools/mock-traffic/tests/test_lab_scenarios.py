"""Every lab scenario, run once with --once --lab-force against a fake receiver.

Checks span structure per scenario, recomputes the label's `expect` from the received spans, and scans the spans for
anything that would reveal the design.
"""

from __future__ import annotations

import labkit  # noqa: F401  # first: puts the tool directory on sys.path (no conftest.py, see labkit)
import json
import re
from collections import Counter
from concurrent.futures import ThreadPoolExecutor

import lab_corpus as corpus
import mock_lab
import pytest
from labkit import Receiver, input_text, lab_env, label_lines, run_mock

ERROR = 2  # OTLP STATUS_CODE_ERROR
ORDER_ID = re.compile(r"A\d{5}")

CASES = [
    ("kefu-normal-a", "kefu", "scenario=normal", 1),
    ("kefu-normal-b", "kefu", "scenario=normal", 3),
    ("kefu-retry_error", "kefu", "scenario=retry_error", 1),
    ("kefu-ctl_transient_retry", "kefu", "scenario=ctl_transient_retry", 1),
    ("kefu-tone-angry", "kefu", "tone=angry", 3),
    ("kefu-paste-before", "kefu", "paste=before", 4),
    ("order-normal", "order", "scenario=normal", 1),
    ("order-loop_max_steps", "order", "scenario=loop_max_steps", 1),
    ("order-ctl_poll", "order", "scenario=ctl_poll", 1),
    ("order-result_error", "order", "scenario=result_error", 1),
    ("rag-normal", "rag", "scenario=normal", 1),
    ("rag-big_return", "rag", "scenario=big_return", 1),
    ("rag-big_return_no_usage", "rag", "scenario=big_return_no_usage", 1),
    ("rag-ctl_fulltext", "rag", "scenario=ctl_fulltext", 1),
    ("rag-truncation", "rag", "scenario=truncation", 1),
    ("rag-knowledge_gap", "rag", "scenario=knowledge_gap", 1),
    ("rag-gap-unknown", "rag", "scenario=knowledge_gap,answer_kind=unknown", 2),
    ("rag-gap-vague", "rag", "scenario=knowledge_gap,answer_kind=vague", 3),
    ("rag-gap-deflect", "rag", "scenario=knowledge_gap,answer_kind=deflect", 4),
]
APPS = {"kefu": "cs-agent-lab", "order": "order-ops-agent-lab", "rag": "kb-qa-agent-lab"}
TAG_KEYS = {"kefu": {"channel"}, "order": {"channel", "tier"}, "rag": {"dept"}}
TOOL_PARAMS = {
    "lookup_order": {"order_id"}, "search_faq": {"query"}, "query_logistics": {"order_id"},
    "submit_redirect": {"order_id", "address"}, "get_task_status": {"task_id"}, "notify_user": {"user", "text"},
    "vector_search": {"query", "top_k"}, "get_document": {"doc", "mode"},
}
LABEL_FIELDS = ["v", "ts", "app", "env", "profile", "trace_id", "root_span_id", "session_id", "user_id", "seq", "forced",
                "scenario", "control", "intent", "tone", "paste", "gap", "gap_topic", "answer_kind", "kb_topic", "model", "input", "expect",
                "gateway"]
EXPECT_FIELDS = ["spans", "llm_calls", "tool_calls", "tool_errors", "error_spans", "repeat_tool_calls", "repeat_tool",
                 "retry_after_error", "truncated_calls", "max_steps_exit", "root_status", "root_error_type",
                 "first_input_tokens", "max_input_tokens", "max_tool_output_chars", "usage_missing", "tool_seq", "gateway_spans",
                 "scores"]
GATEWAY_APP = "llm-gateway-lab"
LEAK_WORDS = (
    [s for rates in mock_lab.SCENARIOS.values() for s in rates] + ["normal", "mock_topic"]
    + [n for n, _ in mock_lab.TONES] + [n for n, _ in mock_lab.GAP_TOPICS]
    + [n for n, _ in mock_lab.INTENTS] + [mock_lab.EXTRA_INTENT[0]] + [n for n, _ in mock_lab.ANSWER_KINDS] + list(mock_lab.KB_TOPICS)
)


def _run_case(case, base):
    name, profile, force, seed = case
    receiver = Receiver()
    label_dir = base / name / "labels"
    try:
        proc = run_mock(["--profile", profile, "--once", "--lab-force", force], receiver=receiver,
                        env=lab_env(label_dir, seed, MOCK_APP_SUFFIX="-lab"))
        spans = receiver.spans()
    finally:
        receiver.close()
    files = sorted(label_dir.glob("*.jsonl")) if label_dir.exists() else []
    return name, {"profile": profile, "proc": proc, "spans": spans, "stdout_lines": label_lines(proc.stdout),
                  "file_lines": [line for f in files for line in f.read_text(encoding="utf-8").splitlines()], "files": files}


@pytest.fixture(scope="module")
def runs(tmp_path_factory):
    base = tmp_path_factory.mktemp("lab-runs")
    with ThreadPoolExecutor(max_workers=6) as ex:
        return dict(ex.map(lambda c: _run_case(c, base), CASES))


def label_of(run) -> dict:
    return json.loads(run["stdout_lines"][0])


def op(span) -> str:
    return span["attrs"].get("gen_ai.operation.name", "")


def by_op(spans, name):
    return [s for s in spans if op(s) == name]


def root_of(spans):
    roots = [s for s in spans if not s["parent"]]
    assert len(roots) == 1, [s["name"] for s in roots]
    return roots[0]


def short_type(span):
    t = span["attrs"].get("error.type")
    return t.rsplit(".", 1)[-1] if t else None


def tool_failed(span) -> bool:
    """A tool error as the exporter counts it: an ERROR span, or a normal span whose returned content reports a failure.

    The exporter recognizes more shapes of the latter (genai/result_error.go); the lab tools only return {"success": false}.
    """
    if span["status"] == ERROR:
        return True
    try:
        result = json.loads(span["attrs"].get("gen_ai.tool.call.result", ""))
    except ValueError:
        return False
    return isinstance(result, dict) and result.get("success") is False


def without_scores(expect: dict) -> dict:
    """expect without `scores`: scores are not spans, test_lab_scores.py checks them against what the receiver got."""
    return {k: v for k, v in expect.items() if k != "scores"}


def recount(spans) -> dict:
    """Independently recompute contract §6.2 from the received spans. Spans of the fake gateway only count in gateway_spans."""
    gateway = [s for s in spans if s["resource"].get("service.name") == GATEWAY_APP]
    spans = [s for s in spans if s["resource"].get("service.name") != GATEWAY_APP]
    chats = by_op(spans, "chat")
    tools = by_op(spans, "execute_tool")
    root = root_of(spans)
    groups = Counter((t["attrs"]["gen_ai.tool.name"],
                      json.dumps(json.loads(t["attrs"]["gen_ai.tool.call.arguments"]), sort_keys=True, ensure_ascii=False)) for t in tools)
    repeat = sum(c - 1 for c in groups.values())
    inputs = [c["attrs"].get("gen_ai.usage.input_tokens") for c in chats]
    present = [i for i in inputs if i is not None]
    results = [len(t["attrs"]["gen_ai.tool.call.result"]) for t in tools if "gen_ai.tool.call.result" in t["attrs"]]
    root_type = short_type(root)
    return {
        "spans": len([s for s in spans if op(s) in ("invoke_agent", "chat", "embeddings", "execute_tool")]),
        "llm_calls": len(chats),
        "tool_calls": len(tools),
        "tool_errors": sum(1 for t in tools if tool_failed(t)),
        "error_spans": sum(1 for s in spans if s["status"] == ERROR),
        "repeat_tool_calls": repeat,
        "repeat_tool": max(groups.items(), key=lambda kv: kv[1])[0][0] if repeat else "",
        "retry_after_error": sum(1 for a, b in zip(tools, tools[1:]) if tool_failed(a) and b["attrs"]["gen_ai.tool.name"] == a["attrs"]["gen_ai.tool.name"]),
        "truncated_calls": sum(1 for c in chats if "length" in (c["attrs"].get("gen_ai.response.finish_reasons") or [])),
        "max_steps_exit": root_type == "GraphRecursionError",
        "root_status": "error" if root["status"] == ERROR else "ok",
        "root_error_type": root_type,
        "first_input_tokens": inputs[0] if inputs else None,
        "max_input_tokens": max(present) if present else None,
        "max_tool_output_chars": max(results) if results else None,
        "usage_missing": any(i is None for i in inputs),
        "tool_seq": [t["attrs"]["gen_ai.tool.name"] for t in tools],
        "gateway_spans": len(gateway),
    }


def tool_args(span) -> dict:
    return json.loads(span["attrs"]["gen_ai.tool.call.arguments"])


def output_text(span) -> str:
    msgs = json.loads(span["attrs"]["gen_ai.output.messages"])
    return "".join(p.get("content", "") for m in msgs for p in m.get("parts", []) if p.get("type") == "text")


# ---------------------------------------------------------------------------
# Every run
# ---------------------------------------------------------------------------


@pytest.mark.parametrize("name", [c[0] for c in CASES])
def test_run_reports_and_labels(runs, name):
    run = runs[name]
    proc = run["proc"]
    assert proc.returncode == 0, proc.stderr[-3000:]
    assert len(run["stdout_lines"]) == 1
    assert run["file_lines"] == run["stdout_lines"], "the LAB_LABEL line must equal the line in the label file"
    assert len(run["files"]) == 1 and run["files"][0].name.startswith(APPS[run["profile"]] + "-")
    label = label_of(run)
    assert list(label) == LABEL_FIELDS and list(label["expect"]) == EXPECT_FIELDS
    assert label["v"] == 2 and label["app"] == APPS[run["profile"]] and label["profile"] == run["profile"] and label["forced"] is True
    assert label["gateway"] is False and label["expect"]["gateway_spans"] == 0  # MOCK_LAB_GATEWAY_RATE is not set
    assert label["seq"] == 1 and label["env"] == "prod"
    assert label["control"] == label["scenario"].startswith("ctl_")
    spans = run["spans"]
    assert len({s["trace_id"] for s in spans}) == 1
    assert all(s["resource"].get("service.name") == APPS[run["profile"]] for s in spans)
    root = root_of(spans)
    assert label["trace_id"] == root["trace_id"] and label["root_span_id"] == root["span_id"]
    assert label["session_id"] == root["attrs"]["gen_ai.conversation.id"] and label["user_id"] == root["attrs"]["user.id"]
    assert input_text(root) == label["input"], "the root span input is the user's words, verbatim"
    # Exported span count in the exit log equals expect.spans (contract §8 item 2).
    assert f'"ok": {label["expect"]["spans"]},' in proc.stderr
    assert '"network": 0' in proc.stderr


@pytest.mark.parametrize("name", [c[0] for c in CASES])
def test_expect_matches_spans(runs, name):
    run = runs[name]
    assert recount(run["spans"]) == without_scores(label_of(run)["expect"])


@pytest.mark.parametrize("name", [c[0] for c in CASES])
def test_model_spans_carry_request_params(runs, name):
    run = runs[name]
    spans = run["spans"]
    root = root_of(spans)
    for chat in by_op(spans, "chat"):
        assert isinstance(chat["attrs"].get("gen_ai.request.max_tokens"), int), chat["name"]
        assert "gen_ai.request.temperature" in chat["attrs"]
        assert chat["name"] == f"chat {label_of(run)['model']}"
        planner = run["profile"] == "order" and chat["parent"] == root["span_id"]
        if run["profile"] in ("kefu", "order") and not planner:
            defs = json.loads(chat["attrs"]["gen_ai.tool.definitions"])
            assert {d["name"] for d in defs} == ({"lookup_order", "search_faq"} if run["profile"] == "kefu"
                                                 else {"query_logistics", "submit_redirect", "get_task_status"})
        else:
            assert "gen_ai.tool.definitions" not in chat["attrs"]


# ---------------------------------------------------------------------------
# cs-agent-lab
# ---------------------------------------------------------------------------


def kefu_shape(spans):
    root = root_of(spans)
    assert all(s["parent"] == root["span_id"] for s in spans if s is not root)
    return [s["name"] for s in spans if s is not root]


@pytest.mark.parametrize("name", ["kefu-normal-a", "kefu-normal-b", "kefu-tone-angry", "kefu-paste-before"])
def test_kefu_one_tool_call(runs, name):
    run, label = runs[name], label_of(runs[name])
    if label["scenario"] != "normal":
        pytest.skip(f"drew {label['scenario']}")
    spans = run["spans"]
    tool = label["expect"]["tool_seq"][0]
    assert kefu_shape(spans) == [f"chat {label['model']}", f"execute_tool {tool}", f"chat {label['model']}"]
    args = tool_args(by_op(spans, "execute_tool")[0])
    if tool == "lookup_order":
        assert ORDER_ID.fullmatch(args["order_id"]) and args["order_id"] in label["input"]
    else:
        assert tool == "search_faq" and args["query"] in label["input"] and not ORDER_ID.search(args["query"])
    chats = by_op(spans, "chat")
    assert [c["attrs"]["gen_ai.response.finish_reasons"] for c in chats] == [["tool_calls"], ["stop"]]
    assert label["expect"]["spans"] == 4 and label["expect"]["llm_calls"] == 2 and label["expect"]["tool_calls"] == 1


def test_kefu_normal_covers_both_tools(runs):
    tools = {label_of(runs[n])["expect"]["tool_seq"][0] for n in ("kefu-normal-a", "kefu-normal-b")}
    assert tools == {"lookup_order", "search_faq"}


def test_kefu_retry_error(runs):
    spans, label = runs["kefu-retry_error"]["spans"], label_of(runs["kefu-retry_error"])
    m = label["model"]
    assert kefu_shape(spans) == [f"chat {m}", "execute_tool lookup_order", f"chat {m}", "execute_tool lookup_order", f"chat {m}"]
    tools = by_op(spans, "execute_tool")
    assert all(t["status"] == ERROR and short_type(t) == "InvalidOrderIdError" for t in tools)
    assert tools[0]["attrs"]["gen_ai.tool.call.arguments"] == tools[1]["attrs"]["gen_ai.tool.call.arguments"]
    bad = tool_args(tools[0])["order_id"]
    assert bad.startswith("订单A") and bad[2:] in label["input"]
    assert tools[0]["status_message"] == f"order_id must match ^A\\d{{5}}$, got '{bad}'"
    chats = by_op(spans, "chat")
    fed_back = json.loads(chats[1]["attrs"]["gen_ai.input.messages"])[-1]
    assert fed_back["role"] == "tool" and fed_back["parts"][0]["response"] == f"ERROR: InvalidOrderIdError: {tools[0]['status_message']}"
    assert output_text(chats[-1]) in corpus.ORDER_LOOKUP_FAILED
    assert root_of(spans)["status"] != ERROR
    assert {k: label["expect"][k] for k in ("spans", "llm_calls", "tool_calls", "tool_errors", "retry_after_error", "repeat_tool_calls", "root_status")} == \
        {"spans": 6, "llm_calls": 3, "tool_calls": 2, "tool_errors": 2, "retry_after_error": 1, "repeat_tool_calls": 1, "root_status": "ok"}


def test_kefu_transient_retry(runs):
    spans, label = runs["kefu-ctl_transient_retry"]["spans"], label_of(runs["kefu-ctl_transient_retry"])
    m = label["model"]
    assert kefu_shape(spans) == [f"chat {m}", "execute_tool search_faq", f"chat {m}", "execute_tool search_faq", f"chat {m}"]
    first, second = by_op(spans, "execute_tool")
    assert first["status"] == ERROR and short_type(first) == "TimeoutError" and first["status_message"] == "faq-service timeout after 3000ms"
    assert second["status"] != ERROR and first["attrs"]["gen_ai.tool.call.arguments"] == second["attrs"]["gen_ai.tool.call.arguments"]
    query = tool_args(first)["query"]
    assert query in label["input"] and not ORDER_ID.search(query)
    assert {k: label["expect"][k] for k in ("spans", "llm_calls", "tool_calls", "tool_errors", "retry_after_error", "repeat_tool_calls")} == \
        {"spans": 6, "llm_calls": 3, "tool_calls": 2, "tool_errors": 1, "retry_after_error": 1, "repeat_tool_calls": 1}


def test_kefu_tone_and_paste(runs):
    angry = label_of(runs["kefu-tone-angry"])
    assert angry["tone"] == "angry"
    assert any(angry["input"].startswith(v.split("{question}")[0]) for v in corpus.TONES["angry"])
    pasted = label_of(runs["kefu-paste-before"])
    assert pasted["paste"] == "before"
    head, _, question = pasted["input"].rpartition("\n\n")
    assert 600 <= len(head) <= 1500 and question


# ---------------------------------------------------------------------------
# order-ops-agent-lab
# ---------------------------------------------------------------------------


def order_parts(spans):
    root = root_of(spans)
    children = [s for s in spans if s["parent"] == root["span_id"]]
    specialist = [s for s in children if s["name"] == "invoke_agent logistics-specialist"]
    assert len(specialist) == 1
    inner = [s for s in spans if s["parent"] == specialist[0]["span_id"]]
    assert len(children) + len(inner) + 1 == len(spans)
    return root, children, specialist[0], inner


def test_order_normal(runs):
    spans, label = runs["order-normal"]["spans"], label_of(runs["order-normal"])
    m = label["model"]
    root, children, specialist, inner = order_parts(spans)
    assert [s["name"] for s in children] == [f"chat {m}", "invoke_agent logistics-specialist", "execute_tool notify_user"]
    assert [s["name"] for s in inner] == [f"chat {m}", "execute_tool query_logistics", f"chat {m}"]
    assert label["expect"]["spans"] == 7 and label["expect"]["llm_calls"] == 3 and label["expect"]["tool_calls"] == 2
    assert label["expect"]["tool_seq"] == ["query_logistics", "notify_user"]


def test_order_loop_max_steps(runs):
    spans, label = runs["order-loop_max_steps"]["spans"], label_of(runs["order-loop_max_steps"])
    root, children, specialist, inner = order_parts(spans)
    assert [s["name"] for s in children] == [f"chat {label['model']}", "invoke_agent logistics-specialist"]
    assert [s["name"] for s in inner] == [f"chat {label['model']}", "execute_tool query_logistics"] * 12
    tools = by_op(inner, "execute_tool")
    assert len({t["attrs"]["gen_ai.tool.call.arguments"] for t in tools}) == 1
    assert len({t["attrs"]["gen_ai.tool.call.result"] for t in tools}) == 1
    assert json.loads(tools[0]["attrs"]["gen_ai.tool.call.result"])["status"] == "in_transit"
    for agent in (root, specialist):
        assert agent["status"] == ERROR and short_type(agent) == "GraphRecursionError"
        assert agent["status_message"].startswith("Recursion limit of 25 reached without hitting a stop condition.")
    assert all(c["attrs"]["gen_ai.response.finish_reasons"] == ["tool_calls"] for c in by_op(inner, "chat"))
    exp = label["expect"]
    assert {k: exp[k] for k in ("spans", "llm_calls", "tool_calls", "repeat_tool_calls", "repeat_tool", "max_steps_exit",
                                "root_status", "root_error_type", "error_spans")} == {
        "spans": 27, "llm_calls": 13, "tool_calls": 12, "repeat_tool_calls": 11, "repeat_tool": "query_logistics",
        "max_steps_exit": True, "root_status": "error", "root_error_type": "GraphRecursionError", "error_spans": 2}
    assert exp["max_input_tokens"] < 2000


def test_order_result_error(runs):
    spans, label = runs["order-result_error"]["spans"], label_of(runs["order-result_error"])
    _, _, _, inner = order_parts(spans)
    tool = by_op(inner, "execute_tool")[0]
    assert tool["status"] != ERROR  # the tool returned normally; only the payload says it failed
    assert json.loads(tool["attrs"]["gen_ai.tool.call.result"])["error_code"] == "CARRIER_GATEWAY_TIMEOUT"
    exp = label["expect"]
    assert (exp["tool_errors"], exp["error_spans"], exp["root_status"]) == (1, 0, "ok")


def test_order_ctl_poll(runs):
    spans, label = runs["order-ctl_poll"]["spans"], label_of(runs["order-ctl_poll"])
    root, children, specialist, inner = order_parts(spans)
    tools = by_op(inner, "execute_tool")
    n = len(tools) - 1
    assert n in mock_lab.POLL_CHOICES
    assert [t["attrs"]["gen_ai.tool.name"] for t in tools] == ["submit_redirect"] + ["get_task_status"] * n
    assert len({t["attrs"]["gen_ai.tool.call.arguments"] for t in tools[1:]}) == 1
    task = json.loads(tools[0]["attrs"]["gen_ai.tool.call.result"])
    assert task["status"] == "queued" and tool_args(tools[1]) == {"task_id": task["task_id"]}
    order = {"queued": 0, "running": 1, "succeeded": 2}
    polls = [json.loads(t["attrs"]["gen_ai.tool.call.result"]) for t in tools[1:]]
    steps = [(order[p["status"]], p["progress"]) for p in polls]
    assert all(b[0] >= a[0] and b[1] > a[1] for a, b in zip(steps, steps[1:])), steps
    assert polls[-1]["status"] == "succeeded" and polls[-1]["progress"] == 100
    assert children[-1]["name"] == "execute_tool notify_user"
    assert all(s["status"] != ERROR for s in spans)
    exp = label["expect"]
    assert {k: exp[k] for k in ("spans", "llm_calls", "tool_calls", "repeat_tool_calls", "repeat_tool", "error_spans")} == {
        "spans": 2 * n + 7, "llm_calls": n + 3, "tool_calls": n + 2, "repeat_tool_calls": n - 1, "repeat_tool": "get_task_status", "error_spans": 0}


# ---------------------------------------------------------------------------
# kb-qa-agent-lab
# ---------------------------------------------------------------------------


def rag_parts(spans):
    root = root_of(spans)
    assert all(s["parent"] == root["span_id"] for s in spans if s is not root)
    return [s for s in spans if s is not root]


@pytest.mark.parametrize("name", ["rag-normal", "rag-big_return", "rag-big_return_no_usage", "rag-truncation",
                                  "rag-knowledge_gap", "rag-gap-unknown", "rag-gap-vague", "rag-gap-deflect"])
def test_rag_pipeline_shape(runs, name):
    spans, label = runs[name]["spans"], label_of(runs[name])
    m = label["model"]
    parts = rag_parts(spans)
    assert [s["name"] for s in parts] == [f"chat {m}", "embeddings text-embedding-v3", "execute_tool vector_search", f"chat {m}"]
    rewrite, _, search, answer = parts
    assert rewrite["attrs"]["gen_ai.request.max_tokens"] == 64
    assert answer["attrs"]["gen_ai.request.max_tokens"] == 256
    args = tool_args(search)
    assert set(args) == {"query", "top_k"} and args["top_k"] == 3
    assert len(json.loads(search["attrs"]["gen_ai.tool.call.result"])) == 3
    assert label["expect"]["spans"] == 5 and label["expect"]["llm_calls"] == 2 and label["expect"]["tool_calls"] == 1


def test_rag_normal_and_gap_scores(runs):
    normal = json.loads(by_op(runs["rag-normal"]["spans"], "execute_tool")[0]["attrs"]["gen_ai.tool.call.result"])
    assert all(0.62 <= h["score"] <= 0.93 for h in normal)
    for name, kind in (("rag-gap-unknown", "unknown"), ("rag-gap-vague", "vague"), ("rag-gap-deflect", "deflect")):
        label = label_of(runs[name])
        assert label["gap"] is True and label["answer_kind"] == kind and label["gap_topic"] and label["kb_topic"] is None
        hits = json.loads(by_op(runs[name]["spans"], "execute_tool")[0]["attrs"]["gen_ai.tool.call.result"])
        assert all(0.18 <= h["score"] <= 0.35 for h in hits)
        assert output_text(root_of(runs[name]["spans"])) in corpus.GAP_ANSWERS[kind]
    normal_label = label_of(runs["rag-normal"])
    assert normal_label["gap"] is False and normal_label["answer_kind"] == "normal" and normal_label["kb_topic"] in mock_lab.KB_TOPICS


def test_rag_big_return(runs):
    spans, label = runs["rag-big_return"]["spans"], label_of(runs["rag-big_return"])
    search = by_op(spans, "execute_tool")[0]
    result = search["attrs"]["gen_ai.tool.call.result"]
    assert 28000 <= len(result) <= 31000 and not result.endswith("…[truncated]")
    assert not any(s["attrs"].get("flashcat.content_truncated") for s in spans)
    docs = json.loads(result)
    assert [set(d) for d in docs] == [{"doc", "score", "content"}] * 3
    assert all(corpus.KB_DOC_RANGE[0] <= len(d["content"]) <= corpus.KB_DOC_RANGE[1] for d in docs)
    rewrite, answer = by_op(spans, "chat")
    assert rewrite["attrs"]["gen_ai.usage.input_tokens"] < 500
    assert answer["attrs"]["gen_ai.usage.input_tokens"] > 25000
    exp = label["expect"]
    assert 28000 <= exp["max_tool_output_chars"] <= 31000 and exp["first_input_tokens"] < 500 and exp["max_input_tokens"] > 25000
    assert exp["usage_missing"] is False


def test_rag_big_return_no_usage(runs):
    spans, label = runs["rag-big_return_no_usage"]["spans"], label_of(runs["rag-big_return_no_usage"])
    for chat in by_op(spans, "chat"):
        assert not any(k.startswith("gen_ai.usage.") for k in chat["attrs"]), chat["attrs"].keys()
    result = by_op(spans, "execute_tool")[0]["attrs"]["gen_ai.tool.call.result"]
    assert 28000 <= len(result) <= 31000
    exp = label["expect"]
    assert exp["usage_missing"] is True and exp["first_input_tokens"] is None and exp["max_input_tokens"] is None


def test_rag_truncation(runs):
    spans, label = runs["rag-truncation"]["spans"], label_of(runs["rag-truncation"])
    answer = by_op(spans, "chat")[-1]
    assert answer["attrs"]["gen_ai.response.finish_reasons"] == ["length"]
    assert answer["attrs"]["gen_ai.usage.output_tokens"] == answer["attrs"]["gen_ai.request.max_tokens"] == 256
    text = output_text(answer)
    assert text and text[-1] not in "。？！?!."
    assert output_text(root_of(spans)) == text
    assert label["expect"]["truncated_calls"] == 1


def test_rag_ctl_fulltext(runs):
    spans, label = runs["rag-ctl_fulltext"]["spans"], label_of(runs["rag-ctl_fulltext"])
    m = label["model"]
    parts = rag_parts(spans)
    assert [s["name"] for s in parts] == [f"chat {m}", "execute_tool get_document", f"chat {m}"]
    rewrite, doc, answer = parts
    assert tool_args(doc) == {"doc": corpus.KB_TOPICS[label["kb_topic"]]["handbook"], "mode": "full"}
    assert 28000 <= len(doc["attrs"]["gen_ai.tool.call.result"]) <= 31000
    assert answer["attrs"]["gen_ai.request.max_tokens"] == 1024 and answer["attrs"]["gen_ai.response.finish_reasons"] == ["stop"]
    assert "全文" in label["input"] or "通读" in label["input"]
    exp = label["expect"]
    assert {k: exp[k] for k in ("spans", "llm_calls", "tool_calls", "truncated_calls")} == {"spans": 4, "llm_calls": 2, "tool_calls": 1, "truncated_calls": 0}
    assert 28000 <= exp["max_tool_output_chars"] <= 31000 and exp["max_input_tokens"] > 25000


# ---------------------------------------------------------------------------
# Nothing reveals the design
# ---------------------------------------------------------------------------


def _strings(value):
    if isinstance(value, str):
        yield value
    elif isinstance(value, (list, tuple)):
        for v in value:
            yield from _strings(v)
    elif isinstance(value, dict):
        for k, v in value.items():
            yield str(k)
            yield from _strings(v)
    elif value is not None:
        yield str(value)


def test_no_design_leaks(runs):
    for name, run in runs.items():
        profile = run["profile"]
        for span in run["spans"]:
            attrs = span["attrs"]
            tags = {k[len("flashcat.tag."):] for k in attrs if k.startswith("flashcat.tag.")}
            assert tags == TAG_KEYS[profile], (name, span["name"], tags)
            if op(span) == "execute_tool":
                assert set(tool_args(span)) <= TOOL_PARAMS[attrs["gen_ai.tool.name"]], (name, span["name"])
            resource = {k: v for k, v in span["resource"].items() if k != "service.name"}
            texts = [span["name"], span["status_message"], *_strings(attrs), *_strings(resource), *_strings(span["events"])]
            for text in texts:
                low = text.lower()
                for word in LEAK_WORDS:
                    assert word.lower() not in low, (name, span["name"], word, text[:120])
                assert "mock" not in low and "lab" not in low, (name, span["name"], text[:120])
        root = root_of(run["spans"])
        msgs = json.loads(root["attrs"]["gen_ai.input.messages"])
        assert len(msgs) == 1 and msgs[0]["role"] == "user" and len(msgs[0]["parts"]) == 1


def test_exception_stacktraces_are_masked(runs):
    """Lab mode keeps exception.type and exception.message; the stack becomes one line without mock_lab.py."""
    checked = 0
    expected_type = {"kefu-retry_error": "orders.errors.InvalidOrderIdError", "kefu-ctl_transient_retry": "TimeoutError",
                     "order-loop_max_steps": "langgraph.errors.GraphRecursionError"}
    for name, etype in expected_type.items():
        for span in runs[name]["spans"]:
            for e in span["events"]:
                if e["name"] != "exception":
                    continue
                a = e["attrs"]
                assert a["exception.type"] == etype, (name, a)
                assert a["exception.stacktrace"] == f"{etype}: {span['status_message']}", (name, a)
                assert "\n" not in a["exception.stacktrace"] and "mock_lab" not in a["exception.stacktrace"]
                assert ".py" not in a["exception.stacktrace"]
                assert a["exception.message"] == span["status_message"]
                checked += 1
    assert checked == 2 + 1 + 2  # two failed lookups, one timeout, two agent spans at the step limit
