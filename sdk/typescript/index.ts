import { spawn, type ChildProcessByStdio } from "node:child_process";
import { createInterface } from "node:readline";
import type { Readable, Writable } from "node:stream";

export interface ToolStatus {
  id: string;
  name: string;
  status: "requested" | "completed" | "failed" | "denied";
}

export interface TurnResult {
  runId: string;
  stopReason: "natural" | "max_steps" | "withdrawn" | "error";
  text: string;
  tools: ToolStatus[];
  usage: { inputTokens: number; outputTokens: number; totalTokens: number };
  context?: { total: number; contextWindow?: number; windowPercent?: number; categories: Record<string, number> };
  error?: string;
}

export interface TurnEvent {
  requestId: number;
  runId: string;
  step: number;
  type: "step.started" | "step.ended" | "tool.requested" | "tool.ended";
  tool?: ToolStatus;
}

export interface ToolRequest {
  requestId: number;
  runId: string;
  step: number;
  id: string;
  name: string;
  arguments: Record<string, unknown>;
}

export interface Question {
  requestId: number;
  question: string;
  choices: string[] | null;
}

export interface EngineOptions {
  cwd: string;
  binary?: string;
  env?: Record<string, string>;
  onEvent?: (event: TurnEvent) => void;
  confirmTool?: (tool: ToolRequest) => boolean | Promise<boolean>;
  askUser?: (question: Question) => string | Promise<string>;
}

export class RPCError extends Error {
  constructor(public readonly code: number, message: string) {
    super(message);
    this.name = "RPCError";
  }
}

interface Pending {
  resolve: (value: unknown) => void;
  reject: (error: Error) => void;
}

/** One CLI child holds the workspace lock until close(). */
export class AgentEngine {
  private readonly child: ChildProcessByStdio<Writable, Readable, null>;
  private readonly exited: Promise<void>;
  private readonly pending = new Map<number, Pending>();
  private sequence = 0;
  private active?: number;
  private closed = false;

  private constructor(private readonly options: EngineOptions) {
    this.child = spawn(options.binary ?? "agent-engine", ["rpc", "--", options.cwd], {
      stdio: ["pipe", "pipe", "inherit"],
      env: { ...process.env, ...options.env },
    });
    this.exited = new Promise((resolve) => {
      this.child.once("close", () => {
        this.stop(new Error("Agent Engine disconnected. The turn outcome may be unknown."));
        resolve();
      });
    });
    this.child.on("error", (error) => this.stop(error));
    this.child.stdin.on("error", (error) => this.stop(error));
    const lines = createInterface({ input: this.child.stdout, crlfDelay: Infinity });
    lines.on("error", (error) => this.stop(error));
    lines.on("line", (line) => {
      this.receive(line).catch((error) => this.stop(error));
    });
  }

  static async open(options: EngineOptions): Promise<AgentEngine> {
    const engine = new AgentEngine(options);
    try {
      const hello = await engine.request<{ protocolVersion: number }>("initialize", {
        protocolVersion: 1,
        confirmTool: !!options.confirmTool,
        askUser: !!options.askUser,
      });
      if (hello.protocolVersion !== 1) throw new Error("Unsupported RPC version");
      return engine;
    } catch (error) {
      await engine.close();
      throw error;
    }
  }

  async run(prompt: string, options: { model?: string; signal?: AbortSignal } = {}): Promise<TurnResult> {
    if (this.active !== undefined) throw new Error("A turn is already running");
    options.signal?.throwIfAborted();
    const abort = () => { void this.cancel().catch((error) => this.stop(error)); };
    options.signal?.addEventListener("abort", abort, { once: true });
    try {
      const id = ++this.sequence;
      this.active = id;
      return await this.request<TurnResult>("turn/run", { prompt, model: options.model }, id);
    } finally {
      this.active = undefined;
      options.signal?.removeEventListener("abort", abort);
    }
  }

  async cancel(): Promise<boolean> {
    if (this.active === undefined) return false;
    const reply = await this.request<{ accepted: boolean }>("turn/cancel", { requestId: this.active });
    return reply.accepted;
  }

  async close(): Promise<void> {
    this.stop(new Error("Agent Engine closed"));
    const timer = setTimeout(() => this.child.kill("SIGKILL"), 5000);
    try {
      await this.exited;
    } finally {
      clearTimeout(timer);
    }
  }

  private stop(error: Error): void {
    if (this.closed) return;
    this.closed = true;
    this.child.stdin.end();
    for (const pending of this.pending.values()) pending.reject(error);
    this.pending.clear();
  }

  private send(record: object): void {
    if (this.closed) throw new Error("Agent Engine is closed");
    const line = JSON.stringify({ jsonrpc: "2.0", ...record });
    if (Buffer.byteLength(line) > 8 * 1024 * 1024) throw new Error("RPC message exceeds 8 MiB");
    this.child.stdin.write(line + "\n");
  }

  private request<T>(method: string, params: object, id = ++this.sequence): Promise<T> {
    return new Promise<T>((resolve, reject) => {
      this.send({ method, params, id });
      this.pending.set(id, { resolve: (value) => resolve(value as T), reject });
    });
  }

  private async receive(line: string): Promise<void> {
    if (this.closed) return;
    const message = JSON.parse(line);
    if (message.jsonrpc !== "2.0") throw new Error("Invalid RPC response");
    const { method, params, id } = message;
    if (!method) {
      const pending = this.pending.get(id);
      if (!pending) throw new Error("Unexpected RPC response ID");
      this.pending.delete(id);
      if (message.error) {
        pending.reject(new RPCError(message.error.code, message.error.message));
      } else {
        pending.resolve(message.result);
      }
      return;
    }
    if (params.requestId !== this.active) return;
    if (method === "turn/event") {
      await this.options.onEvent?.(params);
      return;
    }
    let result;
    if (method === "tool/confirm") {
      result = { approved: (await this.options.confirmTool?.(params)) === true };
    } else if (method === "user/ask") {
      result = { answer: await this.options.askUser?.(params) };
    } else {
      if (id !== undefined) this.send({ id, error: { code: -32601, message: "Unknown method" } });
      return;
    }
    // The turn may have been cancelled while the user was deciding.
    if (!this.closed && params.requestId === this.active) this.send({ id, result });
  }
}
