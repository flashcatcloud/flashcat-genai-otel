"""Length before truncation (contract §4) and annotate(tools=..., request=...) (contract §4.2)."""

from __future__ import annotations

import json

ENV = {"FLASHCAT_API_KEY": "k:s"}
LIMIT = 32 * 1024
MARK = "…[truncated]"


def env(collector, **extra) -> dict:
    return {**ENV, "FLASHCAT_ENDPOINT": collector.url + "/v1/traces", **extra}


# Same samples as the step-1 SDK truncation probe: 100k ASCII and CJK characters, a dict that serializes to ~134k
# characters, exactly the limit and one character over it.
TRUNCATION_APP = """
import json
from flashcat import genai
genai.init(service_name="svc", metrics=False, capture_content=CONTENT)

CASES = {
    "exact": "b" * 32768,
    "over_by_one": "c" * 32769,
    "ascii_100k": "a" * 100_000,
    "cjk_100k": "汉" * 100_000,
    "dict": {"rows": [{"id": i, "name": "订单%05d" % i, "status": "shipped"} for i in range(2500)]},
}

@genai.tool("big_result")
def big_result(case):
    return CASES[case]

@genai.tool("big_argument")
def big_argument(text):
    return "ok"

@genai.agent("agent")
def agent(payload):
    genai.annotate(input="short question")  # replaces the truncated arguments: no input attributes remain
    return "done"

@genai.workflow("flow")
def flow(payload):
    return payload

for case in CASES:
    big_result(case)
big_argument("x" * 40_000)
big_argument("small")
agent("y" * 50_000)
flow("z" * 50_000)
genai.flush()
lengths = {k: len(v if isinstance(v, str) else json.dumps(v, ensure_ascii=False)) for k, v in CASES.items()}
print("RESULT:" + json.dumps({"lengths": lengths, "arg": len(json.dumps({"text": "x" * 40_000})),
                              "flow": len(json.dumps({"payload": "z" * 50_000}))}))
"""


def test_truncation_attributes(collector, run_script):
    out = run_script(TRUNCATION_APP.replace("CONTENT", '"span"'), env(collector))
    spans = collector.spans()
    results = [s for s in spans if s["name"] == "execute_tool big_result"]
    assert len(results) == 5
    first = {"exact": "b", "over_by_one": "c", "ascii_100k": "a", "cjk_100k": "汉", "dict": "{"}
    by_case = {case: [s for s in results if s["attrs"]["gen_ai.tool.call.result"][:1] == ch] for case, ch in first.items()}
    assert all(len(v) == 1 for v in by_case.values())
    lengths = out["lengths"]
    assert lengths["dict"] > 130_000  # the probe's dict, ~134k characters

    exact = by_case["exact"][0]
    assert exact["attrs"]["gen_ai.tool.call.result"] == "b" * 32768
    assert not {"flashcat.content.output_chars", "flashcat.content.input_chars", "flashcat.content_truncated"} & set(exact["attrs"])

    for case in ("over_by_one", "ascii_100k", "cjk_100k", "dict"):
        s = by_case[case][0]
        raw = s["attrs"]["gen_ai.tool.call.result"]
        assert s["attrs"]["flashcat.content.output_chars"] == lengths[case], case
        assert s["attrs"]["flashcat.content_truncated"] is True
        assert "flashcat.content.input_chars" not in s["attrs"]
        assert raw.endswith(MARK) and len(raw) == LIMIT + len(MARK)  # the limit and the marker are unchanged
    assert lengths["over_by_one"] == 32769 and lengths["cjk_100k"] == 100_000

    args = [s for s in spans if s["name"] == "execute_tool big_argument"]
    big = [s for s in args if "flashcat.content.input_chars" in s["attrs"]]
    small = [s for s in args if "flashcat.content.input_chars" not in s["attrs"]]
    assert len(big) == 1 and len(small) == 1
    assert big[0]["attrs"]["flashcat.content.input_chars"] == out["arg"]
    assert big[0]["attrs"]["flashcat.content_truncated"] is True and "flashcat.content.output_chars" not in big[0]["attrs"]
    assert "flashcat.content_truncated" not in small[0]["attrs"]

    (agent,) = [s for s in spans if s["name"] == "invoke_agent agent"]
    assert not {"flashcat.content.input_chars", "flashcat.content_truncated"} & set(agent["attrs"])
    (flow,) = [s for s in spans if s["name"] == "invoke_workflow flow"]
    assert flow["attrs"]["flashcat.content.input_chars"] == out["flow"]
    assert flow["attrs"]["flashcat.content.output_chars"] == 50_000
    assert flow["attrs"]["flashcat.content_truncated"] is True


