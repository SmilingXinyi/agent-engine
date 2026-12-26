# 在其他项目中调用 Agent Engine

TypeScript 和 Python 客户端都启动本地 `agent-engine rpc` 子进程，通过标准输入输出交换消息。无需打开端口。仅需运行一次任务的脚本可以使用 `exec`。这两种入口都使用与 `chat` 相同的项目配置、工具和持久化历史。

## 构建与安装

在仓库根目录执行。CLI 支持 macOS 和 Linux。SDK 的运行环境分别为 Node.js 20+（ESM）和 Python 3.10+。按需构建其中一种 SDK 即可。

```sh
mkdir -p dist
go build -o dist/agent-engine ./cli/cmd/agent-engine
export PATH="$PWD/dist:$PATH"

# TypeScript
npm ci --prefix sdk/typescript
(cd sdk/typescript && npm pack --pack-destination ../../dist)

# Python
python3 -m pip wheel --no-deps --wheel-dir dist ./sdk/python
```

在调用方项目中安装本地包。SDK 不包含 CLI，部署时将对应平台的二进制加入 PATH，或用构造参数 `binary` 指定绝对路径。

```sh
npm install /path/to/agent-engine/dist/agent-engine-sdk-0.1.0.tgz
python3 -m pip install /path/to/agent-engine/dist/agent_engine_sdk-0.1.0-py3-none-any.whl
```

首次使用需初始化已有项目目录。配置模型及启用的工具，参阅 [CLI 手册](../cli/README_cn.md)。`cwd` 作为工作区目录传给 CLI，子进程继承宿主的当前目录和环境。CLI 从宿主当前目录加载 `.env`，已有变量优先。客户端可用 `env` 覆盖子进程环境。

```sh
agent-engine init /path/to/project
export AGENT_LLM_MODEL='your-model'
export AGENT_LLM_BASE_URL='https://your-provider.example/v1'
# 按需设置 AGENT_LLM_API_KEY
```

只打开可信的工作区。打开时会启动已启用的 MCP 服务。每个目录同时只允许一个客户端或 CLI 会话，已有对话会自动恢复。一次只运行一轮，关闭后释放锁和 MCP 连接。重新打开会加载更新的配置。独立任务需要分别使用独立工作区。

## 单次任务

```sh
printf '%s' '概述项目的主要模块' | agent-engine exec --json /path/to/project
```

输入直到 EOF，支持多行和以斜杠开头的提示词，限 8 MiB UTF-8。默认输出最终文本。`--json` 输出一条与 SDK 相同的结果。自然结束返回 0，达到步数上限、撤回、运行失败或清理失败返回非零。参数或启动错误在 stderr 报告，可能没有结果。此命令无法交互，需要审批的工具调用会被拒绝。

## TypeScript

```ts
import { AgentEngine } from "@agent-engine/sdk";

const engine = await AgentEngine.open({
  cwd: "/path/to/project",
  onEvent: (event) => console.log(event.type, event.step),
  confirmTool: (tool) => tool.name === "write_file" && tool.arguments.path === "report.md",
});

try {
  const result = await engine.run("分析项目并把结论写入 report.md");
  console.log(result.stopReason, result.tools, result.text, result.usage);
  console.log((await engine.run("把刚才的结论总结为一句话")).text);
} finally {
  await engine.close();
}
```

示例授权覆盖 `report.md`。可以省略 `confirmTool` 拒绝所有需要确认的操作。回调可返回 Promise。可传 `askUser` 回答问题。通过 `engine.run(prompt, {model, signal})` 选择工作区可用模型及传入 AbortSignal，也可调用 `await engine.cancel()`。等待原始 `run` 完成后再发起下一轮。

## Python

```python
from agent_engine import AgentEngine

with AgentEngine(
    cwd="/path/to/project",
    on_event=lambda event: print(event["type"], event["step"]),
    ask_user=lambda request: input(request["question"] + " "),
) as engine:
    result = engine.run("查看仓库并总结主要模块")
    print(result.stop_reason, result.tools, result.text, result.usage)
```

可传 `confirm_tool` 返回布尔值，以及 `run(prompt, model="...")`。Python 回调同步运行，应及时返回。可从回调或另一线程调用 `engine.cancel()`，返回值表示是否发送了取消请求。阻塞中的用户回调仍需自行退出。

