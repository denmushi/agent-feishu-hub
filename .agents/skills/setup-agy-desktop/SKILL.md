---
name: setup-agy-desktop
description: >-
  在本机端到端安装、配置并验收 agent-feishu-hub 与 Antigravity 桌面版承接飞书需求的完整工作流。
  采用「Agent 全自动准备零密钥配置 + 本地 0600 secrets.env 填密 + 一键验收」两段式流程，
  不在聊天框向用户索要密钥或抛出长串多题确认问卷。
---

# 本机 Antigravity 桌面版飞书工作台安装与配置指南

本 Skill 用于在**用户本机电脑**上部署 `agent-feishu-hub`（纯异步管理者 + 独立顶级 Worker 会话 + 本地原子 Bot 发信工具）并与 Antigravity 桌面版打通。以下以 `<repo>` 表示当前 `agent-feishu-hub` 仓库根目录。

## 核心红线（必须严格遵守）

1. **严禁在聊天框向用户索要 `FEISHU_APP_SECRET`、`HUB_NODE_TOKEN` 等任何密钥**。
2. **严禁把 `secrets.env` 中的真实密钥回显、复述或输出到对话与日志**。
3. **严禁一次性抛出冗长的多题确认问卷**（不要逐项反问要不要建 Project、要不要改 `config.json`、默认用哪个 `owner_open_id` 等；全部采用默认约定并做好备份后直接落盘，只在需要用户填 `secrets.env` 时暂停一次）。

## 默认约定（除非用户明确覆盖）

- **飞书专属工作区（`desk_dir`）**：`~/feishu-desk`（与业务代码目录分离，避免被外部根目录规则屏蔽）
- **Project 目录顺序**：第 1 个固定为 `~/feishu-desk`；仅当用户在指令中指定了附加代码目录时，再追加为第 2+ 个文件夹
- **运行形态**：`standalone`（仅当用户明确要求连中心 Hub 时切为 `agent`）
- **入口拦截**：`allowed_senders` 仅放行用户本人 `owner_open_id`
- **本地回环接口**：`127.0.0.1:18790`

---

## 阶段 A：Agent 全自动准备（一口气做完，不中断提问）

按以下顺序自动完成全部准备工作：

### A1. 确定仓库并编译二进制
```bash
REPO_DIR="$(pwd)"   # 如当前不在仓库目录，改为实际 agent-feishu-hub 仓库根目录
cd "$REPO_DIR" && go version
ls -la ~/.gemini/antigravity/bin/agentapi ~/.gemini/config/projects/
go build -o ./bin/agent-feishu-hub ./cmd/agent-feishu-hub
```
> 若提示缺少 `~/.gemini/antigravity/bin/agentapi`，才停下提示用户先启动并登录一次 Antigravity 桌面版。离线或需要锁定本地 Go 工具链时可加 `GOTOOLCHAIN=local`。

### A2. 初始化专属工作区 (`~/feishu-desk`)
```bash
"$REPO_DIR/bin/agent-feishu-hub" init-desk \
  --dir "$HOME/feishu-desk" \
  --bin "$REPO_DIR/bin/agent-feishu-hub"
```
> 若升级已有旧版本工作区模板，可追加 `--force`（会自动保留现有 `state/workers.json` 台账，并清理历史 `.agents/rules/` 残留文件）。

### A3. 静默探测本地 `owner_open_id`（只读，不发问）
若本机已安装并登录个人 `lark-cli`，可直接运行 `lark-cli auth status` 等只读命令尝试提取用户的 `ou_...`；提取不到也不要中断，留给 `secrets.env` 一并填写。

### A4. 生成 `0600` 本地凭据文件 (`~/.config/agent-feishu-hub/secrets.env`)
```bash
# 如探测到 owner_open_id 则传入 --owner "ou_..."；如文件已存在会自动保留已有密钥，不会覆盖
"$REPO_DIR/bin/agent-feishu-hub" init-secrets \
  --file "$HOME/.config/agent-feishu-hub/secrets.env" \
  --mode standalone \
  --owner "<若探测到ou_...填此，否则去掉--owner>"
```
记录其输出的 `missing_keys` 列表（仅字段名，绝不读取打印密钥值）。

