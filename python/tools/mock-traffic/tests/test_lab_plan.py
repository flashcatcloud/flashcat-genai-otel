"""Design draws: shares match the contract, rates can be overridden, bad configuration is rejected, forcing works."""

from __future__ import annotations

import labkit  # noqa: F401  # first: puts the tool directory on sys.path (no conftest.py, see labkit)
import random

import mock_lab
import pytest

N = 20000
TOL = 0.015
SEEDS = (20261128, 7)

KB_SHARE = 0.88 / 5
EXPECTED = {
    "kefu": {
        "scenario": {"retry_error": 0.04, "ctl_transient_retry": 0.03, "normal": 0.93},
        "intent": {"track_shipment": 0.30, "refund_return": 0.25, "invoice": 0.20, "change_address": 0.15, "coupon": 0.10},
        "tone": {"neutral": 0.70, "satisfied": 0.08, "confused": 0.07, "frustrated": 0.10, "angry": 0.05},
        "paste": {"none": 0.95, "after": 0.05 * 0.7, "before": 0.05 * 0.3},
        "model": {"glm-5.3-flash": 0.75, "kimi-k2.6": 0.25},
    },
    "order": {
        "scenario": {"loop_max_steps": 0.03, "ctl_poll": 0.03, "result_error": 0.04, "normal": 0.90},
        "polls": {"4": 0.01, "5": 0.01, "6": 0.01},
        "model": {"deepseek-flash": 0.80, "deepseek-v4-pro": 0.20},
    },
    "rag": {
        "scenario": {"big_return": 0.07, "big_return_no_usage": 0.01, "ctl_fulltext": 0.03, "truncation": 0.05,
                     "knowledge_gap": 0.12, "normal": 0.72},
        "gap_topic": {"annual_leave": 0.12 * 0.35, "overseas_travel": 0.12 * 0.30, "gpu_quota": 0.12 * 0.20, "stock_option": 0.12 * 0.15},
        "answer_kind": {"normal": 0.88, "unknown": 0.12 * 0.5, "vague": 0.12 * 0.25, "deflect": 0.12 * 0.25},
        "kb_topic": {k: KB_SHARE for k in ("travel_expense", "prod_change", "vpn_account", "onboarding", "infosec")},
        "model": {"qwen-plus": 0.80, "qwen-max": 0.20},
    },
}


def shares(profile: str, cfg, seed: int, force=None) -> dict:
    counts = mock_lab.plan_counts(profile, cfg, random.Random(seed), N, force)
    assert counts["n"] == N
    return {k: {v: c / N for v, c in vals.items()} for k, vals in counts.items() if isinstance(vals, dict)}


def assert_shares(got: dict, expected: dict) -> None:
    for dim, exp in expected.items():
        assert set(got.get(dim, {})) <= set(exp), (dim, got.get(dim))
        for value, p in exp.items():
            actual = got.get(dim, {}).get(value, 0.0)
            assert abs(actual - p) <= TOL, f"{dim}={value}: {actual:.4f} vs {p:.4f}"


@pytest.mark.parametrize("seed", SEEDS)
@pytest.mark.parametrize("profile", ["kefu", "order", "rag"])
def test_default_shares_match_contract(profile, seed):
    assert_shares(shares(profile, mock_lab.load_config(profile, env={}), seed), EXPECTED[profile])


def test_order_number_share_follows_scenario():
    got = shares("kefu", mock_lab.load_config("kefu", env={}), SEEDS[0])
    # retry_error always asks with an order number, ctl_transient_retry never, the rest 60% of the time.
    assert abs(got["ask_order"]["true"] - (0.04 + 0.93 * mock_lab.ASK_ORDER_SHARE)) <= TOL


def test_extra_intent_adds_sixth_intent():
    cfg = mock_lab.load_config("kefu", env={"MOCK_LAB_EXTRA_INTENT": "1"})
    exp = {k: v * 0.9 for k, v in EXPECTED["kefu"]["intent"].items()}
    exp["account_security"] = 0.10
    assert_shares(shares("kefu", cfg, SEEDS[0]), {"intent": exp})


