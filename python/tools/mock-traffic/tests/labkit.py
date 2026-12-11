"""Helpers for the mock-traffic tests.

There is deliberately no conftest.py here: the SDK's tests import helpers with `from conftest import ...`, and a second
conftest module in the same pytest run would shadow theirs. Test modules import this module first instead.

The SDK's providers are process-wide, so anything that looks at spans runs mock_traffic.py in a subprocess that reports
to a fake OTLP receiver started here (it also accepts /v1/metrics). The subprocess environment drops OTEL_*, FLASHCAT_*,
MOCK_* and proxy variables inherited from the developer's shell.
"""

from __future__ import annotations

import gzip
import json
import os
import subprocess
import sys
import threading
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
from pathlib import Path

TESTS_DIR = Path(__file__).resolve().parent
TOOL_DIR = TESTS_DIR.parent
MOCK = TOOL_DIR / "mock_traffic.py"
LAB_LABELS = TOOL_DIR / "lab_labels.py"
TOOL_FILES = ("mock_traffic.py", "mock_lab.py", "lab_corpus.py", "lab_labels.py")

if str(TOOL_DIR) not in sys.path:
    sys.path.insert(0, str(TOOL_DIR))


def _any(v):
    kind = v.WhichOneof("value")
    if kind == "array_value":
        return [_any(x) for x in v.array_value.values]
    if kind == "kvlist_value":
        return {kv.key: _any(kv.value) for kv in v.kvlist_value.values}
    return getattr(v, kind) if kind else None


class Receiver:
    """Fake OTLP/HTTP receiver that keeps every request."""

    def __init__(self) -> None:
        self.requests: list[dict] = []
        self.lock = threading.Lock()
        receiver = self

        class H(BaseHTTPRequestHandler):
            def log_message(self, *a):
                pass

            def do_POST(self):  # noqa: N802
                body = self.rfile.read(int(self.headers.get("Content-Length", 0)))
                if self.headers.get("Content-Encoding") == "gzip":
                    body = gzip.decompress(body)
                with receiver.lock:
                    receiver.requests.append({"path": self.path, "body": body,
                                              "headers": {k.lower(): v for k, v in self.headers.items()}})
                self.send_response(200)
                self.send_header("Content-Type", "application/x-protobuf")
                self.send_header("Content-Length", "0")
                self.end_headers()

        self.server = ThreadingHTTPServer(("127.0.0.1", 0), H)
        self.server.daemon_threads = True
        threading.Thread(target=self.server.serve_forever, daemon=True).start()
        self.url = f"http://127.0.0.1:{self.server.server_address[1]}"

    def close(self) -> None:
        self.server.shutdown()
        self.server.server_close()

    def spans(self) -> list[dict]:
        from opentelemetry.proto.collector.trace.v1.trace_service_pb2 import ExportTraceServiceRequest

        out = []
        with self.lock:
            bodies = [r["body"] for r in self.requests if r["path"] == "/v1/traces"]
        for body in bodies:
            req = ExportTraceServiceRequest()
            req.ParseFromString(body)
            for rs in req.resource_spans:
                res = {kv.key: _any(kv.value) for kv in rs.resource.attributes}
                for ss in rs.scope_spans:
                    for sp in ss.spans:
                        out.append({
                            "name": sp.name, "scope": ss.scope.name, "resource": res,
                            "trace_id": sp.trace_id.hex(), "span_id": sp.span_id.hex(), "parent": sp.parent_span_id.hex(),
                            "attrs": {kv.key: _any(kv.value) for kv in sp.attributes},
                            "status": sp.status.code, "status_message": sp.status.message,
                            "start": sp.start_time_unix_nano, "end": sp.end_time_unix_nano,
                            "events": [{"name": e.name, "attrs": {kv.key: _any(kv.value) for kv in e.attributes}} for e in sp.events],
                        })
        out.sort(key=lambda s: (s["start"], s["end"]))
        return out


def clean_env(extra: dict | None = None) -> dict:
    env = {k: v for k, v in os.environ.items()
           if not k.startswith(("OTEL_", "FLASHCAT_", "MOCK_")) and "proxy" not in k.lower()}
    env["NO_PROXY"] = "127.0.0.1,localhost"
    env.update(extra or {})
    return env


def run_mock(args: list[str], *, env: dict | None = None, receiver: Receiver | None = None, script: Path = MOCK,
             python_args: tuple = (), timeout: float = 120, cwd: Path | None = None) -> subprocess.CompletedProcess:
    e = dict(env or {})
    if receiver is not None:
        e.setdefault("FLASHCAT_ENDPOINT", receiver.url + "/v1/traces")
        e.setdefault("FLASHCAT_API_KEY", "test:test")
    return subprocess.run([sys.executable, *python_args, str(script), *args], env=clean_env(e), capture_output=True,
                          text=True, timeout=timeout, cwd=str(cwd) if cwd else None)


def lab_env(label_dir: Path, seed: int = 20261128, **extra) -> dict:
    env = {"MOCK_LAB": "1", "MOCK_LAB_LABEL_DIR": str(label_dir), "MOCK_LAB_SEED": str(seed), "MOCK_LAB_LATENCY_SCALE": "0"}
    env.update(extra)
    return env


def label_lines(stdout: str) -> list[str]:
    return [line[len("LAB_LABEL "):] for line in stdout.splitlines() if line.startswith("LAB_LABEL ")]


def input_text(span: dict) -> str | None:
    """The text of the single user message on an agent span (gen_ai.input.messages)."""
    raw = span["attrs"].get("gen_ai.input.messages")
    if raw is None:
        return None
    msgs = json.loads(raw)
    return "".join(p.get("content", "") for m in msgs for p in m.get("parts", []) if p.get("type") == "text")