def test_truncation_attributes_follow_content_capture(collector, run_script):
    run_script(TRUNCATION_APP.replace("CONTENT", "False"), env(collector))
    for s in collector.spans():
        assert not {"flashcat.content.output_chars", "flashcat.content.input_chars", "flashcat.content_truncated"} & set(s["attrs"])


def test_truncation_with_structured_annotate(collector, run_script):
    run_script(
        """
        from flashcat import genai
        genai.init(service_name="svc", metrics=False, capture_content="span")

        @genai.llm("m")
        def ask():
            genai.annotate(input=[{"role": "system", "content": "be brief"}, {"role": "user", "content": {"doc": "d" * 40_000}}])
            return "ok"

        ask()
        genai.flush()
        """,
        env(collector),
    )
    (chat,) = collector.spans()
    expected = len("be brief") + len(json.dumps({"doc": "d" * 40_000}))
    assert chat["attrs"]["flashcat.content.input_chars"] == expected
    assert chat["attrs"]["flashcat.content_truncated"] is True


ANNOTATE_APP = """
from flashcat import genai
genai.init(service_name="svc", metrics=False, capture_content=CONTENT)

TOOLS = [
    {"type": "function", "function": {"name": "lookup_order", "description": "Look up an order",
                                      "parameters": {"type": "object", "properties": {"order_id": {"type": "string"}}}}},
    {"name": "search_faq", "description": "Search the FAQ", "input_schema": {"type": "object"}},
    {"type": "web_search", "name": "web"},
    "not a tool",
]

@genai.llm("qwen-max", provider="dashscope")
def ask(q):
    genai.annotate(tools=TOOLS, request={
        "temperature": 0.2, "top_p": 0.9, "top_k": 40, "max_tokens": 512, "stop_sequences": "END", "seed": 7,
        "frequency_penalty": 0.1, "presence_penalty": 0.3,
        "reasoning_effort": "low", "parallel_tool_calls": False, "n": 2, "stop_words": ["a", "b"],
        "model": "ignored", "bogus_dict": {"x": 1}, "bogus_list": [1, 2], "nan": float("nan"),
    })
    genai.annotate(request={"top_k": "many", "seed": True, "max_tokens": None})  # wrong types for known fields: ignored
    return "ok"

@genai.tool("t")
def t():
    genai.annotate(tools=TOOLS, request={"temperature": 0.5})  # ignored outside llm spans
    return 1

ask("q")
t()
genai.flush()
"""


def test_annotate_tools_and_request(collector, run_script):
    run_script(ANNOTATE_APP.replace("CONTENT", '"span"'), env(collector))
    chat = [s for s in collector.spans() if s["name"] == "chat qwen-max"][0]
    a = chat["attrs"]
    defs = json.loads(a["gen_ai.tool.definitions"])
    assert defs == [
        {"name": "lookup_order", "description": "Look up an order",
         "parameters": {"type": "object", "properties": {"order_id": {"type": "string"}}}, "type": "function"},
        {"name": "search_faq", "description": "Search the FAQ", "parameters": {"type": "object"}, "type": "function"},
        {"name": "web", "type": "web_search"},
    ]
    assert a["gen_ai.request.temperature"] == 0.2 and a["gen_ai.request.top_p"] == 0.9
    assert a["gen_ai.request.top_k"] == 40 and a["gen_ai.request.max_tokens"] == 512
    assert a["gen_ai.request.stop_sequences"] == ["END"] and a["gen_ai.request.seed"] == 7
    assert a["gen_ai.request.frequency_penalty"] == 0.1 and a["gen_ai.request.presence_penalty"] == 0.3
    assert a["gen_ai.request.reasoning_effort"] == "low" and a["gen_ai.request.parallel_tool_calls"] is False
    assert a["gen_ai.request.n"] == 2 and a["gen_ai.request.stop_words"] == ["a", "b"]
    assert a["gen_ai.request.model"] == "qwen-max"  # not overwritten by request["model"]
    for name in ("bogus_dict", "bogus_list", "nan"):
        assert f"gen_ai.request.{name}" not in a
    tool = [s for s in collector.spans() if s["name"] == "execute_tool t"][0]
    assert "gen_ai.tool.definitions" not in tool["attrs"] and "gen_ai.request.temperature" not in tool["attrs"]


