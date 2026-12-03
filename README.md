# agent-feishu-hub

**在飞书里发条消息，就能指挥你电脑上的 AI Agent 干活。**

不用在手机上折腾远程桌面：在飞书**私聊、群里 `@Bot`、云文档或多维表格评论区 `@Bot`**，你电脑上的 Coding Agent 就会在后台接手查资料、改代码、跑测试，并按你的意图把结果回发到私聊、原群话题或文档评论区。

### 用起来什么体验？

- **三个入口随手喊**：支持飞书私聊直接派活、群聊 `@Bot` 答疑、云文档/多维表格划词评论 `@Bot`（自动带上表格记录和评论坐标，不用手动复制上下文）。
- **多任务并行，能随时追问和喊停**：同时丢几个不同需求不会互相卡死，新任务各自独立在后台跑；想追加要求可以直接引用回复之前的结果，想中止直接说一声“停下”就行。
- **不刷屏、只认你本人**：默认只放行你自己的飞书账号；只做进度提示或完成后按合适渠道汇报，不会把执行过程中的废话截断刷屏。
- **凭据留在本地、可扩展接入任意 Agent**：飞书密钥只保存在本机 `0600` 文件里，不进对话上下文；架构上与具体 Agent 解耦（**目前内置实现仅支持 Antigravity 桌面版与 CLI**，其他 Agent 可参考现有 Antigravity 实现自行扩展适配器），也支持“云端接消息 + 本机干活”。

---

## 快速开始

