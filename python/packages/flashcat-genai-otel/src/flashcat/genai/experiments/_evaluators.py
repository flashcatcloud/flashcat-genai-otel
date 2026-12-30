"""Evaluators: local functions, platform evaluators and the mapping of return values to results (contract §11)."""

from __future__ import annotations

import functools
import math
import re
from dataclasses import dataclass
from typing import Any, Callable, Mapping, Sequence

ASSESSMENTS = ("", "pass", "fail")
_NAME_RE = re.compile(r"[^a-z0-9_]")
_NAME_ATTR = "__flashcat_evaluator_name__"
_DECLARATION_ATTR = "__flashcat_evaluator_declaration__"


@dataclass
class EvaluationResult:
    """One evaluator's result for one record.

    A local evaluator can return one of these (or a dict with the same keys) to give an assessment together with a
    value or label and an explanation. status and status_reason come from platform evaluators ("ok", "skipped",
    "error"); local results are "ok" or "error". "pending" marks a deferred platform evaluator whose result has not
    arrived (status_reason "wait_timeout" once the run stopped waiting): not evaluated in time, not a failure.
    """

    assessment: str = ""
    value: Any = None
    label: str = ""
    explanation: str = ""
    error: str = ""
    data_type: str = ""
    status: str = ""
    status_reason: str = ""

    def to_record(self, name: str) -> dict:
        """The entry for record/add (local evaluators only)."""
        return {"name": name, "data_type": self.data_type, "value": self.value, "label": self.label,
                "assessment": self.assessment, "explanation": self.explanation, "error": self.error}


class RemoteEvaluator:
    """A platform evaluator, referenced by its name in the application's business group. The platform runs it."""

    def __init__(self, name: str) -> None:
        if not isinstance(name, str) or not name.strip():
            raise ValueError("RemoteEvaluator needs the evaluator name")
        self.name = name.strip()

    def __repr__(self) -> str:
        return f"RemoteEvaluator({self.name!r})"


def evaluator(name: str | Callable | None = None, *, data_type: str = "", higher_is_better: bool | None = None,
              labels: Sequence[Mapping[str, Any]] = (), min_delta: float | None = None, revision: str = "",
              judge_model: str = "") -> Callable:
    """Give a local evaluator a display name: @fx.evaluator("answer_matches"). Without a name the function name is used.

    The keyword arguments declare what its results mean, so the platform can tell better from worse when it compares two
    experiments (contract §11.5). They do not change how return values are read:

    - data_type: "boolean", "numeric" or "categorical".
    - higher_is_better: the direction of a numeric result.
    - labels: the labels of a categorical result from worst to best, as {"key": "wrong", "pass": False}. pass may be left out.
    - min_delta: differences up to this size count as no change.
    - revision, judge_model: the version of the scoring criteria and the model that judges. Results of different
      revisions are not comparable.
    """
    declared = {k: v for k, v in (("data_type", data_type), ("higher_is_better", higher_is_better),
                                  ("labels", _labels(labels)), ("min_delta", min_delta), ("revision", revision),
                                  ("judge_model", judge_model)) if v not in (None, "", [])}

    def deco(fn: Callable, display: str | None) -> Callable:
        if not callable(fn):
            raise TypeError("evaluator() decorates a function")

        @functools.wraps(fn)
        def wrapper(*args: Any, **kwargs: Any) -> Any:
            return fn(*args, **kwargs)

        setattr(wrapper, _NAME_ATTR, display or getattr(fn, "__name__", None) or type(fn).__name__)
        if declared:
            setattr(wrapper, _DECLARATION_ATTR, declared)
        return wrapper

    if callable(name):
        return deco(name, None)
    if name is None and declared:
        return lambda fn: deco(fn, None)
    if not isinstance(name, str) or not name.strip():
        raise ValueError("evaluator() needs a non-empty name")
    return lambda fn: deco(fn, name.strip())


def _labels(labels: Sequence[Mapping[str, Any]]) -> list[dict]:
    out = []
    for label in labels or ():
        # The platform ignores keys it does not know, so a misspelled "pass" would be lost without a word.
        if not isinstance(label, Mapping) or "key" not in label or not {"key", "pass"}.issuperset(label):
            raise ValueError(f'labels take dicts such as {{"key": "wrong", "pass": False}}, got {label!r}')
        out.append(dict(label))
    return out