def test_annotate_tools_follow_content_switch_request_does_not(collector, run_script):
    run_script(ANNOTATE_APP.replace("CONTENT", "False"), env(collector))
    a = [s for s in collector.spans() if s["name"] == "chat qwen-max"][0]["attrs"]
    assert "gen_ai.tool.definitions" not in a
    assert a["gen_ai.request.temperature"] == 0.2 and a["gen_ai.request.reasoning_effort"] == "low"


def test_input_truncation_boundaries(collector, run_script):
    out = run_script(
        """
        import json
        from flashcat import genai
        genai.init(service_name="svc", metrics=False, capture_content="span")

        @genai.tool("by_annotate")
        def by_annotate(n, ch):
            genai.annotate(input=ch * n)
            return "ok"

        @genai.tool("by_argument")
        def by_argument(text):
            return "ok"

        by_annotate(32768, "a")
        by_annotate(32769, "b")
        by_annotate(100_000, "汉")
        # The arguments serialize to {"text": "..."}: 12 characters around the text.
        by_argument("c" * (32768 - 12))
        by_argument("d" * (32769 - 12))
        by_argument("字" * 50_000)
        genai.flush()
        print("RESULT:" + json.dumps(len(json.dumps({"text": "字" * 50_000}, ensure_ascii=False))))
        """,
        env(collector),
    )
    by_first = {}
    for s in collector.spans():
        args = s["attrs"]["gen_ai.tool.call.arguments"]
        by_first[args[0] if s["name"] == "execute_tool by_annotate" else args[10]] = s["attrs"]
    keys = {"flashcat.content.input_chars", "flashcat.content_truncated"}
    assert not keys & set(by_first["a"]) and not keys & set(by_first["c"])
    for ch, n in (("b", 32769), ("汉", 100_000), ("d", 32769), ("字", out)):
        a = by_first[ch]
        assert a["flashcat.content.input_chars"] == n and a["flashcat.content_truncated"] is True, ch
        assert "flashcat.content.output_chars" not in a
        assert len(a["gen_ai.tool.call.arguments"]) == LIMIT + len(MARK)


UNSERIALIZABLE_APP = """
import datetime, json, pydantic
from flashcat import genai
genai.init(service_name="svc", metrics=False, capture_content="span")

class Args(pydantic.BaseModel):
    city: str

CASES = {
    "pydantic_class": Args,
    "set_in_enum": {"type": "string", "enum": {"a", "b"}},
    "datetime_default": {"type": "string", "default": datetime.datetime(2026, 11, 29)},
    "valid": {"type": "object", "properties": {"city": {"type": "string"}}},
}

def make(params):
    @genai.llm("gpt-4o", provider="openai")
    def call():
        genai.annotate(input="where?", output="here", model="gpt-4o-2024-08-06",
                       usage={"input_tokens": 120, "output_tokens": 12}, finish_reasons=["stop"],
                       request={"temperature": 0.2, "max_tokens": 256, "reasoning_effort": "low"},
                       tools=[{"type": "function", "function": {"name": "weather", "parameters": params}}])
        return "app-result"
    return call

res = {name: make(p)() for name, p in CASES.items()}
genai.flush()
print("RESULT:" + json.dumps({"returns": res, "dropped": genai.diagnostics()["semantics"]["annotate_dropped"]}))
"""


