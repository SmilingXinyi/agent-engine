# Agent Engine CLI

[English](./README.md) · [项目首页](../README_cn.md)

在终端里为每个项目配置模型和工具，并随时继续上次对话。CLI 支持 macOS 和 Linux 的 amd64、arm64 架构。

## 安装

```sh
curl -fsSL https://github.com/SmilingXinyi/agent-engine/releases/latest/download/install.sh | sh
```

安装脚本从最新稳定版下载对应架构的归档，验证 `SHA256SUMS` 后安装到 `~/.local/bin`。自定义路径时，把管道右侧改为 `sh -s -- --install-dir "$HOME/bin"`。也可以下载 `agent-engine-cli_<版本>_<系统>_<架构>.tar.gz`，校验后解压运行其中的 `agent-engine`。 [GitHub Releases](https://github.com/SmilingXinyi/agent-engine/releases)

稳定版需提供 `install.sh`。从源码使用当前分支时，在仓库根目录用 Go 1.26.10 或更新版本构建，再用 `/tmp/agent-engine` 执行下文的命令。

```sh
go build -o /tmp/agent-engine ./cli/cmd/agent-engine
```

## 开始对话

```sh
export PATH="$HOME/.local/bin:$PATH"
cd /path/to/project

agent-engine init
export AGENT_LLM_MODEL='your-model'
export AGENT_LLM_BASE_URL='https://your-provider.example/v1'
# 接口需要认证时设置 AGENT_LLM_API_KEY

agent-engine chat
```

`init` 在已有目录创建字段完整的工作区与工具 YAML 模板，以及 MCP JSON 模板，并保留原有文件。想按项目生成配置，在 `chat` 前运行 `agent-engine configure`。它会用已配置的模型分析选定的项目资料，预览配置差异和待补充信息，经确认后写入。已有 MCP 服务器配置会保留。将 `.agents/state/` 加入项目的版本控制忽略规则。

在交互终端新建 `.agents/tools.yaml` 时，`init` 会按类别列出内置工具，并预选 Workspace 默认启用项。输入工具编号切换，多项用空格分隔，空行回车保存。非交互初始化使用 Workspace 默认值。

## 在对话中配置当前项目

`chat` 内置 [agent-engine-config](./skills/agent-engine-config/SKILL.md)，已有项目无需重新初始化。可以直接提出需求，例如

- “把这个项目默认改成双循环，每轮最多 80 步。”
- “把项目里的 `docs/skills/review` 安装为当前工作区的 Skill。”
- “把 `https://docs.example.org/mcp` 添加为名叫 docs 的 MCP，保留已有服务。”（请换成可信的实际地址。）

模型按需读取指南，使用当前启用的工具并遵循会话审批设置。请勿在对话中粘贴密钥。输入 `/exit` 后在同一项目运行 `agent-engine chat` 加载更改。`/reset` 只清空上下文。重开时会自动启动或连接已启用的 MCP 服务，连接失败可能导致工作区无法打开。

## 命令与快捷键

| 命令 | 用途 |
| --- | --- |
| `agent-engine --version` | 显示 CLI 版本号 |
| `agent-engine help chat` | 查看子命令参数 |
| `agent-engine exec [--json] [目录]` | 从 stdin 读取一条完整提示词，输出文本或结构化结果。需审批的调用默认拒绝 |
| `agent-engine rpc [目录]` | 通过标准输入输出与宿主双向通信。[SDK 与 JSON-RPC 协议](../sdk/README.md) |
| `agent-engine chat [目录]` | 打开工作区并恢复上下文，等待新输入 |
| `agent-engine -c [目录]` | 回显历史消息和工具摘要，再继续对话。也可用 `chat -c` |
| `agent-engine chat --verbose [目录]` | 显示调用 ID、可用的退出码和工具结果预览 |

目录默认为当前目录。选项放在目录参数前。每轮会显示停止原因、模型与工具耗时、等待用户耗时及 token 用量。模型回复以完整消息显示。`[context]` 显示当前有效上下文的估算和窗口使用率，`/context` 显示分类占比。`[tokens]` 显示本轮除压缩外的供应商用量。发生压缩时，`[compression]` 单列调用次数、耗时和供应商用量。逐次记录见 `.agents/state/compression.ndjson`。

`[tool]` 分别估算每次调用和结果的 token 数，`/context` 单列工具定义与已加载 Skill 的估算值。压缩后基于保留的上下文重新计算。使用 `--verbose` 可在无历史时查看系统提示词。执行中按 Ctrl+C 取消后可直接发送下一条消息继续。最新一轮的[诊断记录](../workspace/README_cn.md#ndjson-与中断恢复)保存在 `.agents/state/turns/latest.ndjson`，包含明文认证头和原始请求、响应。

工具结果超出上下文窗口时，选 `1. Yes` 压缩并继续，选 `2. No` 停止并保留本轮，选 `3. Withdraw this turn` 撤回整轮。撤回后，后续请求和 `/history` 都不再包含本轮输入、回复和工具结果。审计日志仍保留，已执行的工具操作不会回滚。

| 对话命令 | 用途 |
| --- | --- |
| `/help` | 查看对话命令和按键 |
| `/context` | 查看当前上下文估算和分类占比 |
| `/history` | 查看最近一次重置后的完整消息 JSON |
| `/compress` | 立即压缩已保存的上下文，保留审计历史 |
| `/reset` | 经确认后开启新上下文，保留审计历史 |
| `/model [model-id]` | 选择后续对话使用的模型 |
| `/loop [single\|dual]` | 查看或更改下一轮使用的模式 |
| `/queue`、`/queue resume` | 查看队列、恢复暂停的队列 |
| `/steer retry` | 逐条重发未交付的引导 |
| `/exit` | 关闭会话，释放 MCP 连接和工作区锁 |

交互终端在等待主模型回复时显示 `Thinking`，执行工具时显示 `Working`。`Thinking` 覆盖整个模型请求，包含网络等待和生成正文的时间。收到完整回复后，如果模型返回了推理文本或摘要，CLI 会在正文或工具调用前显示一个 `[thinking]` 块。`-c` 回放时也会显示已保存的推理块。

输入框的彩色边框会适应终端宽度，空闲、等待审批、等待回答和执行失败时分别显示 Ready、Awaiting approval、Awaiting answer 和 Error。单循环执行时状态栏只读，双循环执行时可以继续输入。管道输入输出使用纯文本。

默认使用单循环。在 `.agents/workspace.yaml` 设置 `loopMode: dual`，或在会话中输入 `/loop dual`。交互终端中，双循环运行时按 Enter 引导当前轮，按 Tab 将消息加入队列。引导会在当前模型请求和工具批次完成后交给同一轮的下一次模型请求。当前轮正常结束后，队列按提交顺序逐轮执行。

`/model` 会列出工作区配置的模型和当前服务的兼容预设。输入编号或模型 ID 可选择，直接回车保留当前模型。也可用 `/model deepseek-v4-pro` 直接选择可用模型。选择从下一轮生效，沿用对话历史，有效期到 CLI 退出。双循环运行中输入 `/model` 会在本轮结束后打开选择列表。

取消、超时、报错或达到步数上限会暂停队列。`/steer retry` 在空闲时把最早一条未交付的引导作为新轮次发送，也可在双循环运行中重新引导当前轮。审批和 `ask_user` 期间保留草稿。待执行队列、未交付的引导和会话内的模式变更都随退出清除。

<details>
<summary>终端输入与快捷键</summary>

`ask_user` 列出选项时，输入对应编号即可选择。也可以直接输入其他答案或追问，例如“这两种方案有什么区别？”。只有列表内的编号会转换成对应选项，其他非空输入会作为文字发给模型。

| 按键 | 用途 |
| --- | --- |
| Enter | 提交整段输入 |
| Shift+Enter | 插入换行，终端需要能区分此组合键和 Enter |
| ↑ / ↓ | 跨行移动，在输入边界召回历史 |
| Ctrl+R | 搜索历史。第一次 Enter 取回，第二次提交 |
| Ctrl+C | 清空草稿。输入为空时退出。运行中取消当前轮，再按一次请求退出 |
| Ctrl+D | 空行时结束输入，其他位置按编辑器规则删除字符 |

交互编辑支持中文和多行粘贴。确认提示使用独立编辑器，回答不会进入输入历史。审批中的 Ctrl+C 中断当前执行。管道、文件重定向和 `TERM=dumb` 使用逐行输入。

</details>

## 项目配置

| 路径 | 内容 |
| --- | --- |
| `.agents/workspace.yaml` | 模型、API、重试、循环模式、运行限额和压缩 |
| `.agents/prompt.md` | 项目特定的系统指令 |
| `.agents/tools.yaml` | 显式启用的内置工具及其限额 |
| `.agents/mcp.json` | 通过 `mcpServers` 配置的 MCP 服务器 |
| `.agents/skills/<name>/SKILL.md` | 本地 Skill |
| `.agents/.subagents/<role>/` | 子代理角色配置 |
| `.agents/state/` | 会话历史、可选的压缩检查点和工作区锁 |

```yaml
# .agents/workspace.yaml
model: your-model
baseURL: https://your-provider.example/v1
apiType: chat_completions
```

- 字段可省略。`model` 依次回退到 `AGENT_MODEL` 和 `AGENT_LLM_MODEL`，`baseURL` 回退到 `AGENT_LLM_BASE_URL`。`apiType` 可设为默认的 `chat_completions` 或 `responses_api`。
- 凭据可通过 `apiKeyEnv` 指定环境变量名。省略该字段时依次读取 `AGENT_LLM_TOKEN` 和 `AGENT_LLM_API_KEY`。
- CLI 启动时从 Shell 的当前目录加载 `.env`，传入工作区目录参数时也一样。已有环境变量优先。`.env` 缺失时照常启动，文件无法读取或语法错误时会报错退出。
- `modelMaxRetries` 是暂时性模型请求失败后的追加尝试次数，设为 `0` 关闭重试。推理强度和供应商原生参数分别用 `reasoningEffort` 与 `providerOptions`。
- CLI 继承 Workspace 的运行默认值，单轮最多 200 次模型调用，默认不设单轮执行时限。可用 `turnTimeoutSeconds` 设置时限，或用 `disableCompression: true` 关闭默认启用的上下文压缩。 [Workspace 默认值](../workspace/README_cn.md#目录与配置)

系统上下文按顺序包含工作区说明、`prompt.md`、项目根目录的 `AGENTS.md` 和 Skill 元数据。启用子代理时再附加委派说明。修改后重新打开会话以加载配置。文件工具在项目根目录内操作，Shell 从项目根目录启动。Shell 默认单次 30 秒，有效时限受当前轮剩余时间约束。将 `builtinTools.ask_user.disabled` 设为 `false` 可启用交互式提问。 [Workspace 配置](../workspace/README_cn.md#目录与配置) · [内置工具](../ai-tools/README_cn.md) · [MCP 配置](../mcp-runtime/README_cn.md)

**升级配置。** 将 `workspace.json`、`tools.json` 及子代理配置转换成对应的 `.yaml` 文件。旧的 `systemPrompt` 文字移入 `prompt.md`。已有 NDJSON 历史和压缩检查点可继续读取。

## 审批与历史恢复

| 审批模式 | 行为 |
| --- | --- |
| `--approval writes`（默认） | 文件写入、打补丁、Shell 和 MCP 调用逐次确认 |
| `--approval all` | 免审批执行所有已启用工具 |
| `--approval auto` | Guardian 审核所有 Shell 和高风险操作，普通写入、补丁和 MCP 直接执行 |

**升级提醒** 旧版 `all` 逐次确认，新版 `all` 免审批。升级前请检查脚本。旧版 `auto` 的免审批行为已移到 `all`。风险等级缺失或无效也会触发 Guardian。审查不可用时回退到人工确认。

Shell 审批会分别显示模型提供的目标和待执行的完整命令，目标也会出现在结果行。输入 `y` 或 `yes` 批准。拒绝会作为工具结果反馈给模型。Shell 和 MCP 以 CLI 进程的权限运行。 [工具的执行范围](../workspace/README_cn.md#确认与资源边界)

同一工作区一次只能由一个进程打开。意外退出后，重开会保留已记录的结果，并标记未执行或结果未知的调用。若结果未知，请先核实外部操作的状态再重试。`/reset` 保留审计记录，文件和外部操作不会回滚。 [NDJSON 与中断恢复](../workspace/README_cn.md#ndjson-与中断恢复)

## 开发与嵌入

```sh
go test ./cli/... ./workspace/...
go test -race ./cli/... ./workspace/... ./ai-tools/...
sh cli/scripts/install_test.sh
```

嵌入 CLI 时，调用 `cli.Run(ctx, args, cliprot.Options{Input: input, Output: output, Signals: signals})`，其中 `cliprot` 是 `cli/protocol`。输入和输出必填，信号通道由调用方注册。`exec`、`rpc`、`chat`、`configure` 以及显示工具选择提示的 `init` 会接管并关闭输入。输出由调用方管理。需要直接管理会话时使用 Workspace Go API。 [Workspace Go API](../workspace/README_cn.md#go-api-与验证) · [全工作区测试](../README_cn.md#开发与发布)

## 发布流程

`cli/v*` 标签触发 macOS 和 Linux 上的竞态与冒烟测试，随后构建四种架构归档，发布二进制、`SHA256SUMS` 和安装脚本。公开 SDK 使用 `ai-sdk/v*` 标签。已有 CLI 标签可通过 Actions 手动发布，工作流检出指定标签进行构建。带 `-rc.1` 等后缀的版本发布为预发行版。 [发布工作流](../.github/workflows/cli-release.yml)

发布版显示标签去掉 `cli/` 后的版本号，例如 `cli/v1.2.3-rc.1` 对应 `v1.2.3-rc.1`。直接运行上面的 `go build` 命令会得到显示 `dev` 的二进制。

从仓库根目录复用打包脚本。

```sh
bash cli/scripts/package-release.sh darwin arm64 v1.2.3 /tmp/cli-release
```

<details>
<summary>推送标签与手动发布</summary>

将示例版本替换为本次要发布的版本。

```sh
git tag -a cli/v1.2.3 -m 'Release CLI v1.2.3'
git push origin refs/tags/cli/v1.2.3

# 为已存在的标签重新触发发布
gh workflow run cli-release.yml --ref main -f tag=cli/v1.2.3
```

归档只包含二进制。发布失败时可在 Actions 中重跑工作流，同名附件会被替换。

</details>
