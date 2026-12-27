# Local CLI workspace

Terminal-independent project runtime for a single local user on macOS and Linux. Workspace assembles Agent, built-in tools, skills and MCP, and owns durable conversation history. It does not parse commands or read terminal input.

The [CLI module](../README.md) owns command dispatch, inline editing, approval prompts and output. Its session opens a workspace, calls Execute/History/Reset, and closes it on exit.

## Project configuration

For existing projects, convert `workspace.json` and `tools.json` to the corresponding `.yaml` files. Apply the same change to subagent configuration files. Keep state files in their existing formats.

~~~text
.agents/
  workspace.yaml
  prompt.md
  tools.yaml
  mcp.json
  skills/<name>/SKILL.md
  state/
    history.ndjson
    compression.ndjson
    turns/latest.ndjson
    workspace.lock
~~~

Initialization lists every field in `workspace.yaml` and `tools.yaml` with its default or an empty value when unset. Workspace still accepts sparse YAML files.

~~~yaml
model: your-model
baseURL: https://your-provider.example/v1
apiType: chat_completions
apiKeyEnv: PROJECT_API_KEY
~~~

Model fallback is `AGENT_MODEL`, then `AGENT_LLM_MODEL`. The base URL falls back to `AGENT_LLM_BASE_URL`. API type defaults to `chat_completions` and also accepts `responses_api`. When `apiKeyEnv` is omitted, Workspace checks `AGENT_LLM_TOKEN` then `AGENT_LLM_API_KEY`. Authentication is optional. Load any `.env` file before opening the workspace.

Select `deepseek-flash` or `deepseek-v4-pro` through `model` to use the built-in DeepSeek preset. The preset fills an unset endpoint with `https://api.deepseek.com` and supplies a 1,000,000-token context window when `compression` is unset or null. Set `maxOutputTokens` to request a particular output budget. The DeepSeek preset validates explicit values up to 384,000 tokens and leaves the request unset when the field is omitted. Services without a matching preset use the workspace configuration. [Built-in model presets](./model-presets.yaml)

For agtcloud, set `model` to `deepseek-flash` and `baseURL` to `https://agtcloud.cn/v1`. The preset uses Chat Completions with a context budget of 1,000,000 tokens. No service output maximum is assumed. Set `compression.contextWindow` to adjust the budget.

Set `modelMaxRetries` to the number of additional attempts for a transient model request failure. The default is two, and zero disables retries. Set `reasoningEffort` for providers that accept reasoning effort or use `providerOptions` for provider-specific fields.

