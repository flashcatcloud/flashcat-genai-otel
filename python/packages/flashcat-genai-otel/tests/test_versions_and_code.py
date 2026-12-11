"""Service version and VCS revision, code location and exception events (contract §1, §2, §4)."""

from __future__ import annotations

import json
import os
import textwrap

import pytest

from flashcat.genai import _config

ENV = {"FLASHCAT_API_KEY": "k:s"}


def env(collector, **extra) -> dict:
    return {**ENV, "FLASHCAT_ENDPOINT": collector.url + "/v1/traces", **extra}


def resolve(**kwargs) -> _config.Settings:
    return _config.resolve("svc", None, None, None, "none", False, [], [], True, None, 10, 5, False, **kwargs)


# ---------------------------------------------------------------------------
# Configuration
# ---------------------------------------------------------------------------


@pytest.fixture
def clean(monkeypatch):
    for k in list(os.environ):
        if k.startswith(("FLASHCAT_", "OTEL_")):
            monkeypatch.delenv(k)
    return monkeypatch


def test_defaults(clean):
    s = resolve()
    assert (s.service_version, s.vcs_revision, s.code_location, s.propagate_traceparent) == (None, None, True, True)
    assert s.problems == []


def test_version_precedence(clean):
    clean.setenv("OTEL_RESOURCE_ATTRIBUTES", "service.version=0.9.0,vcs.ref.head.revision=otel-rev,team=a")
    s = resolve()
    assert (s.service_version, s.vcs_revision) == ("0.9.0", "otel-rev")
    clean.setenv("FLASHCAT_SERVICE_VERSION", "1.0.0")
    clean.setenv("FLASHCAT_VCS_REVISION", "fc-rev")
    s = resolve()
    assert (s.service_version, s.vcs_revision) == ("1.0.0", "fc-rev")
    s = resolve(service_version="2.0.0", vcs_revision="arg-rev")
    assert (s.service_version, s.vcs_revision) == ("2.0.0", "arg-rev")
    # Blank values count as unset and fall through to the next source.
    s = resolve(service_version="  ", vcs_revision="")
    assert (s.service_version, s.vcs_revision) == ("1.0.0", "fc-rev")


def test_version_from_resource_attributes_argument(clean):
    clean.setenv("FLASHCAT_SERVICE_VERSION", "1.0.0")
    s = _config.resolve("svc", None, None, None, "none", False, [], [], True, {"service.version": "3.1.4"}, 10, 5, False)
    assert s.service_version == "3.1.4"  # resource_attributes is an explicit argument


@pytest.mark.parametrize("arg,env_name", [("code_location", "FLASHCAT_CODE_LOCATION"),
                                          ("propagate_traceparent", "FLASHCAT_PROPAGATE_TRACEPARENT")])
def test_switch_precedence_and_invalid_values(clean, arg, env_name):
    clean.setenv(env_name, "false")
    assert getattr(resolve(), arg) is False
    assert getattr(resolve(**{arg: True}), arg) is True
    for raw in ("0", "no", "OFF"):
        clean.setenv(env_name, raw)
        assert getattr(resolve(), arg) is False
    clean.setenv(env_name, "TRUE")
    assert getattr(resolve(), arg) is True
    clean.setenv(env_name, "maybe")
    s = resolve()
    assert getattr(s, arg) is True and any(env_name in p for p in s.problems)
    with pytest.raises(_config.ConfigError):
        resolve(**{arg: "false"})


def test_version_argument_type(clean):
    with pytest.raises(_config.ConfigError):
        resolve(service_version=1)


# ---------------------------------------------------------------------------
# Version attributes in scenarios A, B and C
# ---------------------------------------------------------------------------

WORK = """
@genai.tool("t")
def t(x):
    return x

@genai.agent("a")
def a():
    return t(1)

a()
"""


def with_work(head: str, tail: str) -> str:
    return textwrap.dedent(head) + textwrap.dedent(WORK) + textwrap.dedent(tail)


