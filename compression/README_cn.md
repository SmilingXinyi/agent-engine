# 对话上下文压缩

`compression` 可独立使用。直接嵌入 Agent 时通过 `Options.Compression` 启用。Workspace 默认启用压缩，可在 `.agents/workspace.yaml` 中设置 `compression` 来替换预设。

~~~yaml
maxHistoryRounds: 64
compression:
  contextWindow: 32768
  triggerPercent: 75
  toolResultTokens: 0
  keepRecentRounds: 4
  maxRecentRounds: 8
~~~

上面列出 Workspace 的通用默认值，通常无需写入项目配置。匹配内置模型预设且省略 `compression` 时，Workspace 使用该模型的窗口预算。可按模型容量调整 `contextWindow`，或者设成更小的本地预算。显式配置 `compression` 对象时，省略 `contextWindow` 或将其设为 0 会只按历史轮数触发摘要。可选的 `summaryModel` 默认使用会话模型，两者使用同一 provider。可用 `summaryProviderOptions` 为摘要指定 provider 参数。普通请求如显式设置 `store`，摘要请求使用相同值。[内置模型预设](../workspace/model-presets.yaml)

历史摘要、工具结果摘要及其重试均独立请求关闭 Thinking，不继承主会话的推理强度。`summaryProviderOptions` 中的 `thinking`、`enable_thinking` 和 `chat_template_kwargs.enable_thinking` 会强制设为关闭。未指定摘要模型和开关时，会沿用主请求的开关类型，并将值设为关闭。未识别到开关时，Qwen 默认使用 `chat_template_kwargs.enable_thinking: false`，GPT 系列按模型选择推理参数，其他模型默认使用 `thinking: {type: disabled}`。上游需要支持相应开关。可通过 `.agents/state/compression.ndjson` 查看每次调用实际返回的用量。

- 超过轮数上限或达到 token 占用阈值时，模型将旧轮次压成带标记的摘要。摘要包含用户目标、已做决策、关键事实和数据、未完成事项及重要约定。摘要请求使用严格 JSON Schema，供应商拒绝该格式时改用 Prompt 约束重试。解析时兼容文本字段中的字符串数组，并按行保留其中的内容。模型可根据相关性在配置范围内建议保留的连续近期轮数。运行时会保留系统和开发者消息、当前用户请求和最新的工具调用批次。轮次以 assistant 回复及其工具结果为单位，连续的工具执行步骤可以各占一轮。
- 工具文本默认完整保留。处理旧历史后，如果估算的下一次请求仍超出 `contextWindow`，压缩器优先对最大的可压缩工具文本请求确认。Workspace 通过 `OpenOptions.AskUser` 询问，嵌入方可以设置 `ConfirmToolResultCompression`。默认由供应商决定摘要输出上限，显式设置正数 `toolResultTokens` 可限制输出。原文大到无法装入独立请求时，确认提示会说明摘要仅基于节选。
- 压缩后的结果保留工具调用 ID、错误状态和非文本附件。`ToolArchives`、Tool Loop 的 `Result.Messages` 及 Workspace 的 NDJSON 日志保留原文。用户拒绝、缺少确认回调或模型摘要失败时，本轮返回错误，完整结果仍在日志中。
- 历史摘要返回 `length` 时，压缩器在上下文预算允许的情况下扩大输出预算，从同一位置重试一次。仍无法完成时使用历史摘录。工具摘要返回 `length` 且包含可用文本时，会标记摘要可能不完整并继续校验压缩效果。完整记录可在 Workspace 日志中查阅。
- `compression.Measure(messages, contextWindow)` 返回估算的消息 token 数和占用百分比。可通过 `Config.CountTokens` 注入模型对应的计数器，再调用 `Compressor.Measure`。计数范围是消息，工具定义和输出预留另计。估算中的媒体成本由固定值近似。
- 独立调用 `Compressor.Compact` 时可设置 `ForceSummary` 主动生成摘要。将 `KeepRecentRounds` 显式设为 0 可仅保留摘要和系统、开发者消息。`Result.ContextMessages` 可作为下一次调用的历史使用，持续折叠此前的摘要。

Workspace 保留完整的 NDJSON 日志。生成历史摘要或获准压缩工具结果后，如果运行正常结束，Workspace 会将模型可见上下文和日志位置保存到 `.agents/state/context-checkpoint.json`。此后的模型请求使用检查点和新增消息，重开后也从检查点继续。失败、取消或达到步数上限的运行会写入日志，但不会移动检查点。若当前请求或近期必保留的轮次已经很大，压缩后的占用率仍可能超过阈值。
