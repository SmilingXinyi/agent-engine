// Run via sdk/test.py against a real CLI and the local scripted model.
import assert from "node:assert/strict";
import { readFile, unlink, access } from "node:fs/promises";
import { AgentEngine, RPCError } from "./dist/index.js";

const [, , binary, cwd] = process.argv;
const note = cwd + "/note";
const events = [];
const engine = await AgentEngine.open({
  binary, cwd,
  onEvent: (event) => events.push(event),
  confirmTool: async (tool) => tool.name === "write_file" && tool.arguments.path === "note",
  askUser: (question) => question.choices[1],
});
try {
  assert.equal((await engine.run("/exit\n你好")).text, "/exit\n你好");
  await assert.rejects(engine.run("invalid", { model: "unknown-model" }), RPCError);
  assert.equal((await engine.run("ask")).text, "blue");
  const result = await engine.run("write");
  assert.equal(result.stopReason, "natural");
  assert.equal(result.usage.totalTokens, 8);
  assert.ok(result.context?.total > 0);
  assert.ok(result.context?.categories.toolDefinitions > 0);
  assert.equal(result.tools[0].status, "completed");
  assert.equal(await readFile(note, "utf8"), "hello");
  assert.deepEqual(events.filter(e => e.runId === result.runId).map(e => e.type), [
    "step.started", "tool.requested", "tool.ended", "step.ended", "step.started", "step.ended",
  ]);
  await engine.run("saved");
} finally {
  await engine.close();
}
await unlink(note);

const controller = new AbortController();
const second = await AgentEngine.open({
  binary, cwd,
  confirmTool: () => {
    controller.abort();
    return true;
  },
});
try {
  assert.equal((await second.run("previous")).text, "saved");
  const result = await second.run("write", { signal: controller.signal });
  assert.equal(result.error, "cancelled");
  await assert.rejects(access(note), { code: "ENOENT" });
  assert.equal((await second.run("continued")).text, "continued");
} finally {
  await second.close();
}