def test_scenario_a_puts_versions_on_resource(collector, run_script):
    diag = run_script(
        with_work("""
        import json
        from flashcat import genai
        d = genai.init(service_name="svc", metrics=False, vcs_revision="9f1c2ab")
        """, """
        genai.flush()
        print("RESULT:" + json.dumps(d))
        """),
        env(collector, FLASHCAT_SERVICE_VERSION="1.4.2"),
    )
    assert diag["provider"]["situation"] == "A"
    assert diag["service_version"] == "1.4.2" and diag["vcs_revision"] == "9f1c2ab"
    assert diag["code_location"] is True and diag["propagate_traceparent"]["enabled"] is True
    spans = collector.spans()
    assert len(spans) == 2
    for s in spans:
        assert s["resource"]["service.version"] == "1.4.2" and s["resource"]["vcs.ref.head.revision"] == "9f1c2ab"
        assert "service.version" not in s["attrs"] and "vcs.ref.head.revision" not in s["attrs"]


def test_scenario_a_otel_resource_attributes(collector, run_script):
    run_script(
        with_work("""
        from flashcat import genai
        genai.init(service_name="svc", metrics=False)
        """, """
        genai.flush()
        """),
        env(collector, OTEL_RESOURCE_ATTRIBUTES="service.version=0.9.0,vcs.ref.head.revision=abc"),
    )
    res = collector.spans()[0]["resource"]
    assert res["service.version"] == "0.9.0" and res["vcs.ref.head.revision"] == "abc"


def test_scenario_b_writes_versions_on_every_span(collector, run_script):
    diag = run_script(
        with_work("""
        import json
        from opentelemetry import trace
        from opentelemetry.sdk.trace import TracerProvider
        trace.set_tracer_provider(TracerProvider())
        from flashcat import genai
        d = genai.init(service_name="svc", metrics=False, service_version="2.0.0", vcs_revision="deadbeef")
        with trace.get_tracer("app").start_as_current_span("http.request"):
            pass
        """, """
        genai.flush()
        print("RESULT:" + json.dumps(d))
        """),
        env(collector, OTEL_EXPORTER_OTLP_TRACES_ENDPOINT="http://other-vendor.example.com:4318/v1/traces"),
    )
    assert diag["provider"]["situation"] == "B"
    spans = collector.spans()
    assert {s["name"] for s in spans} == {"http.request", "execute_tool t", "invoke_agent a"}
    for s in spans:
        assert s["attrs"]["service.version"] == "2.0.0" and s["attrs"]["vcs.ref.head.revision"] == "deadbeef"
        assert "service.version" not in s["resource"]


def test_scenario_c_writes_versions_without_flashcat_pipeline(run_script):
    out = run_script(
        with_work("""
        import json
        from opentelemetry import trace
        from opentelemetry.sdk.trace import TracerProvider
        from opentelemetry.sdk.trace.export import SimpleSpanProcessor
        from opentelemetry.sdk.trace.export.in_memory_span_exporter import InMemorySpanExporter
        mem = InMemorySpanExporter()
        tp = TracerProvider()
        tp.add_span_processor(SimpleSpanProcessor(mem))
        trace.set_tracer_provider(tp)
        from flashcat import genai
        d = genai.init(service_name="svc", metrics=False, service_version="3.0.0")
        """, """
        print("RESULT:" + json.dumps({"situation": d["provider"]["situation"],
                                      "attrs": [dict(s.attributes) for s in mem.get_finished_spans()]}))
        """),
        {"FLASHCAT_ENDPOINT": "http://127.0.0.1:1/v1/traces", "FLASHCAT_API_KEY": "k:s",
         "OTEL_EXPORTER_OTLP_TRACES_ENDPOINT": "http://127.0.0.1:1/v1/traces"},
    )
    assert out["situation"] == "C"
    assert len(out["attrs"]) == 2
    assert all(a["service.version"] == "3.0.0" and "vcs.ref.head.revision" not in a for a in out["attrs"])