### A5. 定位或创建 Antigravity `feishu-desk` 独立 Project
1. 扫描 `~/.gemini/config/projects/*.json`（跳过含 `"sidecar"` 字段的内部自动 Project），查找 `projectResources.resources` 第一项为 `file://<HOME>/feishu-desk` 的用户 Project，拿到 `"id"` 即 `project_id`。
2. 如尚无对应 Project，直接生成一个新的 `<uuid>.json`（确保第一项为 `file://<HOME>/feishu-desk`；若用户指令指定了附加代码目录，紧跟在第二项起追加；设置 `"permissionGrants": {"v2Migrated": true}` 与 `"isWorkspaceOnly": false`），记下该 `"id"`。
3. 提醒用户在重载桌面版后，于该 Project 设置中放行本机 `127.0.0.1` 回环访问或允许非沙箱终端调用 `agentapi` 与原子命令。

### A6. 生成「零密钥」的 `desktop.yaml` 与 `sidecar.json`
1. 写入 `~/.config/agent-feishu-hub/desktop.yaml`（目录 `0700`，文件 `0600`）——**所有凭据统一通过 `env_file` 与 `*_env` 引用，绝不在 YAML 中写明文密钥**：

```yaml
mode: standalone
data_dir: ~/.local/share/agent-feishu-hub/desktop
log_level: info
max_concurrent: 4
env_file: ./secrets.env

local_api:
  listen: "127.0.0.1:18790"

feishu:
  app_id_env: "FEISHU_APP_ID"
  app_secret_env: "FEISHU_APP_SECRET"
  owner_open_id_env: "FEISHU_OWNER_OPEN_ID"
  ack_reaction: true
  enable_group_mentions: true
  enable_document_comments: true

agents:
  agy-manager:
    transport: local
    driver: agy_desktop
    timeout: 1m
    resume_sessions: true
    options:
      project_id: "<A5 获取的 project_id>"
      model: "flash"
      manager_title: "[飞书管理者]"
      pin_manager: true

routes:
  - name: "云文档与多维表格评论"
    match:
      source_type: document_comment
    target: "agy-manager"

  - name: "群聊 @Bot"
    match:
      source_type: group_mention
    target: "agy-manager"

  - name: "私聊默认"
    match:
      source_type: private_chat
    target: "agy-manager"
```

> 若用户在指令中要求 `agent` 节点模式，则 `--mode agent` 生成 `secrets.env`（含 `HUB_NODE_TOKEN`），写 `~/.config/agent-feishu-hub/agent.yaml`（含 `env_file: ./secrets.env` 与 `remote_hub.token_env: HUB_NODE_TOKEN`）。

2. 写入 `~/.gemini/config/sidecars/agent-feishu-hub/sidecar.json`（权限 `0600`，**不含任何密钥**，由 `desktop.yaml` 的 `env_file` 加载）：
   - `"command"` 为 `"$REPO_DIR/bin/agent-feishu-hub"`
   - `"args"` 为 `["up", "-c", "<HOME>/.config/agent-feishu-hub/desktop.yaml"]`（或 `agent` 模式对应参数）
   - `"env"` 可直接为 `{}`（无需填密钥）
   - `"restart_policy": "always"`

### A7. 先备份再自动合并注册 Sidecar 到 `~/.gemini/config/config.json`
```bash
cp ~/.gemini/config/config.json "$HOME/.gemini/config/config.json.bak.$(date +%Y%m%d%H%M%S)"
```
仅向 JSON 顶层 `sidecars` 对象合并 `"agent-feishu-hub": {"enabled": true, "projectId": "<project_id>"}`，保留其余全部配置，并在汇报中给出备份文件路径。

---

## 阶段 B：仅在缺失凭据时暂停一次（二选一极简填写）

