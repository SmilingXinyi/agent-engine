"""Synchronous client for the local agent-engine rpc process."""

from __future__ import annotations

import json
import os
import subprocess
import threading
from dataclasses import dataclass
from typing import Any, Callable, Mapping

Record = dict[str, Any]


@dataclass(frozen=True)
class TurnResult:
    run_id: str
    stop_reason: str
    text: str
    usage: dict[str, int]
    tools: list[dict[str, str]]
    error: str | None = None
    context: Record | None = None


class RPCError(RuntimeError):
    def __init__(self, code: int, message: str):
        super().__init__(message)
        self.code = code


class AgentEngine:
    """Own one workspace. Use a with block or call close() to release its lock."""

    def __init__(
        self,
        cwd: str | os.PathLike,
        *,
        binary: str | os.PathLike = "agent-engine",
        env: Mapping[str, str] | None = None,
        on_event: Callable[[Record], None] | None = None,
        confirm_tool: Callable[[Record], bool] | None = None,
        ask_user: Callable[[Record], str] | None = None,
    ):
        self._on_event = on_event
        self._confirm = confirm_tool
        self._ask = ask_user
        self._lock = threading.Lock()
        self._sequence = 0
        self._active: int | None = None
        self._closed = False
        self._process = subprocess.Popen(
            [binary, "rpc", "--", cwd],
            stdin=subprocess.PIPE,
            stdout=subprocess.PIPE,
            encoding="utf-8",
            env={**os.environ, **(env or {})},
        )
        try:
            self._send({
                "id": 0,
                "method": "initialize",
                "params": {
                    "protocolVersion": 1,
                    "confirmTool": confirm_tool is not None,
                    "askUser": ask_user is not None,
                },
            })
            if self._receive(0)["protocolVersion"] != 1:
                raise RuntimeError("Unsupported RPC version")
        except BaseException:
            self.close()
            raise

    def __enter__(self) -> AgentEngine:
        return self

    def __exit__(self, *_exc) -> None:
        self.close()

    def run(self, prompt: str, *, model: str = "") -> TurnResult:
        with self._lock:
            if self._active is not None:
                raise RuntimeError("A turn is already running")
            self._sequence += 1
            request_id = self._sequence
            self._send({
                "id": request_id,
                "method": "turn/run",
                "params": {"prompt": prompt, "model": model},
            })
            self._active = request_id
        try:
            result = self._receive(request_id)
            return TurnResult(
                result["runId"], result["stopReason"], result["text"],
                result["usage"], result["tools"], result.get("error"), result.get("context"),
            )
        except RPCError:
            raise
        except BaseException:
            # A partial exchange cannot safely be replayed.
            self.close()
            raise
        finally:
            with self._lock:
                self._active = None

    def cancel(self) -> bool:
        """Send a cancellation from a callback or another thread. run() receives the outcome."""
        with self._lock:
            if self._active is None or self._closed:
                return False
            self._send({
                "id": f"cancel-{self._active}",
                "method": "turn/cancel",
                "params": {"requestId": self._active},
            })
            return True

    def close(self) -> None:
        with self._lock:
            if self._closed:
                return
            self._closed = True
            try:
                self._process.stdin.close()
            except BrokenPipeError:
                pass
        try:
            self._process.wait(timeout=5)
        except subprocess.TimeoutExpired:
            self._process.kill()
            self._process.wait()
        finally:
            self._process.stdout.close()

    def _send(self, message: Record) -> None:
        if self._closed:
            raise RuntimeError("Agent Engine is closed")
        line = json.dumps({"jsonrpc": "2.0", **message}, ensure_ascii=False)
        if len(line.encode("utf-8")) > 8 * 1024 * 1024:
            raise ValueError("RPC message exceeds 8 MiB")
        self._process.stdin.write(line + "\n")
        self._process.stdin.flush()

    def _receive(self, request_id: int) -> Record:
        for line in self._process.stdout:
            message = json.loads(line)
            if message.get("jsonrpc") != "2.0":
                raise RuntimeError("Invalid RPC response")
            method = message.get("method")
            if method is None:
                if str(message["id"]).startswith("cancel-"):
                    continue
                if message["id"] != request_id:
                    raise RuntimeError("Unexpected response ID")
                if "error" in message:
                    error = message["error"]
                    raise RPCError(error["code"], error["message"])
                return message["result"]

            params = message["params"]
            if params["requestId"] != request_id:
                continue
            if method == "turn/event":
                if self._on_event is not None:
                    self._on_event(params)
                continue
            if method == "tool/confirm":
                reply = {"approved": self._confirm is not None and self._confirm(params) is True}
            elif method == "user/ask" and self._ask is not None:
                reply = {"answer": self._ask(params)}
            else:
                if "id" in message:
                    with self._lock:
                        self._send({"id": message["id"], "error": {"code": -32601, "message": "Unknown method"}})
                continue
            with self._lock:
                self._send({"id": message["id"], "result": reply})
        raise ConnectionError("Agent Engine disconnected. The turn outcome may be unknown.")