def test_no_versions_when_not_configured(collector, run_script):
    run_script(
        with_work("""
        from opentelemetry import trace
        from opentelemetry.sdk.trace import TracerProvider
        trace.set_tracer_provider(TracerProvider())
        from flashcat import genai
        genai.init(service_name="svc", metrics=False)
        """, """
        genai.flush()
        """),
        env(collector, OTEL_EXPORTER_OTLP_TRACES_ENDPOINT="http://other-vendor.example.com:4318/v1/traces"),
    )
    for s in collector.spans():
        assert not {"service.version", "vcs.ref.head.revision"} & (set(s["attrs"]) | set(s["resource"]))


# ---------------------------------------------------------------------------
# Code location
# ---------------------------------------------------------------------------

MODULE = '''\
from flashcat import genai


@genai.tool("lookup")
def lookup(order_id):
    return {"order_id": order_id}


@genai.workflow("flow")
def flow(q):
    return lookup("A1")


class Service:
    @genai.agent("svc-agent")
    def handle(self, q):
        return flow(q)


@genai.llm("m")
def ask(q):
    return "x"


@genai.retrieval("kb")
def search(q):
    return ["doc"]
'''

DRIVER = """
import inspect, json, os, sys
sys.path.insert(0, {pkg!r})
{early}
from flashcat import genai
os.chdir({cwd!r})
genai.init(service_name="svc", metrics=False{init_args})
import agents
agents.Service().handle("q")
agents.ask("q")
agents.search("q")
genai.flush()
lines = {{name: inspect.unwrap(fn).__code__.co_firstlineno
         for name, fn in (("lookup", agents.lookup), ("flow", agents.flow), ("handle", agents.Service.handle))}}
print("RESULT:" + json.dumps({{"lines": lines, "file": os.path.abspath(agents.__file__)}}))
"""


@pytest.fixture
def code_project(tmp_path):
    root = tmp_path / "proj"
    pkg = root / "app"
    pkg.mkdir(parents=True)
    (pkg / "agents.py").write_text(MODULE, encoding="utf-8")
    other = tmp_path / "elsewhere"
    other.mkdir()
    return root, pkg, other


def _driver(pkg, cwd, init_args="", early=""):
    return DRIVER.format(pkg=str(pkg), cwd=str(cwd), init_args=init_args, early=early)


def _by_name(spans):
    return {s["name"]: s["attrs"] for s in spans}


def test_code_location_relative_under_init_cwd(collector, run_script, code_project):
    root, pkg, _ = code_project
    out = run_script(_driver(pkg, root), env(collector))
    spans = _by_name(collector.spans())
    expect = {"execute_tool lookup": ("agents.lookup", "lookup"), "invoke_workflow flow": ("agents.flow", "flow"),
              "invoke_agent svc-agent": ("agents.Service.handle", "handle")}
    for name, (function, key) in expect.items():
        a = spans[name]
        assert a["code.function.name"] == function
        assert a["code.file.path"] == os.path.join("app", "agents.py")
        assert a["code.line.number"] == out["lines"][key]
    for name in ("chat m", "retrieval kb"):  # only agent, tool and workflow spans carry code location
        assert not any(k.startswith("code.") for k in spans[name])


def test_code_location_absolute_outside_init_cwd(collector, run_script, code_project):
    root, pkg, other = code_project
    out = run_script(_driver(pkg, other), env(collector))
    a = _by_name(collector.spans())["execute_tool lookup"]
    path = a["code.file.path"]
    assert os.path.isabs(path) and os.path.samefile(path, out["file"])


def test_code_location_decorated_before_init(collector, run_script, code_project):
    root, pkg, _ = code_project
    # The module is imported, and its functions decorated, before init records the working directory.
    run_script(_driver(pkg, root, early="import os; os.chdir('/'); import agents"), env(collector))
    a = _by_name(collector.spans())["execute_tool lookup"]
    assert a["code.file.path"] == os.path.join("app", "agents.py")


