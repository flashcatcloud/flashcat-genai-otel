"""Without MOCK_LAB the demo behaves as before; the lab's guards and flags."""

from __future__ import annotations

import labkit  # noqa: F401  # first: puts the tool directory on sys.path (no conftest.py, see labkit)
import json
import shutil

import pytest
from labkit import TOOL_DIR, TOOL_FILES, Receiver, input_text, lab_env, run_mock

DEFAULT_APPS = {"kefu": ("cs-agent", 3), "order": ("order-ops-agent", 6), "rag": ("kb-qa-agent", 4)}


@pytest.fixture(scope="module")
def isolated_copy(tmp_path_factory):
    """A copy of the tool directory, so a stray labels/ directory from manual runs cannot hide a regression."""
    d = tmp_path_factory.mktemp("tool")
    for name in TOOL_FILES:
        shutil.copy(TOOL_DIR / name, d / name)
    return d


@pytest.mark.parametrize("profile", ["kefu", "order", "rag"])
def test_default_demo_unchanged(profile, isolated_copy, tmp_path):
    receiver = Receiver()
    try:
        proc = run_mock(["--profile", profile, "--once"], receiver=receiver, script=isolated_copy / "mock_traffic.py",
                        python_args=("-X", "importtime"), cwd=tmp_path,
                        env={"MOCK_FAULT_RATE": "0", "MOCK_LAB_LABEL_DIR": str(tmp_path / "labels"), "MOCK_LAB_SEED": "1"})
        spans = receiver.spans()
    finally:
        receiver.close()
    assert proc.returncode == 0, proc.stderr[-2000:]
    app, count = DEFAULT_APPS[profile]
    assert len(spans) == count
    assert {s["resource"]["service.name"] for s in spans} == {app}
    assert "LAB_LABEL" not in proc.stdout
    assert not (isolated_copy / "labels").exists() and not (tmp_path / "labels").exists()
    imported = [line.rsplit("|", 1)[-1].strip() for line in proc.stderr.splitlines() if line.startswith("import time:")]
    assert imported and "json" in imported
    assert "mock_lab" not in imported and "lab_corpus" not in imported
    roots = [s for s in spans if not s["parent"]]
    assert len(roots) == 1
    # The root input is still the whole argument list serialized as JSON (existing behavior, kept on purpose).
    root_input = json.loads(input_text(roots[0]))
    assert set(root_input) == {"kefu": {"question", "topic", "fault"}, "order": {"order_id", "user", "fault"},
                               "rag": {"question", "fault"}}[profile]


def test_app_suffix_without_lab(tmp_path):
    receiver = Receiver()
    try:
        proc = run_mock(["--profile", "rag", "--once"], receiver=receiver, env={"MOCK_FAULT_RATE": "0", "MOCK_APP_SUFFIX": "-staging"})
        spans = receiver.spans()
    finally:
        receiver.close()
    assert proc.returncode == 0, proc.stderr[-2000:]
    assert {s["resource"]["service.name"] for s in spans} == {"kb-qa-agent-staging"}


@pytest.mark.parametrize("profile", ["kefu", "order", "rag"])
def test_lab_refuses_default_app_name(profile, tmp_path):
    receiver = Receiver()
    try:
        proc = run_mock(["--profile", profile, "--once"], receiver=receiver, env=lab_env(tmp_path / "labels"))
        requests = list(receiver.requests)
    finally:
        receiver.close()
    assert proc.returncode == 2
    assert "refusing" in proc.stderr and DEFAULT_APPS[profile][0] in proc.stderr
    assert requests == [] and not (tmp_path / "labels").exists()


def test_lab_allow_default_app_escape_hatch(tmp_path):
    env = lab_env(tmp_path / "labels", MOCK_LAB_ALLOW_DEFAULT_APP="1")
    proc = run_mock(["--profile", "order", "--lab-plan", "10"], env=env)
    assert proc.returncode == 0, proc.stderr


@pytest.mark.parametrize("flag", [["--lab-force", "scenario=normal"], ["--lab-plan", "10"]])
def test_lab_flags_need_lab_mode(flag, tmp_path):
    receiver = Receiver()
    try:
        proc = run_mock(["--profile", "kefu", "--app", "cs-agent-lab", "--once", *flag], receiver=receiver)
        requests = list(receiver.requests)
    finally:
        receiver.close()
    assert proc.returncode == 2 and "MOCK_LAB=1" in proc.stderr
    assert requests == []


