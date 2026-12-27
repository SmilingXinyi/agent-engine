# Workspace 可嵌入运行时

[English](./README.md) · [独立 HTTP 示例](../examples/workspace-http/README.md) · [CLI 本地项目](../cli/local/README_cn.md)

Workspace 通过 Agent 和现有工具循环执行一轮请求。宿主提供模型、工具和上轮 State，保存返回的 State。构造和执行核心无需项目目录、环境变量、文件锁或本地存储。注入的依赖自行决定是否访问文件或网络。

## 调用

导入 `github.com/SmilingXinyi/agent-engine/workspace` 和其 `/protocol` 子包。以下函数体假设宿主提供 ctx、provider、state 和 prompt，返回更新后的状态及错误。

~~~go
var config protocol.Config
if err := protocol.DecodeJSON([]byte(`{"model":"demo","maxSteps":10}`), &config); err != nil {
    return state, err
}
runtime, err := workspace.New(protocol.Options{Config: config, Provider: provider})
if err != nil {
    return state, err
}
result, err := runtime.Execute(ctx, protocol.Request{Prompt: prompt, State: state})
return result.State, err
~~~

- `Config` 也可直接构造。模型名必填。默认单循环、最多 200 步、64 轮历史。默认压缩窗口 32768 token，触发比例 75%。设置 `disableCompression` 后仅保留近期轮次。双循环可为每轮传入独立的 `Steering`。
- 通过 `result.Run.LastResponse.Message.Text()` 读取回答，并检查 `result.Run.StopReason`。达到步数限制时可能没有 Go 错误。Run 是当轮执行记录，可能包含完整消息和工具输出，避免长期保留或整包返回给客户端。
- 空 State 表示新会话或重置。State 可用 JSON 保存，包含有效消息、摘要和工具结果，不重复保存配置的系统提示。它可能含敏感信息，应按租户隔离并限制访问。手动压缩调用 `runtime.Compress(ctx, state)`，返回新 State、压缩报告和错误。
- 即使请求取消，也要检查返回的 State。未完成的工具批次会补齐错误结果，区分尚未执行与结果未知。运行时不自动重放工具。撤回返回原始 State，无法撤销外部副作用。
- 宿主传入现有 `ai-tool-loop/protocol.Tool` 列表和 `ConfirmTool`。未配置策略时默认拒绝工具。超大工具结果需要单独的 `ConfirmToolResultCompression`。使用 `Hooks` 和 `ModelHooks` 记录执行和模型事件。OnToolStart 发生在审批之前，需要记录实际开始执行时可像 CLI 那样包装执行函数。
- 运行时不持有会话。宿主管理 Provider、MCP 和工具资源的释放，负责同一会话的互斥或版本检查。跨会话并发复用要求所有注入依赖均支持并发。完整审计与崩溃恢复由宿主实现，持久化失败时应阻止后续副作用。

## 从旧接口迁移

| 原用法 | 现在的用法 |
| --- | --- |
| `workspace.Open(ctx, dir, options)` | 嵌入时改用 `workspace.New(options)`。需要本地目录时使用 `cli/local.Open` 和 `cli/local/protocol` |
| `Execute(ctx, prompt)` 或 `ExecuteTurn` | `Execute(ctx, protocol.Request{Prompt: prompt, State: state})` |
| `History`、`Reset`、`Close` | 宿主记录事件、清空 State、释放注入资源 |
| `Init`、`Configure`、`LoadMCPConfig` | 使用 `cli/local` 中对应的函数 |

原有 CLI 命令、RPC 协议和本地数据格式保持兼容。当前使用本地 go.work 接入，尚未发布独立模块版本。运行 `go test -race ./workspace/... ./cli/...` 检查核心与本地适配。
