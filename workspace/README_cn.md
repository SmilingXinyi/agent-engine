# Workspace

面向 macOS、Linux 单机单用户的项目运行环境。负责组装 Agent、内置工具、Skill、MCP，以及持久化对话上下文；不解析命令、不读取终端输入。

[CLI 模块](../cli/README_cn.md) 负责命令入口、多行编辑、审批提示与输出展示。CLI 会话创建 workspace，通过 Execute/History/Reset 调用能力，退出时 Close 释放资源。

## 目录与配置

现有项目需将 `workspace.json`、`tools.json` 转换为对应的 `.yaml` 文件。子代理配置也使用 `.yaml`。已有会话状态可以继续读取。

~~~text
project/
  AGENTS.md
  .agents/
    workspace.yaml
    prompt.md
    tools.yaml
    mcp.json
    skills/<skill-name>/SKILL.md
    state/
      history.ndjson
      compression.ndjson
      turns/latest.ndjson
      workspace.lock
~~~

初始化时，`workspace.yaml` 和 `tools.yaml` 会列出全部字段，填入默认值或留空。运行时仍支持省略字段。

~~~yaml
model: your-model
baseURL: https://your-provider.example/v1
apiType: chat_completions
apiKeyEnv: PROJECT_API_KEY
~~~

- 未指定 `model` 时按 `AGENT_MODEL`、`AGENT_LLM_MODEL` 顺序取值；`baseURL` 回退至 `AGENT_LLM_BASE_URL`。
- `apiType` 支持 `chat_completions`（默认）和 `responses_api`。
- 将 `model` 设为 `deepseek-flash` 或 `deepseek-v4-pro` 即可选择 DeepSeek 预设。未设置服务地址时使用 `https://api.deepseek.com`。省略 `compression` 或设为 `null` 时，上下文预算为 1,000,000 token。可用 `maxOutputTokens` 显式设置每次请求的输出预算，预设上限为 384,000 token。自定义服务地址使用工作区的配置。[内置模型预设](./model-presets.yaml)
- 使用 agtcloud 的 `deepseek-flash` 时，将 `baseURL` 设为 `https://agtcloud.cn/v1`。该预设使用 Chat Completions，上下文预算为 1,000,000 token，输出上限交由服务决定。可通过 `compression.contextWindow` 按服务实际容量调整。
- `apiKeyEnv` 是环境变量名称，不是密钥。未指定时依次读取 `AGENT_LLM_TOKEN`、`AGENT_LLM_API_KEY`，允许无密钥。指定名称后不回退其他密钥。
- `modelMaxRetries` 控制暂时性模型请求失败后的追加尝试次数，默认 2 次，设为 0 关闭重试。
- `reasoningEffort` 设置模型支持的推理强度，`providerOptions` 可传供应商原生字段。
- `loopMode` 默认为 `single`。设为 `dual` 可为每轮接入同轮引导，CLI 负责管理待执行队列。 [CLI 对话命令](../cli/README_cn.md#命令与快捷键)
- 单轮默认最多调用模型 200 次，可用 `maxSteps` 覆盖。`turnTimeoutSeconds` 是单轮执行时限，单位为秒。省略或设为 0 时，Workspace 只遵守调用方提供的截止时间。
- 估算的上下文达到窗口预算的 75%，或历史超过 `maxHistoryRounds`（默认 64 组模型回复及其工具结果）时，Workspace 会摘要可压缩的旧内容。没有模型预设时，窗口默认 32,768 token。默认保留最近 4–8 组原始记录和当前用户请求。
- 工具结果默认原样发送。处理旧历史后，如果下一次请求仍超出上下文窗口，并且有可压缩的工具文本，Workspace 会先询问用户，再额外调用模型来摘要该结果。选择 `No` 或无法确认时终止并保留本轮。选择 `Withdraw this turn` 时，`run_ended` 记录 `stop_reason: withdrawn`，立即将本轮全部消息从对话中移除，重开后仍然生效。原始审计记录和上次检查点保持不变，工具操作不会回滚。
- 显式设置 `compression` 会整体覆盖 Workspace 的压缩预设。用 `disableCompression: true` 关闭历史摘要和工具结果超量确认，此时仅保留 `maxHistoryRounds` 指定的近期记录。[压缩配置](../compression/README_cn.md)
- CLI 从进程环境读取凭据，也可由调用方自行加载。
- 系统提示由基础 workspace 说明、`.agents/prompt.md` 原文、根目录 `AGENTS.md` 和 Skill 元数据目录组成。不向上或递归查找其他 `AGENTS.md`。Skill 正文通过 `get_skill` 按需读取。
- 宿主可通过 `OpenOptions.BuiltinSkills` 提供内置 Skill，与项目 Skill 共用目录，名称重复会导致打开失败。CLI 通过该选项提供 `agent-engine-config`。
- `prompt.md` 可选，缺失或为空时不追加自定义提示词，其他读取错误会导致打开失败。初始化创建空文件，不覆盖已有内容。迁移时把旧配置中的 `systemPrompt` 移到 `.agents/prompt.md`。
- 配置、指令与 skills 在打开时固定快照，修改后退出重开。缺失的 `mcp.json` 或 skills 目录视为空；存在但格式无效则打开失败。workspace 和内置工具配置文件必需。

`tools.yaml` 沿用 [ai-tools 的配置字段](../ai-tools/README_cn.md)。只有显式列出的、非禁用工具可见且可执行。初始化显式列出文件工具与 Shell；它们仍受确认策略控制。文件根目录和 Shell 初始目录强制绑定项目根目录；可省略或设为 `""` / `"."`，冲突配置报错。其他工具配额沿用 ai-tools 默认值。

在 `tools.yaml` 设置 `shell.timeoutSeconds` 可调整单次 Shell 时限，默认 30 秒。调用方或当前轮带有更早的截止时间时，以更早的为准。将 `builtinTools.ask_user.disabled` 设为 `false` 可让模型在交互终端向用户提问。

`mcp.json` 使用 `mcpServers` 映射。字段参见 [mcp-runtime 配置](../mcp-runtime/README_cn.md)。

~~~json
{
  "mcpServers": {
    "local": {
      "command": "./bin/my-mcp-server",
      "args": [],
      "env": {"PROJECT_MODE": "local"}
    }
  }
}
~~~

stdio 默认工作目录是项目根目录；相对 `dir` 和包含路径分隔符的相对 `command` 按项目根目录解析，裸命令名沿用 PATH。参数由子进程按自身工作目录解释。MCP 配置与内置工具配置分开解析；打开时显式连接启用的服务器，失败时关闭已连接资源。

## 子 Agent 配置

`init` 创建 `.agents/.subagents/`。每个一级子目录注册一个内部工具，角色名可用小写字母、数字、下划线和连字符，最长 55 个字符。目录不存在或为空时不注册。下面的目录注册 `subagent_repo_research`，配置修改在重开 Workspace 后生效。

| `.agents/.subagents/repo_research/` 中的文件 | 内容示例 |
| --- | --- |
| `workspace.yaml` | `{"description":"查证仓库中的实现并提供文件和行号"}` |
| `prompt.md` | `先定位入口和调用方，再总结发现。列出支持结论的文件和行号。` |
| `tools.yaml` | `{"builtinTools":{"read_file":{},"list_directory":{}}}` |

`workspace.yaml` 可选填 `model`，默认沿用父 Workspace 模型。`prompt.md` 可省略，子运行会读取项目根目录 `AGENTS.md` 中的规则。`tools.yaml` 从父 Workspace 已启用的 `read_file` 和 `list_directory` 中至少选一个，沿用它们的项目根目录和限制。

父模型根据职责说明委派，填写任务及必要背景。每次启动新的子运行，父轮同步等待。在所有角色间每轮最多委派两次，每次最多 6 次模型调用和 60 秒。默认审批模式直接允许只读委派。子工具调用沿用当前审批模式。委派参数和最终结果随父对话保存在历史中，工具结果元数据包含子运行 ID 和用量。子模型的中间消息留在本次运行中。

## 确认与资源边界

`ApprovalWrites` 是默认策略：内置 `read_file`、`list_directory` 和本地 `get_skill` 直接执行；写入、补丁、Shell、所有 MCP 调用逐次确认。即使 MCP 工具名字与未启用的内置读取工具相同，也需要确认。人工确认由调用方的 `ConfirmTool` 提供。缺少回调时拒绝需要人工确认的调用。

**升级提醒** 旧版 `ApprovalAll` 逐次确认，新版免审批执行所有已启用的工具。旧版 `ApprovalAuto` 的行为已移到 `ApprovalAll`。

`ApprovalAuto` 要求模型在每次工具调用前标注 `risk_level`。普通读取为 `low`，可恢复的写入、代码修改和补丁为 `medium`，删除资源、修改系统服务及难以撤销的操作为 `high`。执行前会移除该字段。与工具原有参数重名时，审批字段前加下划线。

- 所有 Shell 调用、高风险调用、缺失或无效的等级都交给 Guardian。工具名和 `action`、`operation`、`method` 中的常见删除或服务变更动词也会触发审查。其余调用直接执行，包括 MCP。模型和动词匹配都可能漏判，只启用可信工具。
- 每次审查使用当前工作区模型单独请求一次，提供本轮用户指令、已应用的追加指令和待执行操作，不提供工具。要求模型对删除和服务变更核实具体授权。审查回复不加入主对话，返回的用量以 `guardian` 单独记录。拒绝原因作为工具错误反馈给主模型。
- 模型需支持 JSON Schema 输出。审查失败、格式无效或 30 秒超时会回退到人工确认。整轮取消或超时会停止执行。

文件工具使用已有根目录限制。所有审批模式下，内置 `write_file` 和 `apply_patch` 均拒绝直接或通过符号链接修改 `.agents/state/`。读取、列表及普通项目配置文件的编辑仍可使用。MCP 和 Shell 继承服务进程的权限与环境，文件保护依赖目录位置稳定，外部同权限写入、硬链接和挂载点仍由调用方管理。

同一 workspace 通过操作系统文件锁限制为单进程打开，不同 workspace 可以分别运行；锁文件不删除，进程退出会释放锁。不要移动、替换或手工编辑正在使用的状态目录。状态目录及两个状态文件拒绝符号链接。该限制不防御具有相同本机权限的并发外部写入。

## NDJSON 与中断恢复

Workspace 默认将 MCP 图片保存到 `.agents/state/mcp-media/`。工具结果和历史保存图片引用，下一次模型调用会按 Provider 能力附上本步新图片。支持图片工具输出的 Provider 保留原调用关联，支持用户图片输入的 Provider 在工具回复批次后附图。旧图片保持为历史引用，关闭 Workspace 后文件仍保存在本地。清理这些文件前要考虑已有历史中的引用。

完整执行历史保存在 `.agents/state/history.ndjson`，每行一条 JSON 事件并以换行提交。例如：

~~~json
{"version":1,"sequence":1,"time":"2026-11-04T00:00:00Z","type":"run_started","run_id":"run_example","data":{}}
{"version":1,"sequence":2,"time":"2026-11-04T00:00:01Z","type":"user_message","run_id":"run_example","data":{"message":{"role":"user","parts":[{"type":"text","text":"你好"}]}}}
~~~

事件类型为 `run_started`、`user_message`、`model_message`、`model_usage`、`tool_started`、`tool_result`、`run_ended`、`context_reset`。消息直接复用 SDK 协议；工具参数的原始 JSON 和扩展数据的大整数不会经过 float64 转换。`run_ended.error` 记录具体执行错误，供应商错误记录分类和可用的 HTTP 状态码；用户消息、模型消息及工具输出会原样进入历史。

每条新写入的 `model_message` 在 `data.model_usage` 记录模型、请求 ID、上下文 token 估算和可用的结束原因。供应商提供用量时，`usage` 记录输入、输出、推理、总量及可用的缓存用量。Guardian 审核仍在主日志写入 `model_usage` 事件。

没有历史时（包括 `/reset` 后），`run_started.data.system_prompt` 记录完整系统提示词。重放时仍根据当前工作区生成提示词。`model_usage.tool_definition_tokens_estimate` 是上下文估算中工具定义所占的部分。`tool_result.data.tool_usage` 分别记录调用块（含参数）和压缩前结果消息的 token 估算。估算值不能累加到供应商的计费用量上。

独立日志 `.agents/state/turns/latest.ndjson` 只保留最新一轮。新一轮开始时，首行 `context` 写入系统提示词、当前有效历史（可能已压缩）和用户输入，再原子替换上一轮文件。后续按发生顺序追加用户引导、模型调用、工具执行和结果，直到 `run_ended`。取消、报错和撤回也会保留本轮记录。`/reset` 不删除文件。诊断日志不参与历史重放，写入失败通过 `Warn` 提示。

按 `request_id` 对应 `request`、`http_attempt` 和 `response`。SDK 记录含 `providerOptions`、原始结果及解析后的消息。内置 OpenAI 适配器为每次 HTTP 尝试（含重试）记录方法、URL、请求头、请求体、状态码、响应头、响应体及错误。正文按 HTTP 客户端实际读到的内容保存，受现有响应大小限制，中断时可能不完整。非 UTF-8 响应存为 `response_body_base64`。其他自定义 Provider 仅记录其 SDK 可见数据。

**注意**：文件以 `0600` 创建，`Authorization`、Cookie、提示词及工具输出均明文保留。不要提交或直接分享该文件。

启用压缩后，历史摘要和工具结果摘要的每次模型调用（包括重试）单独写入 `.agents/state/compression.ndjson`。两个日志各自编号，通过 `run_id` 关联。压缩日志中的 `data.model_usage.purpose` 分别为 `conversation_summary` 和 `tool_result_summary`，工具结果摘要另有 `data.tool_call_id`。即使供应商未报告用量，日志也保留输出预算、结束原因和响应正文等诊断信息。压缩日志不参与会话重放。旧主日志中的摘要事件仍可读取。Go 接口的 `Result.Usage` 继续包含压缩用量。

用户消息在请求模型前同步落盘，模型消息在分发工具前落盘。批准后，实际工具执行前记录 `tool_started`，返回结果后立即同步记录。每条事件只写增量，不重写全量历史；写入或同步失败立即阻止该实例后续调用，必须退出重开。新建目录权限 `0700`、配置及状态文件 `0600`，已有文件权限不改写。

重开按序号重放。无换行的末尾片段被提示并截断；中间损坏、未知版本、非法事件顺序会报错，保留原记录。启用压缩后，正常结束的运行将摘要、近期上下文和日志位置保存到 `.agents/state/context-checkpoint.json`。后续请求和重开后的请求从此处继续。完整日志仍可供 `/history` 和中断恢复使用。检查点无效时，请恢复检查点或用 `/reset` 开始新对话。

未完成运行通过追加错误工具结果修复调用配对：

- 未记录实际执行开始：明确标记“未执行”。
- 已记录开始但没有持久化结果：明确标记“结果未知”，提醒核实外部副作用。
- 已完成结果保持原样；不会自动重放任何工具，也不自动请求模型。

取消、最大步数结束和错误返回也会完成缺失的结果配对。取消或超时的轮次在 `run_ended.data.cancelled` 标记，保留已提交的输入、工具结果、模型返回的部分正文及已用于主请求的压缩上下文。下一轮或重开后可继续，未完成的模型工具调用不会执行。明确选择撤回仍从对话中移除整轮。历史与外部副作用不是同一事务，不提供恰好一次执行保证；`/reset` 也不会回滚文件或外部操作。

## Go API 与验证

`Execute` 使用工作区的初始模式。调用 `ExecuteTurn(ctx, prompt, workspaceprot.TurnOptions{Mode: workspaceprot.LoopDual, Steering: steering})` 可指定单轮模式和引导句柄。为每轮创建 `new(loopprot.Steering)`，由调用方在执行期间并发调用 `Submit(text)`，结束后通过 `Unapplied()` 获取剩余消息。已交付的引导以 `user_message` 跟随完整工具批次写入同一运行的日志。

~~~go
instance, err := workspace.Open(ctx, projectDirectory, workspaceprot.OpenOptions{
    ConfirmTool: approvalCallback,
    Warn: func(message string) { log.Print(message) },
})
if err != nil {
    return err
}
defer instance.Close()
result, err := instance.Execute(ctx, "检查项目")
~~~

`workspace` 导入 `github.com/SmilingXinyi/agent-engine/workspace`；`workspaceprot` 导入其 `/protocol`。可通过 `OpenOptions.Provider` 注入现有 SDK Provider，调用方仍需指定模型；注入 Provider 的资源归调用方管理。未提供确认回调时，所有需要确认的调用默认拒绝。

`History()` 返回独立消息快照，运行中可能暂含未配对的工具批次；`Reset(ctx)` 清空当前上下文。并发 Execute/Reset 返回忙错误；`Close()` 取消运行、等待结束、关闭 MCP、释放日志和锁，可重复或并发调用。不要在执行 hook 内同步调用 Close，因为它会等待当前执行结束。其他观察回调也应遵循现有 loop 的 context 与错误契约。

~~~bash
go test ./workspace/...
go test -race ./workspace/... ./ai-tools/...
go test ./agent/... ./agent-skill/... ./ai-sdk/... ./ai-tool-loop/... ./ai-tools/... ./mcp-runtime/... ./workspace/...
~~~

测试不依赖真实模型或外部 MCP 服务：使用假 Provider、临时目录、受控 stdio MCP 子进程及真实进程退出验证恢复、锁和资源释放。Shell 相关测试缺少 `sh` 时明确跳过；符号链接不可用时跳过对应边界测试。
