# agent-feishu-hub

面向个人助理与多任务并发场景的 **纯异步飞书 Agent 路由底座 + Antigravity 桌面版调度工作台**：单二进制、内嵌 SQLite，采用**可插拔 Adapter 注册表架构**，原生支持 **Antigravity 桌面版（`agy_desktop`）** 与 **Antigravity CLI（`agy`）**，覆盖 **飞书私聊、群聊 `@Bot`、云文档/多维表格评论 `@Bot`** 三大入口。

同时支持**本机单机一体部署（`standalone`）**与**中心/云端分发（`hub` + `agent`）**。

## 核心架构：Hub 异步投递 + 管理者调度 + 独立 Worker + 原子发信工具

1. **Hub 只做入口身份拦截、验真与纯异步投递（不下载附件、不强行自动回飞书）**：
   - Hub 入口层严格校验发送者属于 `allowed_senders`（默认仅放行 `owner_open_id` 本人），拒绝一切非授权触发；
   - Hub 不拉取文件二进制，也不代读文档正文/表格行，而是把完整坐标和本地 `lark-cli` 提示结构化透传给本地 Agent；
   - 私聊、群 `@Bot`、文档评论统一异步投递给固定的 **`[飞书管理者]`** 会话（不阻塞等待结果、不丢弃并发消息、**不自动截断输出回发飞书**）。
2. **专属工作区 `feishu-desk` + 独立顶级 Worker 会话**：
   - 运行 `./bin/agent-feishu-hub init-desk --dir ~/feishu-desk` 生成独立工作区（建议独立于其他代码总目录之外，避免规则相互屏蔽）；
   - 管理者遵循 `prompts/manager-dispatch.md` 维护 `state/workers.json`，结合任务状态与上下文自主决定：**直接答复 / 复用已有 Worker / 创建新的独立顶级 Worker 会话 / 发送停止信号**；
   - 每个 Worker 作为 Antigravity 桌面版左侧栏独立顶级会话运行，随时可点开人工插话接管，完成或受阻时通过 `agentapi send-message` 回报管理者。
3. **原子化 Bot 发信工具（单机与云端部署统一调用）**：
   - 是否回飞书、回复到私聊还是原群话题/文档评论/仅点赞确认，全部由 Agent 根据语义与 Rule 自主调用本地命令决定：
     - `agent-feishu-hub send-user`（Bot 私聊 `owner|sender|ou_xxx`）
     - `agent-feishu-hub reply-message`（回复原消息 / `--in-thread` 群话题）
     - `agent-feishu-hub send-chat`（发到指定群）
     - `agent-feishu-hub reply-comment`（以 Bot 身份回文档评论）
     - `agent-feishu-hub react`（仅加表情确认）
   - 本机进程通过回环 `local_api`（默认 `127.0.0.1:18790` + 随机 Bearer Token）受理上述工具请求；`agent` 模式下自动通过已有 WebSocket 隧道转发到中心 Hub 发出，AppSecret 无需下发到本地工作机。
   - 携带 `--trace` / `--worker` 发送的消息会自动记录进 SQLite `message_links`，后续用户在飞书里引用回复该消息时，Hub 会自动附带 `quoted_trace_id` 与 `quoted_worker_id` 线索。

---

## 一键交给 Agent 完成本机部署（推荐）

仓库内置安装 Skill：[.agents/skills/setup-agy-desktop/SKILL.md](.agents/skills/setup-agy-desktop/SKILL.md)。
让任意 Antigravity Agent 读取并按该 Skill 执行，即可在本机交互式完成编译、`~/feishu-desk` 初始化、桌面版独立 Project 指引、`~/.config/agent-feishu-hub/desktop.yaml` 生成、Sidecar 注册及全链路验收。

---

## 手工快速开始（本机 Antigravity 桌面版 `agy_desktop`）