def test_rates_override_and_zero():
    env = {"MOCK_LAB_RATES": "retry_error=0, ctl_poll=0.05,big_return=0.2,knowledge_gap=0,paste=0.2"}
    kefu = shares("kefu", mock_lab.load_config("kefu", env=env), SEEDS[0])
    assert "retry_error" not in kefu["scenario"]
    assert abs(kefu["scenario"]["ctl_transient_retry"] - 0.03) <= TOL
    assert abs(kefu["paste"]["none"] - 0.8) <= TOL
    order = shares("order", mock_lab.load_config("order", env=env), SEEDS[0])
    assert abs(order["scenario"]["ctl_poll"] - 0.05) <= TOL
    rag = shares("rag", mock_lab.load_config("rag", env=env), SEEDS[0])
    assert abs(rag["scenario"]["big_return"] - 0.2) <= TOL
    assert "knowledge_gap" not in rag["scenario"] and "gap_topic" not in rag


@pytest.mark.parametrize("rates, message", [
    ("retry_eror=0.1", "unknown name"),
    ("loop_max_steps=1.5", "between 0 and 1"),
    ("loop_max_steps=-0.1", "between 0 and 1"),
    ("loop_max_steps=abc", "not a number"),
    ("loop_max_steps", "name=rate"),
    ("big_return=0.5,knowledge_gap=0.6", "more than 1"),
])
@pytest.mark.parametrize("profile", ["kefu", "rag"])
def test_bad_rates_rejected_for_every_profile(profile, rates, message):
    # The three processes share one .env, so a bad name for any profile is an error in all of them.
    with pytest.raises(mock_lab.ConfigError, match=message):
        mock_lab.load_config(profile, env={"MOCK_LAB_RATES": rates})


def test_paste_rate_not_counted_in_scenario_sum():
    mock_lab.load_config("kefu", env={"MOCK_LAB_RATES": "retry_error=0.5,ctl_transient_retry=0.5,paste=1"})


@pytest.mark.parametrize("env, message", [
    ({"MOCK_LAB_STEP_LIMIT": "2"}, "at least 3"),
    ({"MOCK_LAB_STEP_LIMIT": "x"}, "integer"),
    ({"MOCK_LAB_LABEL_KEEP_DAYS": "0"}, "at least 1"),
    ({"MOCK_LAB_LATENCY_SCALE": "-1"}, "negative"),
])
def test_other_bad_settings(env, message):
    with pytest.raises(mock_lab.ConfigError, match=message):
        mock_lab.load_config("order", env=env)


def test_defaults(tmp_path):
    cfg = mock_lab.load_config("order", env={}, script_dir=tmp_path)
    assert cfg.step_limit == 12 and cfg.keep_days == 30 and cfg.latency_scale == 1.0 and cfg.seed is None
    assert cfg.label_dir == tmp_path / "labels"
    assert not cfg.allow_default_app and not cfg.extra_intent


@pytest.mark.parametrize("profile, text, expected", [
    ("order", "scenario=loop_max_steps", {"scenario": "loop_max_steps"}),
    ("kefu", "intent=invoice,tone=angry", {"intent": "invoice", "tone": "angry"}),
    ("kefu", "paste=before", {"paste": "before"}),
    ("rag", "answer_kind=vague", {"scenario": "knowledge_gap", "answer_kind": "vague"}),
    ("rag", "gap_topic=gpu_quota", {"scenario": "knowledge_gap", "gap_topic": "gpu_quota"}),
    ("order", "polls=5", {"scenario": "ctl_poll", "polls": 5}),
])
def test_force_applies_and_marks_forced(profile, text, expected):
    force = mock_lab.parse_force(text, profile)
    cfg = mock_lab.load_config(profile, env={})
    rng = random.Random(1)
    for _ in range(300):
        d = mock_lab.draw(profile, cfg, rng, force)
        assert d["forced"] is True
        for k, v in expected.items():
            assert d[k] == v


def test_unforced_draws_are_not_forced():
    cfg = mock_lab.load_config("rag", env={})
    rng = random.Random(1)
    assert not any(mock_lab.draw("rag", cfg, rng)["forced"] for _ in range(100))


@pytest.mark.parametrize("profile, text", [
    ("order", "scenario=retry_error"),
    ("kefu", "gap_topic=gpu_quota"),
    ("kefu", "tone=furious"),
    ("rag", "scenario=big_return,answer_kind=vague"),
    ("order", "scenario=normal,polls=4"),
    ("order", "polls=0"),
    ("kefu", "intent"),
])
def test_bad_force_rejected(profile, text):
    with pytest.raises(mock_lab.ConfigError):
        mock_lab.parse_force(text, profile)


def test_draw_is_reproducible_with_seed():
    cfg = mock_lab.load_config("kefu", env={})
    a = [mock_lab.draw("kefu", cfg, random.Random(5)) for _ in range(3)]
    b = [mock_lab.draw("kefu", cfg, random.Random(5)) for _ in range(3)]
    assert a == b
