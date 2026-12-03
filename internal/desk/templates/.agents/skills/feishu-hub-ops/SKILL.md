---
name: feishu-hub-ops
description: >-
  Antigravity 桌面版 `feishu-desk` 工作区运维速查技能：提供 `agent-feishu-hub` 原子飞书发信命令
  （私聊、回复消息/话题、群发、评论回复、点表情）、桌面版 `ConversationService` 会话编排接口、
  `agentapi send-message` 回调语法，以及 `state/workers.json` 台账格式规范。
---

# Feishu Hub Ops 速查手册

> 本机运行中守护进程信息默认保存在 `~/.config/agent-feishu-hub/runtime.json`（可通过 `AGENT_FEISHU_HUB_RUNTIME` 覆盖），所有发信命令行会自动读取本地回环接口和随机 Token，**单机模式与远端 `agent` 模式命令完全一致**。
> Hub 工程层不自动发回复也不自动加表情；所有发信、卡片、发文件、点表情动作均由 Agent 主动调用下列命令完成。注意聊天消息保持克制简练：长报告优先用 `lark-cli` 写成飞书云文档或使用 `send-file` 发附件，结构化结果优先加 `--card --title "..."` 发卡片。

## 1. 原子飞书发信命令（以 Bot 身份发送）

调用发信命令时，**推荐始终带上 `--trace <FS-xxxxxx>`**（以及可选 `--worker <worker_id>`），Hub 会自动补全源会话与 Bot 信息，并记录 `message_links` 以便用户后续引用回复时精准续接。

### 1.1 Bot 私聊发给指定人 (`send-user`，支持 `--card` 可视化卡片)

```bash
# 简短普通文本（如收到后的第一句回音、1~2 句轻量沟通）
{{BIN}} send-user --to owner --trace FS-000012 --worker w-001 --text "收到，我先去查一下，结果整理好发你。"

# 结构化 Markdown 卡片（加 --card，可选 --title 与颜色 --template blue|green|orange|red|purple|grey）
{{BIN}} send-user --to owner --trace FS-000012 --worker w-001 --card --title "排查结论" --template green --text "- **结论**：问题已定位
- **云文档详情**：https://www.feishu.cn/docx/xxx"

# 指定接收人或从 stdin 传入（--file 仅限简短摘要文件，长文请写云文档或改用 send-file）
printf '**汇总**\n- 第一项\n- 第二项\n' | {{BIN}} send-user --to sender --trace FS-000012 --card --title "处理完成" --stdin
```

### 1.2 回复某条消息 / 群聊话题 (`reply-message`，支持 `--card`)

```bash
# 在群里话题内简短回复（--in-thread）
{{BIN}} reply-message --message-id om_xxx --in-thread --trace FS-000012 --worker w-001 --text "收到，我看下日志。"

# 在群话题或原地回复可视化卡片（传 --trace 时可省略 --message-id）
{{BIN}} reply-message --trace FS-000012 --in-thread --card --title "排查结论" --text "- **根因**：...\n- **建议**：..."
```

### 1.3 发到指定群聊 (`send-chat`，支持 `--card`)

```bash
{{BIN}} send-chat --chat-id oc_xxx --trace FS-000012 --worker w-001 --card --title "检查汇总" --text "- 本周任务均已完成"
```

### 1.4 以 Bot 身份回复云文档 / 多维表格评论 (`reply-comment`)

```bash
# 若传 --trace <FS-xxx>，file-type / file-token / comment-id 均可自动从源评论事件补全
{{BIN}} reply-comment --trace FS-000012 --text "已核对并私聊发您摘要"

# 或显式指定坐标
{{BIN}} reply-comment --file-type bitable --file-token bas_xxx --comment-id 731234 --text "已核对"
```

### 1.5 发送本地文件附件 (`send-file`，上限 20MB)

```bash
# 直接发文件给 Owner 或源发送者（用户要求“发我文件 / 转发别人”或交付长文档文件时优先使用）
{{BIN}} send-file --to owner --path outputs/FS-000012.md --name "排查报告-FS-000012.md" --trace FS-000012 --worker w-001

# 发文件到指定群聊
{{BIN}} send-file --chat-id oc_xxx --path ./report.pdf --trace FS-000012
```

### 1.6 给消息或文档评论加表情 (`react`，完全由 Agent 按需调用)

```bash
# 给 IM 消息贴表情（传 --trace 时可省略 --message-id；常用 OK / THUMBSUP / DONE / OneSecond / Get）
{{BIN}} react --trace FS-000012 --emoji OK
{{BIN}} react --message-id om_xxx --emoji THUMBSUP

# 给云文档/多维表格评论贴表情（传评论 --trace 自动补全坐标，默认表情为 Get）
{{BIN}} react --trace FS-000015 --emoji Get
{{BIN}} react --file-type bitable --file-token bas_xxx --comment-id 731234 --reply-id 731235 --emoji THUMBSUP
```