@pytest.mark.parametrize("how", ["env", "arg"])
def test_code_location_off(collector, run_script, code_project, how):
    root, pkg, _ = code_project
    if how == "env":
        run_script(_driver(pkg, root), env(collector, FLASHCAT_CODE_LOCATION="false"))
    else:
        run_script(_driver(pkg, root, init_args=", code_location=False"), env(collector))
    spans = collector.spans()
    assert len(spans) == 5
    assert not any(k.startswith("code.") for s in spans for k in s["attrs"])


def test_code_location_without_source_file_is_partial(collector, run_script):
    # Functions defined in "python -c" have no source file: function name and line are still written, the path is not.
    run_script(
        """
        from flashcat import genai
        genai.init(service_name="svc", metrics=False)
        @genai.tool("t")
        def t():
            return 1
        t()
        genai.flush()
        """,
        env(collector),
    )
    a = collector.spans()[0]["attrs"]
    assert a["code.function.name"] == "__main__.t" and a["code.line.number"] > 0
    assert "code.file.path" not in a


# ---------------------------------------------------------------------------
# Exception events
# ---------------------------------------------------------------------------


def test_exception_event_and_original_exception(collector, run_script):
    out = run_script(
        """
        import asyncio, json
        from flashcat import genai
        genai.init(service_name="svc", metrics=False)

        class OrderError(Exception):
            pass

        @genai.tool("boom")
        def boom():
            raise OrderError("bad order id")

        @genai.agent("outer")
        def outer():
            return boom()

        @genai.workflow("aio")
        async def aio():
            raise KeyError("missing")

        @genai.tool("gen")
        def gen():
            yield 1
            raise ValueError("stream broke")

        res = {}
        original = None
        try:
            outer()
        except OrderError as e:
            res["same"] = e.args == ("bad order id",) and type(e).__name__ == "OrderError"
        try:
            asyncio.run(aio())
        except KeyError as e:
            res["async"] = str(e)
        try:
            list(gen())
        except ValueError as e:
            res["gen"] = str(e)
        g = gen(); next(g); g.close()  # an early close is not an error
        genai.flush()
        print("RESULT:" + json.dumps(res))
        """,
        env(collector),
    )
    assert out == {"same": True, "async": "'missing'", "gen": "stream broke"}
    spans = collector.spans()
    by = {}
    for s in spans:
        by.setdefault(s["name"], []).append(s)
    for name, typ in (("execute_tool boom", "OrderError"), ("invoke_agent outer", "OrderError"),
                      ("invoke_workflow aio", "KeyError")):
        (s,) = by[name]
        assert s["status"] == 2
        events = [e for e in s["events"] if e["name"] == "exception"]
        assert len(events) == 1, (name, s["events"])
        assert events[0]["attrs"]["exception.type"].endswith(typ)
        assert "exception.stacktrace" in events[0]["attrs"]
    failed_gen, closed_gen = sorted(by["execute_tool gen"], key=lambda s: s["status"], reverse=True)
    assert failed_gen["status"] == 2 and [e["name"] for e in failed_gen["events"]] == ["exception"]
    assert closed_gen["status"] != 2 and closed_gen["events"] == []


def test_successful_spans_have_no_events(collector, run_script):
    run_script(
        with_work("""
        from flashcat import genai
        genai.init(service_name="svc", metrics=False)
        """, """
        genai.flush()
        """),
        env(collector),
    )
    assert all(s["events"] == [] for s in collector.spans())


def test_diagnostics_report_new_settings(run_script):
    diag = run_script(
        """
        import json
        from flashcat import genai
        print("RESULT:" + json.dumps(genai.init(service_name="svc", metrics=False, code_location=False,
                                                propagate_traceparent=False)))
        """,
        {"FLASHCAT_ENDPOINT": "http://127.0.0.1:1/v1/traces", "FLASHCAT_API_KEY": "k:s"},
    )
    assert diag["service_version"] is None and diag["vcs_revision"] is None
    assert diag["code_location"] is False
    assert diag["propagate_traceparent"] == {"enabled": False, "hooks": [], "pending": []}
    assert json.dumps(diag)  # serializable