def test_lab_plan_runs_without_flashcat_settings(tmp_path):
    proc = run_mock(["--profile", "rag", "--app", "kb-qa-agent-lab", "--lab-plan", "500"], env=lab_env(tmp_path / "labels"))
    assert proc.returncode == 0, proc.stderr
    lines = [line for line in proc.stdout.splitlines() if line.startswith("LAB_PLAN ")]
    assert len(lines) == 1
    plan = json.loads(lines[0][len("LAB_PLAN "):])
    assert plan["n"] == 500 and sum(plan["scenario"].values()) == 500
    assert "flashcat" not in proc.stderr.lower()  # the SDK was not initialized
    assert not (tmp_path / "labels").exists()


@pytest.mark.parametrize("env", [{"MOCK_LAB_RATES": "no_such_scenario=0.1"}, {"MOCK_LAB_RATES": "truncation=0.9,knowledge_gap=0.2"},
                                 {"MOCK_LAB_STEP_LIMIT": "1"}])
def test_bad_lab_config_exits_before_reporting(env, tmp_path):
    receiver = Receiver()
    try:
        proc = run_mock(["--profile", "kefu", "--app", "cs-agent-lab", "--once"], receiver=receiver, env=lab_env(tmp_path / "labels", **env))
        requests = list(receiver.requests)
    finally:
        receiver.close()
    assert proc.returncode == 2 and "lab mode:" in proc.stderr
    assert requests == []


def test_bad_force_exits(tmp_path):
    proc = run_mock(["--profile", "kefu", "--app", "cs-agent-lab", "--lab-force", "scenario=loop_max_steps", "--lab-plan", "5"],
                    env=lab_env(tmp_path / "labels"))
    assert proc.returncode == 2 and "--lab-force" in proc.stderr


def test_unwritable_label_dir_keeps_running(tmp_path):
    blocker = tmp_path / "file"
    blocker.write_text("not a directory")
    receiver = Receiver()
    try:
        proc = run_mock(["--profile", "kefu", "--app", "cs-agent-lab", "--once", "--lab-force", "scenario=normal"],
                        receiver=receiver, env=lab_env(blocker / "labels"))
        spans = receiver.spans()
    finally:
        receiver.close()
    assert proc.returncode == 0, proc.stderr[-2000:]
    assert "lab labels: cannot" in proc.stderr
    assert len(spans) == 4 and "LAB_LABEL" in proc.stdout


# The demo draws its faults from the global random module and does not read MOCK_LAB_SEED. This wrapper seeds it, so the
# run is the same every time: with MOCK_FAULT_RATE=1 and seed 2, kefu draws the 429 fault and the agent raises.
SEEDED = """import random, runpy, sys
random.seed(int(sys.argv[1]))
sys.argv = sys.argv[2:]
runpy.run_path(sys.argv[0], run_name="__main__")
"""


def test_demo_keeps_full_stacktraces(tmp_path):
    wrapper = tmp_path / "seeded.py"
    wrapper.write_text(SEEDED)
    receiver = Receiver()
    try:
        proc = run_mock(["2", str(TOOL_DIR / "mock_traffic.py"), "--profile", "kefu", "--once"], receiver=receiver,
                        script=wrapper, env={"MOCK_FAULT_RATE": "1"})
        spans = receiver.spans()
    finally:
        receiver.close()
    assert proc.returncode == 0, proc.stderr[-2000:]
    events = [(s["name"], e) for s in spans for e in s["events"] if e["name"] == "exception"]
    assert [name for name, _ in events] == ["invoke_agent kefu"]
    attrs = events[0][1]["attrs"]
    assert attrs["exception.type"] == "openai.RateLimitError"
    assert attrs["exception.stacktrace"].startswith("Traceback (most recent call last):")
    assert "mock_traffic.py" in attrs["exception.stacktrace"]

def test_lab_with_code_location_on_keeps_full_stacktraces(tmp_path):
    receiver = Receiver()
    try:
        proc = run_mock(["--profile", "kefu", "--app", "cs-agent-lab", "--once", "--lab-force", "scenario=retry_error"],
                        receiver=receiver, env=lab_env(tmp_path / "labels", FLASHCAT_CODE_LOCATION="true"))
        spans = receiver.spans()
    finally:
        receiver.close()
    assert proc.returncode == 0, proc.stderr[-2000:]
    events = [e for s in spans for e in s["events"] if e["name"] == "exception"]
    assert len(events) == 2 and all("mock_lab.py" in e["attrs"]["exception.stacktrace"] for e in events)