---

## 2. 桌面版顶级会话编排 (`ConversationService`)

在当前终端中可直接通过 `http://$ANTIGRAVITY_LS_ADDRESS/product.v1.ConversationService/<Method>` 管理独立顶级 Worker 会话：

### 2.1 新建独立顶级 Worker 会话 (`CreateConversation`)

```bash
curl -sS -X POST \
  "http://$ANTIGRAVITY_LS_ADDRESS/product.v1.ConversationService/CreateConversation" \
  -H "Content-Type: application/json" \
  -H "Connect-Protocol-Version: 1" \
  -H "x-antigravity-csrf-token: $ANTIGRAVITY_CSRF_TOKEN" \
  -d '{
    "projectId": "'"$ANTIGRAVITY_PROJECT_ID"'",
    "title": "[W-FS-000012] 排查队列卡顿",
    "model": "flash",
    "tags": ["feishu-worker", "FS-000012", "worker:w-001"],
    "prompt": [{"text": "[ROLE: WORKER]\n..."}]
  }'
```

### 2.2 列出历史/活跃 Worker 会话 (`ListConversations`)

```bash
curl -sS -X POST \
  "http://$ANTIGRAVITY_LS_ADDRESS/product.v1.ConversationService/ListConversations" \
  -H "Content-Type: application/json" \
  -H "Connect-Protocol-Version: 1" \
  -H "x-antigravity-csrf-token: $ANTIGRAVITY_CSRF_TOKEN" \
  -d '{"projectId": "'"$ANTIGRAVITY_PROJECT_ID"'", "tags": ["feishu-worker"], "pageSize": 50, "includeArchived": false}'
```

### 2.3 查询单个会话实时状态 (`GetConversation`)

```bash
curl -sS -X POST \
  "http://$ANTIGRAVITY_LS_ADDRESS/product.v1.ConversationService/GetConversation" \
  -H "Content-Type: application/json" \
  -H "Connect-Protocol-Version: 1" \
  -H "x-antigravity-csrf-token: $ANTIGRAVITY_CSRF_TOKEN" \
  -d '{"conversationId": "<worker_conv_id>"}'
```

返回中 `state.runState` 取值为 `"RUN_STATE_IDLE"` / `"RUN_STATE_RUNNING"` / `"RUN_STATE_CANCELLING"`。

### 2.4 归档已完成会话 (`UpdateConversation`)

```bash
curl -sS -X POST \
  "http://$ANTIGRAVITY_LS_ADDRESS/product.v1.ConversationService/UpdateConversation" \
  -H "Content-Type: application/json" \
  -H "Connect-Protocol-Version: 1" \
  -H "x-antigravity-csrf-token: $ANTIGRAVITY_CSRF_TOKEN" \
  -d '{"conversationId": "<worker_conv_id>", "annotations": {"archived": true}}'
```

---

## 3. 向已有会话注入消息 (`agentapi`)

```bash
# 管理者向运行中或空闲的 Worker 追发/补充/取消指令
agentapi send-message --title "FS-000015" "<worker_conv_id>" "<补充内容>"

# Worker 向管理者发送 [WORKER_REPORT] 回调
agentapi send-message --title "worker:w-001:FS-000012" "<manager_conv_id>" "[WORKER_REPORT] ..."
```

---

## 4. Worker 台账文件规范 (`state/workers.json`)

```json
{
  "version": 1,
  "workers": [
    {
      "worker_id": "w-001",
      "conversation_id": "conv-uuid-xxx",
      "title": "[W-FS-000012] 排查队列卡顿",
      "topic": "排查 agent-feishu-hub 队列与并发逻辑",
      "trace_ids": ["FS-000012"],
      "thread_anchor": "group:oc_xxx:om_root",
      "target_repos": ["/path/to/your-repo"],
      "status": "running",
      "last_output_file": "outputs/FS-000012.md",
      "summary": "",
      "created_at": "2026-11-30T20:00:00+08:00",
      "updated_at": "2026-11-30T20:05:00+08:00"
    }
  ]
}
```

- 建议字段说明：
  - `status`: `running` | `idle` | `waiting_confirm` | `done` | `stopped` | `archived`
  - `thread_anchor`: 例如 `group:<chat_id>:<root_or_thread_id>` 或 `comment:<file_type>:<file_token>:<comment_id>` 或 `p2p:<chat_id>`，用于同话题后续自动复用判断。
  - 更新 `state/workers.json` 时建议先写临时文件 `state/workers.json.tmp` 再 `mv` 替换，保证并发安全。