def test_unserializable_tool_definitions_keep_the_rest_of_the_span(collector, run_script):
    out = run_script(UNSERIALIZABLE_APP, env(collector))
    assert set(out["returns"].values()) == {"app-result"}
    assert out["dropped"]["tool_definitions"] == 3
    spans = collector.spans()
    assert len(spans) == 4
    for s in spans:
        a = s["attrs"]
        assert a["gen_ai.usage.input_tokens"] == 120 and a["gen_ai.usage.output_tokens"] == 12
        assert a["gen_ai.response.model"] == "gpt-4o-2024-08-06" and a["gen_ai.response.finish_reasons"] == ["stop"]
        assert a["gen_ai.request.temperature"] == 0.2 and a["gen_ai.request.max_tokens"] == 256
        assert a["gen_ai.request.reasoning_effort"] == "low"
        assert "gen_ai.input.messages" in a and "gen_ai.output.messages" in a
    with_defs = [s for s in spans if "gen_ai.tool.definitions" in s["attrs"]]
    assert len(with_defs) == 1
    assert json.loads(with_defs[0]["attrs"]["gen_ai.tool.definitions"])[0]["parameters"]["properties"] == {"city": {"type": "string"}}


def test_request_limits(collector, run_script):
    out = run_script(
        """
        import json
        from flashcat import genai
        genai.init(service_name="svc", metrics=False)

        @genai.llm("m")
        def ask():
            genai.annotate(request={f"extra_{i:02d}": i for i in range(40)})
            genai.annotate(request={"extra_00": "replaced", "seed": 2**70, "big": -(2**63) - 1,
                                    "stop_sequences": ["s"] * 65, "tags": ["t"] * 64})
            return "ok"

        ask()
        genai.flush()
        print("RESULT:" + json.dumps(genai.diagnostics()["semantics"]["annotate_dropped"]))
        """,
        env(collector),
    )
    (chat,) = collector.spans()
    a = chat["attrs"]
    extra = sorted(k for k in a if k.startswith("gen_ai.request.extra_"))
    assert len(extra) == 32 and a["gen_ai.request.extra_00"] == "replaced"
    assert a["gen_ai.operation.name"] == "chat" and a["gen_ai.request.model"] == "m"
    assert "gen_ai.request.seed" not in a and "gen_ai.request.big" not in a and "gen_ai.request.stop_sequences" not in a
    assert "gen_ai.request.tags" not in a  # the 33rd extra key: over the limit
    # 8 keys over the limit in the first call; seed, big, stop_sequences, tags in the second.
    assert out == {"tool_definitions": 0, "request": 12}


def test_request_value_boundaries(collector, run_script):
    """Range and length limits on their own, well under the 32-key limit."""
    out = run_script(
        """
        import json
        from flashcat import genai
        genai.init(service_name="svc", metrics=False)

        @genai.llm("m")
        def ask():
            genai.annotate(request={
                "max_int64": 9223372036854775807, "min_int64": -9223372036854775808, "beyond_int32": 3000000000,
                "over_int64": 9223372036854775808, "under_int64": -9223372036854775809,
                "list64": ["s"] * 64, "list65": ["s"] * 65,
            })
            return "ok"

        ask()
        genai.flush()
        print("RESULT:" + json.dumps(genai.diagnostics()["semantics"]["annotate_dropped"]))
        """,
        env(collector),
    )
    (chat,) = collector.spans()
    a = chat["attrs"]
    assert a["gen_ai.request.max_int64"] == 9223372036854775807
    assert a["gen_ai.request.min_int64"] == -9223372036854775808
    assert a["gen_ai.request.beyond_int32"] == 3000000000
    assert a["gen_ai.request.list64"] == ["s"] * 64
    for name in ("over_int64", "under_int64", "list65"):
        assert f"gen_ai.request.{name}" not in a, name
    assert out == {"tool_definitions": 0, "request": 3}
