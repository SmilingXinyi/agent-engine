"""Exercise both SDKs against the built CLI and a local, scripted model."""

import json
import os
from pathlib import Path
import subprocess
import tempfile
import threading
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer

from python.agent_engine import AgentEngine, RPCError


class Model(BaseHTTPRequestHandler):
    def log_message(self, *_args):
        pass

    def do_POST(self):
        request = json.loads(self.rfile.read(int(self.headers["Content-Length"])))
        messages = request["messages"]
        last = messages[-1]
        prompt = last["content"]
        reply = {"role": "assistant", "content": prompt}
        finish = "stop"
        if last["role"] == "user" and prompt in ("write", "ask"):
            name, args = ("write_file", {"path": "note", "content": "hello"}) if prompt == "write" else (
                "ask_user", {"question": "Color?", "choices": ["red", "blue"]}
            )
            reply["content"] = None
            reply["tool_calls"] = [{
                "type": "function", "id": f"call-{len(messages)}",
                "function": {"name": name, "arguments": json.dumps(args)},
            }]
            finish = "tool_calls"
        elif prompt == "previous":
            reply["content"] = messages[-2]["content"]
        response = {
            "choices": [{"message": reply, "finish_reason": finish}],
            "usage": {"prompt_tokens": 3, "completion_tokens": 1, "total_tokens": 4},
        }
        self.send_response(200)
        self.send_header("Content-Type", "application/json")
        self.end_headers()
        self.wfile.write(json.dumps(response).encode())


def python_client(binary, root):
    events = []

    def approve(tool):
        assert tool["name"] == "write_file" and tool["arguments"]["path"] == "note"
        return True

    with AgentEngine(root, binary=binary, on_event=events.append, confirm_tool=approve,
                     ask_user=lambda question: question["choices"][1]) as engine:
        assert engine.run("/exit\n你好").text == "/exit\n你好"
        try:
            engine.run("invalid", model="unknown-model")
        except RPCError as error:
            assert error.code == -32602
        else:
            raise AssertionError("unknown model accepted")
        assert engine.run("ask").text == "blue"
        result = engine.run("write")
        assert result.stop_reason == "natural" and result.usage["totalTokens"] == 8
        assert result.context is not None and result.context["total"] > 0
        assert result.context["categories"]["toolDefinitions"] > 0
        assert result.tools[0]["status"] == "completed"
        assert (root / "note").read_text() == "hello"
        assert [e["type"] for e in events if e["runId"] == result.run_id] == [
            "step.started", "tool.requested", "tool.ended", "step.ended", "step.started", "step.ended"
        ]
        assert engine.run("saved").text == "saved"
    (root / "note").unlink()

    def cancel(_tool):
        assert engine.cancel()
        return True

    with AgentEngine(root, binary=binary, confirm_tool=cancel) as engine:
        assert engine.run("previous").text == "saved"
        assert engine.run("write").error == "cancelled"
        assert not (root / "note").exists()
        assert engine.run("continued").text == "continued"


def main():
    sdk = Path(__file__).resolve().parent
    with tempfile.TemporaryDirectory() as temp, ThreadingHTTPServer(("127.0.0.1", 0), Model) as model:
        worker = threading.Thread(target=model.serve_forever, daemon=True)
        worker.start()
        try:
            binary = Path(temp) / "agent-engine"
            subprocess.run(["go", "build", "-o", binary, "./cli/cmd/agent-engine"], cwd=sdk.parent, check=True)
            os.chdir(temp)
            os.environ.update(AGENT_LLM_BASE_URL=f"http://127.0.0.1:{model.server_port}/v1",
                              AGENT_MODEL="test", AGENT_LLM_TOKEN="test-only")
            for language in ("python", "typescript"):
                root = Path(temp) / f"{language} project"
                root.mkdir()
                subprocess.run([binary, "init", root], stdin=subprocess.DEVNULL, check=True)
                (root / ".agents/tools.yaml").write_text("builtinTools: {write_file: {}, ask_user: {}}\n")
                if language == "python":
                    python_client(binary, root)
                else:
                    subprocess.run(["node", sdk / "typescript/test.mjs", binary, root], check=True, timeout=30)
                assert not (root / ".agents/state/turns/latest.ndjson").exists()
                print(f"{language} SDK passed", flush=True)
        finally:
            model.shutdown()
            worker.join()


if __name__ == "__main__":
    main()