# ---------------------------------------------------------------------------
# Review round 1 additions
# ---------------------------------------------------------------------------

NO_INIT_DRIVER = """
import json, os, sys
sys.path.insert(0, {pkg!r})
from opentelemetry import trace
from opentelemetry.sdk.trace import TracerProvider
from opentelemetry.sdk.trace.export import SimpleSpanProcessor
from opentelemetry.sdk.trace.export.in_memory_span_exporter import InMemorySpanExporter
mem = InMemorySpanExporter()
tp = TracerProvider()
tp.add_span_processor(SimpleSpanProcessor(mem))
trace.set_tracer_provider(tp)
os.chdir({cwd!r})
import agents  # the semantic API without genai.init()
agents.lookup("A1")
print("RESULT:" + json.dumps([dict(s.attributes) for s in mem.get_finished_spans()]))
"""


@pytest.mark.parametrize("extra,expected", [
    ({"FLASHCAT_CODE_LOCATION": "false"}, False), ({"FLASHCAT_CODE_LOCATION": "0"}, False), ({}, True),
    ({"FLASHCAT_CODE_LOCATION": "maybe"}, True),
    # OTEL_SDK_DISABLED is not listed: the OTel SDK itself then records no spans.
    ({"FLASHCAT_DISABLED": "true"}, False),
])
def test_code_location_env_without_init(run_script, code_project, extra, expected):
    root, pkg, _ = code_project
    out = run_script(NO_INIT_DRIVER.format(pkg=str(pkg), cwd=str(root)), extra)
    (attrs,) = out
    assert ("code.function.name" in attrs) is expected
    if expected:
        assert attrs["code.file.path"] == os.path.join("app", "agents.py")


CWD_GONE = """
import json, os, sys, tempfile
sys.path.insert(0, {pkg!r})
gone = tempfile.mkdtemp()
os.chdir(gone)
os.rmdir(gone)  # the working directory no longer exists when init runs
from flashcat import genai
d = genai.init(service_name="svc", metrics=False{init_args})
os.chdir({cwd!r})
import agents
agents.lookup("A1")
genai.flush()
print("RESULT:" + json.dumps({{"code_location": d["code_location"], "file": os.path.abspath(agents.__file__)}}))
"""


def test_cwd_removed_at_init(collector, run_script, code_project):
    root, pkg, _ = code_project
    out = run_script(CWD_GONE.format(pkg=str(pkg), cwd=str(root), init_args=", code_location=False"), env(collector))
    assert out["code_location"] is False
    (span,) = collector.spans()
    assert not any(k.startswith("code.") for k in span["attrs"])

    collector.requests.clear()
    out = run_script(CWD_GONE.format(pkg=str(pkg), cwd=str(root), init_args=""), env(collector))
    (span,) = collector.spans()
    path = span["attrs"]["code.file.path"]  # no init working directory: the absolute path, not a relative one
    assert os.path.isabs(path) and os.path.samefile(path, out["file"])


def test_disabled_sdk_writes_no_code_location(run_script, code_project):
    root, pkg, _ = code_project
    out = run_script(
        """
        import json, os, sys
        sys.path.insert(0, PKG)
        from opentelemetry import trace
        from opentelemetry.sdk.trace import TracerProvider
        from opentelemetry.sdk.trace.export import SimpleSpanProcessor
        from opentelemetry.sdk.trace.export.in_memory_span_exporter import InMemorySpanExporter
        mem = InMemorySpanExporter()
        tp = TracerProvider()
        tp.add_span_processor(SimpleSpanProcessor(mem))
        trace.set_tracer_provider(tp)
        os.chdir(ROOT)
        from flashcat import genai
        d = genai.init(service_name="svc", metrics=False)
        import agents
        agents.lookup("A1")
        print("RESULT:" + json.dumps({"diag": d["code_location"], "attrs": [dict(s.attributes) for s in mem.get_finished_spans()]}))
        """.replace("PKG", repr(str(pkg))).replace("ROOT", repr(str(root))),
        {"FLASHCAT_DISABLED": "true"},
    )
    assert out["diag"] is False
    assert len(out["attrs"]) == 1 and not any(k.startswith("code.") for k in out["attrs"][0])