- 若 `A4` 检查发现 `missing_keys` **为空**，直接跳过本阶段进入阶段 C！
- 若 `missing_keys` **非空**，只输出简短的完成汇总与如下极简行动提示（**绝不发一堆问题**）：

  1. 请通过下面任意一种方式填写飞书凭据（仅落盘到本机 `0600` 文件，切勿粘贴进聊天窗口或桌面版行级评论）：
     - **方式 1（推荐，终端无回显交互脚本）**：在侧边栏 `+` 新开终端或外部终端执行 `"$REPO_DIR/scripts/setup-secrets.sh"`，按提示录入即可；
     - **方式 2（直接改文件）**：桌面版侧边栏点开文件链接仅为只读预览（蓝色 `+` 是评论功能，切勿在里面填密钥），请在外部编辑器（如 macOS 终端运行 `open -e ~/.config/agent-feishu-hub/secrets.env`）填写仍为占位符的项（例如 `FEISHU_APP_ID`、`FEISHU_APP_SECRET`、`FEISHU_OWNER_OPEN_ID`）后保存。
  2. 如果本次新建了 `feishu-desk` Project 或首次启用了 Sidecar，请重启/重载一次 Antigravity 桌面版（已自动写入 `config.json`，重启后会自动拉起，稍后阶段 C 会通过 `/healthz` 和日志核验）。
  3. 完成后回复「**填好了**」。

---

## 阶段 C：自动校验与端到端验收

用户回复「填好了」（或原本无需补密）后，连续完成以下命令校验（因为配置已声明 `env_file: ./secrets.env`，**全部无需手动拼环境变量**）：

1. **配置、凭据与驱动自检**：
   ```bash
   "$REPO_DIR/bin/agent-feishu-hub" check -c ~/.config/agent-feishu-hub/desktop.yaml
   "$REPO_DIR/bin/agent-feishu-hub" verify -c ~/.config/agent-feishu-hub/desktop.yaml
   ```
   （`bot_open_id` 会在服务端运行与 `verify` 时通过 `App ID + App Secret` 自动查询获取，无需人工填写或回写 `secrets.env`。）
2. **Sidecar 运行态与回环接口核验**：
   ```bash
   curl -sS http://127.0.0.1:18790/healthz
   ls -la ~/.config/agent-feishu-hub/runtime.json
   ```
3. **原子发信自测**：
   ```bash
   "$REPO_DIR/bin/agent-feishu-hub" send-user \
     --to owner \
     --text "[自检] agent-feishu-hub 本地回环工具链路已通"
   ```
4. **飞书实机验收提示**：请用户在飞书向 Bot 发一条私聊（或群/文档 `@Bot`），确认桌面版 `feishu-desk` 左侧栏出现唯一置顶的 `[飞书管理者]` 会话、无多余自动刷屏回复，并按规则触发/复用了独立 Worker 会话。

---

## 阶段 D：常见排障速查

1. **报错 `still a placeholder` / `app secret is required`**：`~/.config/agent-feishu-hub/secrets.env` 中对应字段仍未填或仍为 `REPLACE_WITH_*`；重新填文件或跑 `scripts/setup-secrets.sh` 即可。
2. **提示 `missing ANTIGRAVITY_LS_ADDRESS or ANTIGRAVITY_CSRF_TOKEN`**：未通过桌面版 Sidecar 拉起，请确认已重启桌面版且 `sidecars.agent-feishu-hub.enabled` 为 `true`。
3. **本机命令访问 `127.0.0.1:18790` 被终端沙箱拦截**：在 `feishu-desk` Project 设置中放行本机回环访问，或在非沙箱终端执行该命令。
4. **`[飞书管理者]` 需要换班或被误删**：在飞书发送 `/reset` 清空会话绑定，下一条消息会自动新建管理者会话并从 `state/workers.json` 与 `ConversationService/ListConversations` 恢复现存 Worker。
5. **发消息偶发无回复或被贴了非预期表情**：同一飞书 `App ID` 同时只允许一个长连接稳定独占消息；请检查本机或远端主机是否仍有旧版桥接进程/容器在用同一 `App ID` 运行并停掉它。
