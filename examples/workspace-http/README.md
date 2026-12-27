# Workspace HTTP 示例

这个独立 Go 模块演示由宿主保管 State。运行脚本创建临时 go.work，只引入当前示例、workspace、agent、ai-tool-loop、compression 和 ai-sdk 的本地源码。无需 CLI、配置目录、密钥或外部模型。使用仓库要求的 Go 1.26.10 或更新版本。

在仓库根目录运行

~~~sh
sh examples/workspace-http/run.sh test
sh examples/workspace-http/run.sh
~~~

在另一个终端发送三条请求

~~~sh
curl -sS http://127.0.0.1:8080/chat -d '{"session":"a","prompt":"blue"}'
curl -sS http://127.0.0.1:8080/chat -d '{"session":"b","prompt":"color?"}'
curl -sS http://127.0.0.1:8080/chat -d '{"session":"a","prompt":"color?"}'
~~~

回显 Provider 按顺序返回 `blue`、`color?`、`blue → color?`。每次请求都会新建运行时。服务只保存返回的 State，关闭自动压缩并限制历史为最近四轮。同一会话正在执行时返回 HTTP 409。Ctrl+C 停止进程后，内存中的状态释放。

示例仅监听本机，最多保存 128 个会话，请求体限制为 4096 字节。会话名没有认证能力。实际部署应绑定已认证的用户和会话，设置过期与容量策略，并在多个进程间使用版本检查或会话锁。由服务端选择可信的 Provider、工具和审批策略。不要让请求方提交任意配置或历史。

[运行时契约与迁移指南](../../workspace/README_cn.md)