`loopMode` defaults to `single`. Choose `dual` to support steering within a turn. The CLI owns its session queue. [CLI commands](../README.md#commands-and-shortcuts)

Each turn defaults to at most 200 model calls. Override this with `maxSteps`. Set a positive `turnTimeoutSeconds` for a per-turn execution time limit. Omit it or set it to zero to use any deadline supplied by the caller.

Workspace can summarize older history when the estimated context reaches 75% of its context window (32,768 tokens by default for models without a preset), or when history exceeds `maxHistoryRounds` (64 assistant replies with their tool results by default). The default retains four to eight recent rounds and the current user request. Tool results are passed in full by default. If the remaining request exceeds the context window and a text result can be reduced, Workspace asks for approval before making a separate model call to summarize that result. Without approval it stops the turn and keeps the original result in the journal.

Choosing `No` stops the run and keeps the turn in the conversation. Choosing `Withdraw this turn` records `withdrawn` as the stop reason in `run_ended` and removes all messages from that run from the conversation, including after reopening. The audit log, previous checkpoint and completed tool actions remain intact.

An explicit `compression` object replaces the Workspace preset. Set `disableCompression: true` to disable history summarization and the tool-result overflow prompt. Workspace then sends the recent history up to `maxHistoryRounds`. [Compression configuration](../../compression/README_cn.md)

System context includes, in order, the workspace description, the verbatim contents of `.agents/prompt.md`, root `AGENTS.md` and skill metadata. Skill bodies are fetched through `get_skill`. Hosts can supply additional skills in `OpenOptions.BuiltinSkills`. Names must be unique across both sources. The CLI supplies `agent-engine-config`. Nothing is inherited from other projects. Configuration, prompt, project instructions and skills are fixed snapshots until reopening. Missing MCP or local skills are treated as empty. Malformed files fail startup. Workspace and tools configuration files are required.

`prompt.md` is optional: missing or empty files add no custom prompt; other read errors fail startup. Initialization creates an empty file without overwriting existing contents. Move any legacy `systemPrompt` value into `.agents/prompt.md` during migration.

`tools.yaml` uses the field names from the [built-in configuration](../../ai-tools/README_cn.md). Only listed, enabled tools are available. Initialization explicitly lists file tools and Shell. File root and initial Shell directory must match the project root; empty settings or `"."` bind to that root. Disabled tools do not validate dependencies.

Set `shell.timeoutSeconds` in `tools.yaml` to control individual Shell calls. The default is 30 seconds. An earlier deadline inherited from the caller or the turn takes precedence. Set `builtinTools.ask_user.disabled` to `false` to let the model ask a question in an interactive CLI terminal.

`mcp.json` uses the `mcpServers` mapping and field names from the [MCP configuration](../../mcp-runtime/README_cn.md). Enabled stdio servers default to the project directory. Relative `dir` values and relative commands containing a path separator resolve against the project root. Bare commands use PATH. Arguments are interpreted by the subprocess in its working directory. Startup failure closes resources already created.

The default `ApprovalWrites` policy automatically permits only local `read_file`, `list_directory` and `get_skill`. Writes, patches, Shell and every MCP tool require the caller’s approval callback. **Migration warning** `ApprovalAll` formerly prompted for every tool. It now skips approval for all enabled tools, taking over the old behavior of `ApprovalAuto`.

`ApprovalAuto` adds a required `risk_level` to each model-facing call and removes it before execution. A leading underscore is added as needed to avoid collisions. Use `low` for reads, `medium` for reversible edits, and `high` for deletions, system service changes or other hard-to-reverse effects. Shell, high risk, invalid or missing labels, and common destructive verbs in tool names or action selectors trigger Guardian. Other calls including ordinary MCP operations run directly. Labels and verb matching can miss destructive actions. Enable only trusted tools.

Guardian makes a separate tool-free request to the workspace model with the current turn’s user instructions, applied steering and proposed action. It requires explicit authority for destructive effects. Review responses stay out of the conversation and reported usage is recorded separately as `guardian`. Review errors, malformed verdicts or a 30-second review timeout fall back to manual confirmation. Turn cancellation stops execution. The model must support JSON Schema output. Denial becomes a tool error for the model. A missing confirmation callback denies protected calls.

File tools enforce their root boundary. Workspace also prevents built-in `write_file` and `apply_patch` from modifying `.agents/state/`, including through symbolic links, under every approval mode. Reads, directory listing and ordinary project configuration edits remain available. Shell and MCP retain the process's permissions and environment. The file protection assumes stable directories and does not isolate hard links, mount aliases or external writers with equal permissions.

## Subagents

Each immediate directory under `.agents/.subagents/` exposes one `subagent_<directory>` tool after reopening the workspace. Role names accept up to 55 lowercase ASCII letters, digits, underscores, and hyphens. For example, create `.agents/.subagents/repo_research/` with these files:

| File | Example |
| --- | --- |
| `workspace.yaml` | `{"description":"Research repository behavior and cite file paths and lines"}` |
| `prompt.md` | `Find the entry point, trace its callers, and cite the evidence.` |
| `tools.yaml` | `{"builtinTools":{"read_file":{},"list_directory":{}}}` |

The optional `model` field defaults to the workspace model. The subagent uses its own prompt plus the root `AGENTS.md`. Select at least one enabled local read-only tool from the parent workspace. Each delegation starts with fresh history and runs synchronously. A turn can delegate twice across all roles, with up to six model calls and 60 seconds per delegation. Child calls inherit the approval mode. The parent history keeps the delegation request, bounded result, and child run ID and usage metadata.

## Durable NDJSON history

`.agents/state/history.ndjson` is the source of the full execution history. Every newline-terminated JSON event has `version`, increasing `sequence`, `time`, `type`, optional `run_id` and `data`. Types are `run_started`, `user_message`, `model_message`, `model_usage`, `tool_started`, `tool_result`, `run_ended` and `context_reset`. SDK messages, raw tool arguments and large JSON extension numbers are preserved.

New model messages include the model, request ID, estimated context size, finish reason and available token usage in `data.model_usage`. Guardian reviews use `model_usage` events in the main journal. `run_ended.error` records the execution failure, with provider errors recorded by classification and available HTTP status. Older messages and summary events remain readable.

With compression enabled, each summary call, including retries, writes a `model_usage` event to `.agents/state/compression.ndjson`. The journals have independent sequence numbers and share `run_id`. The compression log records `conversation_summary` or `tool_result_summary` in `data.model_usage.purpose`. Tool summaries also include `data.tool_call_id`. Output budgets, finish reasons and response text remain available even when the provider omits token usage. Conversation replay skips these diagnostics. The Go API's `Result.Usage` includes compression usage.

With empty history, including after `/reset`, `run_started.data.system_prompt` records the system prompt. Replay builds the current prompt afresh. The context estimate includes `model_usage.tool_definition_tokens_estimate`. Each `tool_result.data.tool_usage` estimates the call part including its arguments and the original result message before compression. Keep these estimates separate from billed provider usage.

Only the latest turn is traced in `.agents/state/turns/latest.ndjson`. Its opening `context` holds the system prompt, effective history (possibly compacted) and user input. Once written, it atomically replaces the previous file. Steering, calls and tool results follow through `run_ended`, including cancellation, failure and withdrawal. Reset leaves this file in place. Replay ignores it and failures go to `Warn`.

Match `request`, `http_attempt` and `response` by `request_id`. SDK records include provider options, raw results and parsed messages. The OpenAI adapter captures each HTTP attempt including retries, method, URL, request and response headers and bodies, status and errors. Bodies reflect what the HTTP client read within existing response limits. Interrupted reads may be partial. Non-UTF-8 responses use `response_body_base64`. Other injected providers supply only SDK-visible data.

**Keep the trace private.** This file uses mode `0600` and contains unredacted Authorization headers, cookies, prompts and tool output.

Cancelled or timed-out turns set `run_ended.data.cancelled`. Follow-ups and reopened sessions retain committed inputs, tool results, any partial assistant text returned by the provider and the compacted context used in the last main request. Incomplete calls are never executed. Explicit withdrawal still removes the turn from conversation history.

User input is synced before model calls; model responses before dispatch; tool starts after approval and before execution; results immediately after return. Each event appends only new data. Write or sync failure prevents further calls until reopening. The replay journal omits model configuration and authentication headers. User/model text and tool output are stored as supplied.

Replay truncates an uncommitted final fragment without a newline and reports the repair. Corrupt interior records, unknown versions or invalid ordering fail without overwriting history. When compression is enabled, `.agents/state/context-checkpoint.json` saves the summary, recent context and journal position after a completed run. Later requests, including after reopening, use the checkpoint and newer messages. The journal remains available for `/history` and recovery. If the checkpoint is invalid, restore it or use `/reset` to start a fresh conversation.

Interrupted batches are completed with error results: calls without an execution-start record are marked unexecuted; started calls without a recorded result are marked unknown and require verification before retrying. Completed results are retained. Recovery never replays tools or calls the model. Cancellation, model limits and execution errors also leave a valid paired history. External effects and history are not one transaction; there is no exactly-once guarantee or rollback on reset.

One OS file lock permits one process per workspace. Different projects can run separately; locks release on process exit, and the lock file remains. State files/directories reject symlinks. Do not edit or replace active state files; this does not defend against an external writer with the same local permissions. New directories use `0700`, files `0600`.

## Go API and tests

The `cli/local` package exposes `Init`, `Open`, `Execute`, `ExecuteTurn`, `History`, `Reset` and `Close`. Import public configuration and event types from `cli/local/protocol`. `Execute` uses the configured loop mode and returns the tool-loop result. `OpenOptions` accepts a Provider, approval policy/callback, loop hooks and warning callback, with no terminal dependency. An injected Provider remains caller-owned; missing approval callbacks deny protected calls.

For programmatic steering, allocate a `new(loopprot.Steering)` for each turn and pass it to `ExecuteTurn(ctx, prompt, workspaceprot.TurnOptions{Mode: workspaceprot.LoopDual, Steering: steering})`. Call `Submit(text)` concurrently with execution and read `Unapplied()` after it ends. Delivered steering is recorded as `user_message` events under the same run ID after any outstanding tool results.

History returns owned snapshots; while executing, a tool batch may still be pending. Concurrent Execute/Reset calls fail as busy. Idempotent, concurrency-safe Close cancels and waits for execution, then releases MCP, history and the lock. Do not synchronously call Close from execution hooks, since it waits for that execution.

~~~bash
go test ./cli/local/...
go test -race ./cli/local/... ./ai-tools/...
go test ./agent/... ./agent-skill/... ./ai-sdk/... ./ai-tool-loop/... ./ai-tools/... ./mcp-runtime/... ./cli/local/...
~~~

Tests use fake Providers, temporary directories, controlled stdio MCP processes and process crashes, with no live model or external MCP server. Shell tests explicitly skip when `sh` is missing; symlink tests skip if unsupported. See [中文说明](./README_cn.md) for detailed configuration and examples.
