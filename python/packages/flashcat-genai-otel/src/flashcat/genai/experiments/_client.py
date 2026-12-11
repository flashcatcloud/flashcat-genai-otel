"""HTTP client for the platform experiment API (contract §11), standard library only.

Requests go to FLASHCAT_PLATFORM_URL + /api/n9e-plus/agentobs/<path> with the personal token in X-User-Token (the header
name can be changed with FLASHCAT_USER_TOKEN_HEADER). Responses are {"dat": ..., "err": ""}. A non-empty err (auth,
license, permission) fails at once. Business errors come back in dat.error = {"code", "message", "hint"}: the codes
too_many_requests and backend_error are retried, like network errors and 5xx responses; any other code fails at once.
"""

from __future__ import annotations

import http.client
import json
import os
import time
import urllib.error
import urllib.request
from typing import Any, Callable

from ..version import __version__

API_PREFIX = "/api/n9e-plus/agentobs/"
DEFAULT_TIMEOUT_S = 30.0
# The platform answers evaluate within its evaluate_timeout_seconds setting (10 to 300 seconds). The runner waits for
# the upper limit plus 10 seconds, so the platform always times out first and a slow evaluation is never retried.
EVALUATE_TIMEOUT_S = 310.0
# Waits before the first, second and third retry.
BACKOFF_S: tuple[float, ...] = (2.0, 8.0, 30.0)
RETRY_CODES = ("too_many_requests", "backend_error")
TOKEN_HEADER = "X-User-Token"

ENV_PLATFORM_URL = "FLASHCAT_PLATFORM_URL"
ENV_USER_TOKEN = "FLASHCAT_USER_TOKEN"
ENV_USER_TOKEN_HEADER = "FLASHCAT_USER_TOKEN_HEADER"


class ExperimentError(Exception):
    """A runner or platform error. code and hint are set for platform business errors (dat.error); details holds the
    whole error object, including fields specific to a code (such as max for batch_too_large)."""

    def __init__(self, message: str, code: str = "", hint: str = "", details: dict | None = None) -> None:
        self.code = code
        self.message = message
        self.hint = hint
        self.details = dict(details or {})
        text = f"{code}: {message}" if code else message
        if hint:
            text += f" (hint: {hint})"
        super().__init__(text)


def _env(name: str) -> str | None:
    v = os.environ.get(name)
    return v.strip() if v and v.strip() else None


def retryable(e: ExperimentError) -> bool:
    """Whether call() would retry this error: rate limits, platform errors, network errors and HTTP 5xx."""
    return e.code in RETRY_CODES or e.code == "network_error" or e.code.startswith("http_5")


class _Retryable(Exception):
    def __init__(self, error: ExperimentError) -> None:
        super().__init__(str(error))
        self.error = error


class Client:
    """One client per call site; holds the base URL and the token, never logs or formats the token."""

    def __init__(self, base_url: str, token: str, header: str = TOKEN_HEADER,
                 sleep: Callable[[float], None] = time.sleep) -> None:
        self.base_url = base_url.rstrip("/")
        self._token = token
        self._header = header
        self._sleep = sleep

    @classmethod
    def from_env(cls) -> "Client":
        """Read FLASHCAT_PLATFORM_URL and FLASHCAT_USER_TOKEN; raise ExperimentError before any request when one is missing."""
        missing = [n for n in (ENV_PLATFORM_URL, ENV_USER_TOKEN) if not _env(n)]
        if missing:
            raise ExperimentError(
                f"{' and '.join(missing)} not set: experiments need the platform address and a personal token "
                f"(create one under the account settings; token authentication must be enabled on the platform)")
        url = _env(ENV_PLATFORM_URL) or ""
        if not url.startswith(("http://", "https://")):
            raise ExperimentError(f"{ENV_PLATFORM_URL} must be a full http(s) URL")
        return cls(url, _env(ENV_USER_TOKEN) or "", _env(ENV_USER_TOKEN_HEADER) or TOKEN_HEADER)

    def call(self, path: str, body: dict, timeout: float = DEFAULT_TIMEOUT_S, retry: bool = True) -> Any:
        """POST body to path and return dat. Retries per BACKOFF_S (retry=False fails at once, for callers that poll
        anyway); raises ExperimentError."""
        attempt = 0
        while True:
            try:
                return self._once(path, body, timeout)
            except _Retryable as e:
                if not retry or attempt >= len(BACKOFF_S):
                    raise e.error from None
                self._sleep(BACKOFF_S[attempt])
                attempt += 1

    def _once(self, path: str, body: dict, timeout: float) -> Any:
        data = json.dumps(body, ensure_ascii=False, default=str).encode("utf-8")
        req = urllib.request.Request(self.base_url + API_PREFIX + path, data=data, method="POST", headers={
            "Content-Type": "application/json",
            "Accept": "application/json",
            "User-Agent": f"flashcat-genai-otel-python/{__version__}",
            self._header: self._token,
        })
        try:
            with urllib.request.urlopen(req, timeout=timeout) as resp:  # noqa: S310  The URL is the configured platform.
                raw = resp.read()
        except urllib.error.HTTPError as e:
            raw = b""
            try:
                raw = e.read()
            except Exception:  # noqa: BLE001
                pass
            msg = _err_text(raw) or e.reason or ""
            err = ExperimentError(f"{path}: HTTP {e.code} {msg}".rstrip(), code=f"http_{e.code}")
            if e.code >= 500:
                raise _Retryable(err) from None
            raise err from None
        except (urllib.error.URLError, OSError, http.client.HTTPException) as e:  # Connection refused, DNS, timeouts.
            reason = getattr(e, "reason", e)
            raise _Retryable(ExperimentError(f"{path}: network error: {reason}", code="network_error")) from None
        try:
            payload = json.loads(raw.decode("utf-8") or "null")
        except ValueError:
            raise ExperimentError(f"{path}: response is not JSON", code="bad_response") from None
        if not isinstance(payload, dict):
            raise ExperimentError(f"{path}: unexpected response", code="bad_response")
        if payload.get("err"):
            raise ExperimentError(f"{path}: {payload['err']}")
        dat = payload.get("dat")
        error = dat.get("error") if isinstance(dat, dict) else None
        if isinstance(error, dict) and error.get("code"):
            err = ExperimentError(str(error.get("message") or ""), code=str(error["code"]), hint=str(error.get("hint") or ""),
                                  details=error)
            if err.code in RETRY_CODES:
                raise _Retryable(err)
            raise err
        return dat


def _err_text(raw: bytes) -> str:
    try:
        payload = json.loads(raw.decode("utf-8"))
        if isinstance(payload, dict) and payload.get("err"):
            return str(payload["err"])
    except Exception:  # noqa: BLE001
        pass
    text = raw.decode("utf-8", errors="replace").strip()
    return text[:200]
