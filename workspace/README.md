# Embedded Workspace

[中文](./README_cn.md) · [Standalone HTTP example](../examples/workspace-http/README.md) · [Local CLI projects](../cli/local/README.md)

Workspace runs one agent turn against explicit conversation state. The host supplies a provider, tools and policy. The runtime needs no project directory, environment settings or writable storage. Injected dependencies may have their own requirements.

Import `github.com/SmilingXinyi/agent-engine/workspace` and its `/protocol` package. Given an existing provider, prompt and state, a function returning the next state and error can use the following body.

~~~go
runtime, err := workspace.New(protocol.Options{
    Config: protocol.Config{Model: "demo"},
    Provider: provider,
})
if err != nil {
    return state, err
}
result, err := runtime.Execute(ctx, protocol.Request{State: state, Prompt: prompt})
return result.State, err
~~~

## Ownership and recovery

- Parse trusted JSON settings with `protocol.DecodeJSON(data, &config)`. The model is required. Defaults are single loop, 200 steps, 64 rounds and a 32,768-token window with a 75% compression threshold. Disabling compression retains recent rounds. Use a fresh Steering handle per dual turn.
- Read `result.Run.StopReason` and `result.Run.LastResponse.Message.Text()`. A step limit can stop a turn without a Go error. Persist only State for continuation. Run contains transient records and can include sensitive tool output.
- A zero State starts or resets a conversation. JSON state includes working messages, tool results and summaries. The runtime applies the configured system prompt on each turn. For manual compression, `runtime.Compress(ctx, state)` returns the next state, report and error.
- Check returned state even on cancellation. Interrupted batches get paired error results for unexecuted or unknown calls. Withdrawal restores the input state. No tool is replayed or rolled back automatically.
- Inject existing loop tools and ConfirmTool. Missing approval policy denies calls. ConfirmToolResultCompression governs oversized tool output separately. Use Hooks and ModelHooks for audit events. OnToolStart precedes approval. Wrap executors for durable pre-dispatch logging.
- The host releases resources, isolates tenants, serializes updates per session and handles crash recovery. Concurrent reuse requires concurrency-safe injected dependencies. Keep state private and do not trust client-supplied history.

## Migration

Replace directory-based Open with New and pass the previous State to Execute. Record history through hooks, reset with an empty State and close resources in the host. For existing local projects, import `cli/local` and `cli/local/protocol` for Open, Init, Configure and LoadMCPConfig. CLI commands, RPC and the local file formats are unchanged.

Use local source with go.work pending release. From the repository root run `sh examples/workspace-http/run.sh test` and `go test -race ./workspace/... ./cli/...`.
