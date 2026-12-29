"""Corpus: minimum sizes from the contract, no masking matches, no design words, documents in range."""

from __future__ import annotations

import labkit  # noqa: F401  # first: puts the tool directory on sys.path (no conftest.py, see labkit)
import itertools
import json
import random
import re

import lab_corpus as corpus
import mock_lab
import pytest
from flashcat.genai._processors import DEFAULT_PATTERNS

PATTERNS = [(name, re.compile(rx)) for name, rx, _ in DEFAULT_PATTERNS]

# English label values that must never appear in reported text.
DESIGN_WORDS = (
    [s for rates in mock_lab.SCENARIOS.values() for s in rates] + ["normal"]
    + [n for n, _ in mock_lab.INTENTS] + [mock_lab.EXTRA_INTENT[0]]
    + [n for n, _ in mock_lab.TONES] + [n for n, _ in mock_lab.GAP_TOPICS] + [n for n, _ in mock_lab.ANSWER_KINDS]
    + list(mock_lab.KB_TOPICS) + ["mock", "lab"]
)


def tokens_for(text: str) -> int:
    # Same formula as mock_traffic.tokens_for (that module runs as a script and is not imported here).
    return max(8, int(sum(1 if ord(c) > 127 else 0.25 for c in text)))


def generated_texts() -> list[str]:
    out = list(corpus.all_texts())
    for seed in range(200):
        rng = random.Random(seed)
        for intent in corpus.INTENTS.values():
            for key in ("with_order", "without_order", "answers_order", "answers_faq"):
                out.append(corpus.fill(rng.choice(intent[key]), rng)[0])
        out.append(corpus.fill(rng.choice(corpus.SHIPMENT_QUESTIONS), rng)[0])
        out.append(rng.choice(corpus.REDIRECT_QUESTIONS).format(oid=corpus.order_id(rng), address=corpus.address(rng)))
        out.append(corpus.paste_text(rng, corpus.order_id(rng)))
        out.append(corpus.paste_text(rng))
    for key, topic in corpus.KB_TOPICS.items():
        out += [corpus.kb_document(key), json.dumps(corpus.fulltext_result(key), ensure_ascii=False),
                corpus.fulltext_summary(key), corpus.truncated_answer(key, 256)]
        out += [q.format(title=topic["handbook_title"]) for q in corpus.FULLTEXT_QUESTIONS]
    out += [mock_lab.KEFU_SYSTEM, mock_lab.PLANNER_SYSTEM, mock_lab.SPECIALIST_SYSTEM, mock_lab.REWRITE_SYSTEM, mock_lab.ANSWER_SYSTEM,
            json.dumps(mock_lab.KEFU_TOOLS, ensure_ascii=False), json.dumps(mock_lab.ORDER_TOOLS, ensure_ascii=False)]
    return out


@pytest.fixture(scope="module")
def texts():
    return generated_texts()


def test_intent_question_counts():
    assert set(corpus.INTENTS) == {n for n, _ in mock_lab.INTENTS} | {mock_lab.EXTRA_INTENT[0]}
    for name, intent in corpus.INTENTS.items():
        assert len(intent["with_order"]) + len(intent["without_order"]) >= 12, name
        assert len(intent["with_order"]) >= 5 and len(intent["without_order"]) >= 5, name
        assert all("{oid}" in q for q in intent["with_order"]), name
        assert not any("{oid}" in q for q in intent["without_order"]), name
        assert intent["answers_order"] and intent["answers_faq"]


def test_tone_gap_fulltext_counts():
    assert set(corpus.TONES) == {n for n, _ in mock_lab.TONES}
    for name, variants in corpus.TONES.items():
        assert len(variants) >= 3 and all("{question}" in v for v in variants), name
    assert set(corpus.GAP_TOPICS) == {n for n, _ in mock_lab.GAP_TOPICS}
    for name, questions in corpus.GAP_TOPICS.items():
        assert len(questions) >= 6, name
    for kind in ("unknown", "vague", "deflect"):
        assert len(corpus.GAP_ANSWERS[kind]) >= 3
    assert len(corpus.FULLTEXT_QUESTIONS) >= 4
    assert all("全文" in q or "通读" in q for q in corpus.FULLTEXT_QUESTIONS)


def test_no_masking_pattern_matches(texts):
    for text in texts:
        for name, rx in PATTERNS:
            m = rx.search(text)
            assert m is None, f"{name} matches {m.group(0)!r} in {text[:80]!r}"


def test_no_design_words(texts):
    for text in texts:
        low = re.sub(r"\{\w+\}", "", text).lower()  # template placeholders are never reported
        for word in DESIGN_WORDS:
            assert word.lower() not in low, f"{word!r} in {text[:80]!r}"


def test_paste_length():
    for seed in range(300):
        text = corpus.paste_text(random.Random(seed))
        assert 600 <= len(text) <= 1500, len(text)


def _articles(text: str) -> list[str]:
    return [re.sub(r"^第[零一二三四五六七八九十百]+条 ", "", line) for line in text.splitlines() if re.match(r"^第[零一二三四五六七八九十百]+条 ", line)]


@pytest.mark.parametrize("topic", list(corpus.KB_TOPICS))
def test_documents(topic):
    doc = corpus.kb_document(topic)
    lo, hi = corpus.KB_DOC_RANGE
    assert lo <= len(doc) <= hi
    arts = _articles(doc)
    assert len(arts) == len(set(arts))
    for _, _, fact, _ in corpus.KB_TOPICS[topic]["qa"]:
        assert fact in doc

    full = corpus.fulltext_result(topic)
    serialized = json.dumps(full, ensure_ascii=False)
    lo, hi = corpus.FULLTEXT_RANGE
    assert lo <= len(serialized) <= hi and lo <= len(full["content"]) <= hi
    assert len(serialized) <= 32768 and not serialized.endswith("…[truncated]")
    assert tokens_for(serialized) > 25000
    assert len(re.findall(r"^第[一二三四五六七八九十]+章 ", full["content"], flags=re.M)) == 12
    arts = _articles(full["content"])
    assert len(arts) == len(set(arts))
    summary = corpus.fulltext_summary(topic)
    assert len(summary.splitlines()) == 13 and tokens_for(summary) < 1024

    cut = corpus.truncated_answer(topic, 256)
    assert 200 <= len(cut) <= 256 and cut[-1] not in "。？！?!."


def test_big_return_payload_in_range():
    keys = list(corpus.KB_TOPICS)
    for top in keys:
        for others in itertools.permutations([k for k in keys if k != top], 2):
            hits = [{"doc": corpus.KB_TOPICS[k]["doc"], "score": 0.871, "content": corpus.kb_document(k)} for k in (top, *others)]
            s = json.dumps(hits, ensure_ascii=False)
            assert 28000 <= len(s) <= 31000, len(s)
            # The answer call adds a short system prompt and the question; the hits alone already clear 25000.
            assert tokens_for(s) + 100 > 25000