def test_scenario_a_without_versions_has_none_on_resource(collector, run_script):
    run_script(with_work("""
        from flashcat import genai
        d = genai.init(service_name="svc", metrics=False)
        """, """
        genai.flush()
        """), env(collector))
    spans = collector.spans()
    assert len(spans) == 2 and spans[0]["resource"]["service.name"] == "svc"
    for s in spans:
        assert not {"service.version", "vcs.ref.head.revision"} & (set(s["resource"]) | set(s["attrs"]))


def test_nested_llm_records_one_exception_event(collector, run_script):
    out = run_script(
        """
        import json
        from flashcat import genai
        genai.init(service_name="svc", metrics=False)

        @genai.llm("inner-model")
        def inner():
            raise TimeoutError("gateway timeout")

        @genai.llm("outer-model")
        def outer():
            return inner()  # suppressed: shares the outer chat span

        try:
            outer()
        except TimeoutError as e:
            print("RESULT:" + json.dumps(str(e)))
        genai.flush()
        """,
        env(collector),
    )
    assert out == "gateway timeout"
    (chat,) = collector.spans()
    assert chat["status"] == 2
    assert [e["name"] for e in chat["events"]] == ["exception"]


def test_async_generator_exception_event(collector, run_script):
    out = run_script(
        """
        import asyncio, json
        from flashcat import genai
        genai.init(service_name="svc", metrics=False)
        ERR = ValueError("stream broke")

        @genai.tool("agen")
        async def agen():
            yield 1
            raise ERR

        async def main():
            got = []
            try:
                async for x in agen():
                    got.append(x)
            except ValueError as e:
                return {"got": got, "same": e is ERR}
        res = asyncio.run(main())
        genai.flush()
        print("RESULT:" + json.dumps(res))
        """,
        env(collector),
    )
    assert out == {"got": [1], "same": True}
    (span,) = collector.spans()
    assert span["status"] == 2
    events = [e for e in span["events"] if e["name"] == "exception"]
    assert len(events) == 1 and events[0]["attrs"]["exception.type"].endswith("ValueError")


def test_original_exception_object_is_reraised(collector, run_script):
    out = run_script(
        """
        import asyncio, json
        from flashcat import genai
        genai.init(service_name="svc", metrics=False)

        class OrderError(Exception):
            pass

        ERR = OrderError("bad order id")
        ERR.order_id = "A-1"

        @genai.tool("sync")
        def sync_tool():
            raise ERR

        @genai.agent("coro")
        async def coro():
            raise ERR

        @genai.workflow("gen")
        def gen():
            yield 1
            raise ERR

        res = {}
        try:
            sync_tool()
        except OrderError as e:
            res["sync"] = e is ERR and e.order_id == "A-1"
        try:
            asyncio.run(coro())
        except OrderError as e:
            res["coro"] = e is ERR
        try:
            list(gen())
        except OrderError as e:
            res["gen"] = e is ERR
        genai.flush()
        print("RESULT:" + json.dumps(res))
        """,
        env(collector),
    )
    assert out == {"sync": True, "coro": True, "gen": True}


def test_code_location_absolute_when_cwd_is_filesystem_root(collector, run_script, code_project):
    root, pkg, _ = code_project
    out = run_script(_driver(pkg, "/"), env(collector))
    a = _by_name(collector.spans())["execute_tool lookup"]
    path = a["code.file.path"]
    assert os.path.isabs(path) and os.path.samefile(path, out["file"])