> **适用范围说明**：本仓库支持扩展接入任意 Agent，但**目前开箱内置支持的仅有 Antigravity（桌面版 `agy_desktop` 与 CLI `agy`）**；如需接入 Claude Code、Codex 等其他 Agent，请参考 [agy.go](internal/driver/agy.go) / [agy_desktop.go](internal/driver/agy_desktop.go) 与 [driver.go](internal/driver/driver.go#L32-L37) 自行实现适配器（见下文 [如何扩展新的 Agent Adapter](#如何扩展新的-agent-adapter)）。
>
> 开始前请先准备一个飞书自建应用（开启「长连接」接收事件，开启所需消息/云文档权限），备好应用的 `App ID` 和 `App Secret`。

### 方式一：一句话让 Agent 帮你装好（推荐，Antigravity 桌面版）

先把仓库克隆到本地并打开：

```bash
git clone https://github.com/denmushi/agent-feishu-hub.git
cd agent-feishu-hub
```

直接发给 Agent 这一句（将按内置 [setup-agy-desktop](.agents/skills/setup-agy-desktop/SKILL.md) 自动完成本机准备，并引导你通过 [setup-secrets.sh](scripts/setup-secrets.sh) 无回显录入凭据，全程不在聊天框要密钥）：

```text
请读取并执行 .agents/skills/setup-agy-desktop/SKILL.md，帮我完成本机配置和验收。
```

> 希望飞书发起的任务直接读写你的某个代码目录时，在后面加一句：`创建 Project 时把 <你的代码目录绝对路径> 作为附加目录加进去。`
>
> **如果要接其他 Agent**：可以先让你的 Agent 参考 [agy.go](internal/driver/agy.go) 与 [agy_desktop.go](internal/driver/agy_desktop.go) 实现新的 `driver.Driver`，再套用相同的 `secrets.env` 与启动配置流程。

---

### 方式二：自己手动安装与启动

<details>
<summary>展开查看命令行手动配置步骤（编译 → 录凭据 → 校验 → 启动）</summary>

```bash
cd agent-feishu-hub
go build -o ./bin/agent-feishu-hub ./cmd/agent-feishu-hub

# 1. 无回显录入本地 0600 凭据文件（App ID / App Secret / Owner Open ID）
./scripts/setup-secrets.sh
# （可选）如使用任务调度工作区（保存台账与长输出），初始化一个专属目录：
./bin/agent-feishu-hub init-desk --dir ~/feishu-desk

# 2. 复制示例配置，并在配置中启用 env_file: ./secrets.env（YAML 里不放明文密钥）
mkdir -p ~/.config/agent-feishu-hub
cp config.standalone.example.yaml ~/.config/agent-feishu-hub/config.yaml
chmod 600 ~/.config/agent-feishu-hub/config.yaml

# 3. 检查本机环境与飞书凭据
./bin/agent-feishu-hub check -c ~/.config/agent-feishu-hub/config.yaml
./bin/agent-feishu-hub verify -c ~/.config/agent-feishu-hub/config.yaml

# 4. 启动服务
./bin/agent-feishu-hub up -c ~/.config/agent-feishu-hub/config.yaml
```

> `deploy/` 目录也提供了开机自启与容器模板：[launchd](deploy/launchd/com.agent-feishu-hub.standalone.plist.example)（macOS）、[systemd](deploy/systemd/agent-feishu-hub.service.example)（Linux）、[Dockerfile](deploy/Dockerfile) 与 [Antigravity Sidecar](deploy/antigravity-sidecar/sidecar.json.example)。

</details>

---

## 日常在飞书怎么控制它？

直接像聊天一样发指令即可；另外内置了几条快捷命令：

- `/agents`：查看当前各本地 / 远端 Agent 是否在线
- `/reset [agent_id]`：重置总控会话（比如上下文太长想换个干净会话时，已有后台任务记录会自动恢复）
- `/trace FS-xxxxxx`：查某条请求当前的执行状态和回信摘要
- `/help`：查看全部指令和配置的前缀路由

> 想叫停某个正在跑的任务，不用背命令，直接在飞书说“停下刚才那个任务”就行。

---

## 目前支持哪些 Agent 和部署方式？

### 1. 已支持的 Agent（Driver）

| Driver 名称 | 状态 | 适配目标 | 示例配置 | 说明 |
| :--- | :---: | :--- | :--- | :--- |
| **`agy`** | 已内置 | Antigravity CLI | [config.standalone.example.yaml](config.standalone.example.yaml) | 通过命令行异步调度与恢复会话 |
| **`agy_desktop`** | 已内置 | Antigravity 桌面版 | [config.desktop.example.yaml](config.desktop.example.yaml) | 托管 `[飞书管理者]` 并编排独立 Worker 会话（见 [feishu-hub-ops](internal/desk/templates/.agents/skills/feishu-hub-ops/SKILL.md)） |
| **其他 Agent** | 可扩展 | Claude Code、Codex、OpenCode 等 | — | 在 [driver.go](internal/driver/driver.go#L32-L37) 注册一个新驱动即可 |

### 2. 三种部署模式

| 模式 | 命令 | 示例配置 | 适用场景 |
| :--- | :--- | :--- | :--- |
| **`standalone`** | `agent-feishu-hub up -c config.yaml` | [config.standalone.example.yaml](config.standalone.example.yaml) / [config.desktop.example.yaml](config.desktop.example.yaml) | 所有东西跑在同一台电脑上，开箱即用 |
| **`hub`** | `agent-feishu-hub hub -c hub.yaml` | [config.hub.example.yaml](config.hub.example.yaml) | 跑在云服务器或常驻机上，统一收发飞书事件 |
| **`agent`** | `agent-feishu-hub agent -c agent.yaml` | [config.agent.example.yaml](config.agent.example.yaml) | 跑在你本地干活的电脑上，连向云端 `hub` 并经安全隧道回信 |

> 同一个飞书 `App ID` 同一时刻只允许一个长连接接收端在线；`hub + agent` 模式下飞书 `App Secret` 无需下发到本地工作机。

---

## 核心架构：Hub 异步投递 + 任务编排 + 原子发信工具

1. **Hub 只做入口身份拦截、验真与纯异步投递（不下载附件、不强行自动回飞书）**：
   - Hub 入口层严格校验发送者属于 `allowed_senders`（默认仅放行 `owner_open_id` 本人），拒绝一切非授权触发；
   - Hub 不拉取文件二进制，也不代读文档正文/表格行，而是通过官方 API 回读核验后，把完整坐标和本地 `lark-cli` 读取提示结构化透传给目标 Agent；
   - 私聊、群 `@Bot`、云文档/多维表格评论统一异步投递（默认进入固定的管理者会话，例如 `[飞书管理者]`）：不阻塞等待结果、不丢弃并发消息、**不自动截断输出回发飞书**。
2. **专属工作区 `feishu-desk` + 独立顶级 Worker 会话（角色隔离）**：
   - 运行 `./bin/agent-feishu-hub init-desk --dir ~/feishu-desk` 可生成独立调度工作区（与业务代码总目录隔离，避免外部目录规则相互屏蔽）；
   - 管理者遵循 `prompts/manager-dispatch.md` 维护 `state/workers.json`，结合任务状态与上下文自主决策：**直接答复 / 复用已有 Worker / 创建新的独立顶级 Worker 会话 / 转发停止指令**；
   - 每个 Worker 作为独立顶级会话运行，只读取 `prompts/worker-protocol.md`（上下文里与管理者规则彻底隔离），随时可点开人工插话接管，完成或受阻时通过 `agentapi send-message` 回报管理者。
3. **原子化 Bot 发信工具（单机与云端部署统一调用，能力全部开放给 Agent）**：
   - 工程层不自动发回复、不自动加表情；收到回执、使用普通文本还是 Markdown 卡片（`--card`）、发送文件附件（`send-file`）、写入飞书云文档或给消息/文档评论点表情（`react`），全部由 Agent 自主调用本地命令决定：
     - `agent-feishu-hub send-user`（Bot 私聊 `owner|sender|ou_xxx`，支持 `--card --title`）
     - `agent-feishu-hub reply-message`（回复原消息 / `--in-thread` 群话题，支持 `--card --title`）
     - `agent-feishu-hub send-chat`（发到指定群，支持 `--card --title`）
     - `agent-feishu-hub reply-comment`（以 Bot 身份回文档评论）
     - `agent-feishu-hub send-file`（上传并发送本地文件附件，最大 20MB）
     - `agent-feishu-hub react`（给 IM 消息或云文档/多维表格评论加表情）
   - 本机进程通过回环 `local_api`（默认 `127.0.0.1:18790` + 随机 Bearer Token）受理上述工具请求；`agent` 模式下自动通过已有 WebSocket 隧道转发到中心 Hub 发出，`App Secret` 无需下发到本地工作机。
   - 携带 `--trace` / `--worker` 发送的消息会自动记录进 SQLite `message_links`，后续用户在飞书里引用回复该消息时，Hub 会自动附带 `quoted_trace_id` 与 `quoted_worker_id` 线索。

---

## 如何扩展新的 Agent Adapter

只需在 `internal/driver/` 下新建一个文件（例如 `claude.go` 或 `codex.go`）：
1. 定义适配器私有配置结构体，用 `driver.DecodeOptions(ctx.Config.Options, &opts)` 解析；
2. 实现 [driver.Driver](internal/driver/driver.go#L32-L37) 接口（`Name()`、`Capabilities()`、`Run(...)`、`Check(...)`）；
3. 在 `init()` 中调用 `driver.Register("claude", buildClaudeDriver)`。

无需改动 `config`、`executor`、`hub` 或 `cmd/agent-feishu-hub`。

---

## 兼容性说明

- 仅当选用内置 `agy_desktop` 适配器时，会通过本机 `127.0.0.1` 回环调用 Antigravity 桌面版 `agentapi` 与 `ConversationService` RPC（不涉密）；随 Antigravity 桌面版更新，内部 RPC 接口可能调整，届时需同步适配。

---

## License

本项目采用 [MIT License](LICENSE) 开源。