```bash
cd <repo>
go build -o ./bin/agent-feishu-hub ./cmd/agent-feishu-hub

# 1. 初始化飞书专属工作区与 0600 凭据文件（不覆写已有内容）
./bin/agent-feishu-hub init-desk --dir ~/feishu-desk
./bin/agent-feishu-hub init-secrets --file ~/.config/agent-feishu-hub/secrets.env
# 也可运行终端无回显交互录入脚本:
./scripts/setup-secrets.sh

# 2. 在桌面版创建独立 feishu-desk Project（第 1 目录 ~/feishu-desk；如需操作本地代码，可按需 Add Folder 挂载代码目录）
#    从 ~/.gemini/config/projects/<uuid>.json 读取对应 project_id

# 3. 准备配置文件（在 desktop.yaml 中启用 env_file: ./secrets.env，YAML 本身零密钥）
mkdir -p ~/.config/agent-feishu-hub
cp config.desktop.example.yaml ~/.config/agent-feishu-hub/desktop.yaml
chmod 600 ~/.config/agent-feishu-hub/desktop.yaml

# 4. 校验配置与飞书凭据（配置了 env_file 后无需再手工传环境变量）
./bin/agent-feishu-hub check -c ~/.config/agent-feishu-hub/desktop.yaml
./bin/agent-feishu-hub verify -c ~/.config/agent-feishu-hub/desktop.yaml

# 5. 参考 deploy/antigravity-sidecar/ 注册为桌面版 Sidecar 并启用即可
```

---

## 本地 / 云端分发切换

| 模式 | 命令 | 适用场景 |
| :--- | :--- | :--- |
| **`standalone`** | `agent-feishu-hub up -c desktop.yaml` | 单机一体运行（飞书长连接 + 本地 `local_api` + 桌面版 Sidecar） |
| **`hub`** | `agent-feishu-hub hub -c hub.yaml` | 部署在常驻机或云端，集中收发飞书事件并开放 `/agent/ws` 隧道 |
| **`agent`** | `agent-feishu-hub agent -c agent.yaml` | 部署在本地桌面版机器，连向中心 Hub 并暴露本机 `local_api` 经隧道发信 |

> 飞书同一 `App ID` 同一时刻只允许一个长连接接收器在线。

---

## 内置控制指令（在飞书直接发送给 Bot）

- `/agents`：查看所有本地/远端 Agent 在线状态
- `/reset [agent_id]`：重置管理者会话绑定（下次来信新建 `[飞书管理者]` 并自动从 `state/workers.json` 与 `ConversationService/ListConversations` 恢复现存 Worker 上下文）
- `/trace FS-xxxxxx`：查询单条请求状态、管理者会话 ID、投递耗时与最近回信摘要
- `/help`：列出控制指令与路由前缀

> 需要停止某个运行中的任务时，直接发送自然语言（如“停下刚刚那个排查”），由管理者定位对应 Worker 会话并转发停止指令。

---

## 如何扩展新的 Agent Adapter

只需在 `internal/driver/` 下新建一个文件（例如 `claude.go`）：
1. 定义适配器私有配置结构体，用 `driver.DecodeOptions(ctx.Config.Options, &opts)` 解析；
2. 实现 `driver.Driver` 接口（`Name()`、`Capabilities()`、`Run(...)`、`Check(...)`）；
3. 在 `init()` 中调用 `driver.Register("claude", buildClaudeDriver)`。

无需改动 `config`、`executor`、`hub` 或 `cmd/agent-feishu-hub`。

---

## 兼容性说明

- `agy_desktop` 适配器与 [feishu-hub-ops](internal/desk/templates/.agents/skills/feishu-hub-ops/SKILL.md) 通过本机 `127.0.0.1` 回环调用 Antigravity 桌面版 `agentapi` 与 `ConversationService` RPC，不涉密；随 Antigravity 桌面版更新，内部 RPC 协议可能存在调整，届时需同步适配。

---

## License

本项目采用 [MIT License](LICENSE) 开源。
