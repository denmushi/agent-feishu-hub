---
name: feishu-hub-ops
description: >-
  Antigravity 桌面版 `feishu-desk` 工作区运维速查技能：提供 `agent-feishu-hub` 原子飞书发信命令
  （私聊、回复消息/话题、群发、评论回复、点表情）、桌面版 `ConversationService` 会话编排接口、
  `agentapi send-message` 回调语法，以及 `state/workers.json` 台账格式规范。
---

# Feishu Hub Ops 速查手册

> 本机运行中守护进程信息默认保存在 `~/.config/agent-feishu-hub/runtime.json`（可通过 `AGENT_FEISHU_HUB_RUNTIME` 覆盖），所有发信命令行会自动读取本地回环接口和随机 Token，**单机模式与远端 `agent` 模式命令完全一致**。

## 1. 原子飞书发信命令（以 Bot 身份发送）

调用发信命令时，**推荐始终带上 `--trace <FS-xxxxxx>`**（以及可选 `--worker <worker_id>`），Hub 会自动补全源会话与 Bot 信息，并记录 `message_links` 以便用户后续引用回复时精准续接。

### 1.1 Bot 私聊发给指定人 (`send-user`)

```bash
# 发给配置的 Owner（最常用）
{{BIN}} send-user --to owner --trace FS-000012 --worker w-001 --text "排查完成：问题出在..."

# 发给本次请求触发人（例如在文档/群里 @bot 的触发者）
{{BIN}} send-user --to sender --trace FS-000012 --worker w-001 --file outputs/FS-000012.md

# 发给指定 open_id，或从 stdin 传入长内容
printf '第一行\n第二行\n' | {{BIN}} send-user --to ou_xxx --stdin
```

### 1.2 回复某条消息 / 群聊话题 (`reply-message`)

```bash
# 在群里作为话题内回复（--in-thread）
{{BIN}} reply-message --message-id om_xxx --in-thread --trace FS-000012 --worker w-001 --text "已定位原因..."

# 原地回复（可省略 --message-id，传 --trace 时 Hub 自动回填源 message_id）
{{BIN}} reply-message --trace FS-000012 --in-thread --file outputs/FS-000012.md
```

### 1.3 发到指定群聊 (`send-chat`)

```bash
{{BIN}} send-chat --chat-id oc_xxx --trace FS-000012 --worker w-001 --text "同步一下本周检查汇总..."
```

### 1.4 以 Bot 身份回复云文档 / 多维表格评论 (`reply-comment`)

```bash
# 若传 --trace <FS-xxx>，file-type / file-token / comment-id 均可自动从源评论事件补全
{{BIN}} reply-comment --trace FS-000012 --text "已处理并私聊发您详细结果"

# 或显式指定坐标
{{BIN}} reply-comment --file-type bitable --file-token bas_xxx --comment-id 731234 --text "已核对"
```

### 1.5 仅加表情确认、不发文字 (`react`)

```bash
{{BIN}} react --message-id om_xxx --emoji OK --trace FS-000012
# 传 --trace 时也可省略 --message-id（常用表情如 OK / THUMBSUP / DONE / SMILE）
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