def declaration(fn: Callable) -> dict:
    """What evaluator() declared for this local evaluator, as experiment/create takes it. Empty without a declaration."""
    return getattr(fn, _DECLARATION_ATTR, {})


def normalize_name(name: str) -> str:
    """Normalize to a score name (^[a-z][a-z0-9_]{0,63}$): lower case, other characters become _, leading non-letters
    and trailing underscores dropped."""
    s = _NAME_RE.sub("_", str(name).lower()).lstrip("_0123456789").rstrip("_")[:64]
    if not s:
        raise ValueError(f"evaluator name {name!r} has no letters; give it a name with fx.evaluator(\"name\")")
    return s


def local_name(fn: Callable) -> str:
    raw = getattr(fn, _NAME_ATTR, None) or getattr(fn, "__name__", None) or type(fn).__name__
    return normalize_name(raw)


def error_result(message: str) -> EvaluationResult:
    return EvaluationResult(error=message[:1024], status="error")


def exception_text(e: BaseException, limit: int = 1024) -> str:
    return f"{type(e).__name__}: {e}"[:limit]


def to_result(ret: Any) -> EvaluationResult:
    """Map a local evaluator's return value to a result (contract §11, return values).

    bool -> boolean with pass / fail; int / float -> numeric; str -> categorical label; dict or EvaluationResult ->
    numeric when it has a value, categorical when it has a label, boolean when it only has an assessment (value 1 / 0);
    anything else, including None, is an error.
    """
    if isinstance(ret, bool):
        return EvaluationResult(assessment="pass" if ret else "fail", value=ret, data_type="boolean", status="ok")
    if isinstance(ret, (int, float)):
        if not math.isfinite(ret):
            return error_result("non-finite value")
        return EvaluationResult(value=ret, data_type="numeric", status="ok")
    if isinstance(ret, str):
        return EvaluationResult(label=ret, data_type="categorical", status="ok")
    if isinstance(ret, EvaluationResult):
        fields: Mapping[str, Any] = {"assessment": ret.assessment, "value": ret.value, "label": ret.label,
                                     "explanation": ret.explanation, "error": ret.error}
    elif isinstance(ret, Mapping):
        fields = ret
    else:
        return error_result("unsupported return type")
    return _from_fields(fields)


def _from_fields(f: Mapping[str, Any]) -> EvaluationResult:
    explanation = "" if f.get("explanation") is None else str(f.get("explanation"))
    if f.get("error"):
        return EvaluationResult(error=str(f["error"])[:1024], explanation=explanation, status="error")
    assessment = str(f.get("assessment") or "").strip().lower()
    if assessment not in ASSESSMENTS:
        return error_result(f"invalid assessment {f.get('assessment')!r}: use pass, fail or leave it empty")
    value, label = f.get("value"), f.get("label")
    label = "" if label is None else str(label)
    out = EvaluationResult(assessment=assessment, label=label, explanation=explanation, status="ok")
    if value is not None:
        if isinstance(value, bool):
            out.value, out.data_type = value, "boolean"
            out.assessment = assessment or ("pass" if value else "fail")
        elif isinstance(value, (int, float)) and math.isfinite(value):
            out.value, out.data_type = value, "numeric"
        else:
            return error_result("value must be a finite number or a bool")
    elif label:
        out.data_type = "categorical"
    elif assessment:
        out.value, out.data_type = (1 if assessment == "pass" else 0), "boolean"
    else:
        return error_result("no value, label or assessment")
    return out


def from_platform(score: Mapping[str, Any]) -> EvaluationResult:
    """Map a platform result: the score returned by experiment/evaluate, or an item of experiment/eval/list. The
    status is kept as given (ok, error, skipped, pending); a boolean value stays a bool."""
    status = str(score.get("status") or "ok")
    reason = str(score.get("status_reason") or "")
    return EvaluationResult(
        assessment=str(score.get("assessment") or ""), value=score.get("value"), label=str(score.get("label") or ""),
        explanation=str(score.get("explanation") or ""), error=reason if status == "error" else "",
        data_type=str(score.get("data_type") or ""), status=status, status_reason=reason,
    )