## JSON-RPC v1

其他语言直接启动 `agent-engine rpc -- /path/to/project`。保持 stdin 打开，持续读取 stdout。每条消息为单行 UTF-8 JSON，LF 分隔，输入每条最多 8 MiB。仅支持单条 JSON-RPC 2.0 请求，使用唯一字符串或整数 ID。服务端以同一 ID 返回 `result` 或 `error`。通知没有 ID。关闭 stdin 或发送终止信号会取消当前轮并关闭工作区。

先发送握手。只有能处理相应回调时才声明 `confirmTool` 或 `askUser`。返回协议版本、CLI 版本、默认模型和可用模型列表。

```json
{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":1,"confirmTool":true,"askUser":true}}
```

成功后提交提示词。`model` 可选。取消时另发请求，`accepted` 只说明是否匹配当前轮。

```jsonl
{"jsonrpc":"2.0","id":2,"method":"turn/run","params":{"prompt":"概述主要模块"}}
{"jsonrpc":"2.0","id":3,"method":"turn/cancel","params":{"requestId":2}}
```

| 引擎发出的消息 | 宿主处理 |
| --- | --- |
| `turn/event` | 通知包含 `requestId`、`runId`、`step`、`type`，工具事件另有 `tool`。类型包括 `step.started`、`tool.requested`、`tool.ended` 和 `step.ended`。请求工具时尚未审批。当前进度以步骤和工具为单位。 |
| `tool/confirm` | 检查 `params.name` 和 `params.arguments`，用引擎给出的顶层 ID 回复 `{"approved":true}` 或 `{"approved":false,"reason":"…"}`。不要用工具调用 ID 回复。 |
| `user/ask` | 根据 `question` 及可能为空的 `choices` 回复 `{"answer":"…"}`。此回调还用于询问是否压缩过大的工具结果。 |

例如，拒绝 ID 为 `host-1` 的审批请求时发送以下消息。

```json
{"jsonrpc":"2.0","id":"host-1","result":{"approved":false,"reason":"需要人工审核"}}
```

审批沿用 Workspace 默认策略。缺少审批回调时拒绝需确认的工具，缺少回答回调时提问会失败。可在 `.agents/workspace.yaml` 设置 `turnTimeoutSeconds` 限制整轮时长，包括等待回答的时间。运行中继续读取消息，避免管道阻塞。

`turn/run` 返回的 `context` 包含当前有效上下文的估算、窗口及分类。空闲时可以通过 `context/get`（可选 `model` 参数）单独查询。估算与供应商累计计费用量 `usage` 分开。

### 判断执行结果

只有原 `turn/run` 的响应代表本轮结束。例子如下。

```json
{"jsonrpc":"2.0","id":2,"result":{"runId":"run_example","stopReason":"natural","text":"项目包含三个模块。","usage":{"inputTokens":106,"outputTokens":10,"totalTokens":116},"tools":[]}}
```

- `stopReason` 为 `natural`、`max_steps`、`withdrawn` 或 `error`。检查 `tools` 中各调用的 `id`、`name`、`status`（`completed`、`denied`、`failed`）。模型可能在工具被拒绝后自然结束，业务结果由宿主核验。
- 执行失败仍可返回部分文本和工具记录。`result.error` 标明 `cancelled`、`timeout`、`model_*` 或 `execution_failed`。协议错误通过 SDK 的 `RPCError.code` 识别，如无效参数 `-32602`、握手状态错误 `-32000`、打开工作区失败 `-32001`、工作区忙 `-32002`。
- 断线时可能已有文件或外部操作生效，核实前避免自动重试。机器模式不更新原始请求追踪文件，已有文件仍保留。历史与工具结果仍写入 `.agents/state/`，不得提交或公开分享。

### 验证

从仓库根目录运行。集成测试构建真实 CLI，使用临时项目和本机模拟模型，覆盖两种语言的多轮调用、事件、审批、取消及重开。

```sh
npm ci --prefix sdk/typescript
npm run build --prefix sdk/typescript
python3 sdk/test.py
go test -race ./cli/... ./workspace/...
```
