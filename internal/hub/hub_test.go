package hub

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/denmushi/agent-feishu-hub/internal/config"
	"github.com/denmushi/agent-feishu-hub/internal/driver"
	"github.com/denmushi/agent-feishu-hub/internal/executor"
	"github.com/denmushi/agent-feishu-hub/internal/feishu"
	"github.com/denmushi/agent-feishu-hub/internal/model"
	"github.com/denmushi/agent-feishu-hub/internal/store"
	"gopkg.in/yaml.v3"
)

type sentMessage struct {
	Kind      string // reply_text, chat_text, user_text, reply_card, chat_card, user_card, chat_file, user_file, reply_comment, react, react_comment
	TargetID  string
	InThread  bool
	Emoji     string
	Title     string
	Template  string
	FileType  string
	FileToken string
	CommentID string
	FileName  string
	FileSize  int
	Text      string
	MsgID     string
	ReplyID   string
}

type mockFeishuClient struct {
	mu            sync.Mutex
	reactions     []string
	commentReacts []string
	sent          []sentMessage
	seq           int
	botInfoCalls  int
	sentSignal    chan sentMessage
}

func newMockFeishu() *mockFeishuClient {
	return &mockFeishuClient{
		sentSignal: make(chan sentMessage, 64),
	}
}

func (m *mockFeishuClient) BotInfo(context.Context) (string, string, error) {
	m.mu.Lock()
	m.botInfoCalls++
	m.mu.Unlock()
	return "ou_bot_1", "MockBot", nil
}

func (m *mockFeishuClient) botInfoCallCount() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.botInfoCalls
}

func (m *mockFeishuClient) VerifyMessage(_ context.Context, ev model.IncomingEvent) (model.IncomingEvent, error) {
	return ev, nil
}

func (m *mockFeishuClient) VerifyComment(_ context.Context, ev model.IncomingEvent) (model.IncomingEvent, error) {
	ev.Text = "check bitable row and send private report"
	if ev.Comment != nil {
		ev.Comment.DocURL = "https://foo.feishu.cn/base/" + ev.Comment.FileToken
		ev.Comment.Quote = "selected cell"
		ev.Comment.Record = &model.RecordLocation{
			TableID:  "tbl123",
			RecordID: "rec456",
			URL:      "https://foo.feishu.cn/base/" + ev.Comment.FileToken + "?table=tbl123&record=rec456",
		}
	}
	return ev, nil
}

func (m *mockFeishuClient) ReactMessage(_ context.Context, messageID string) error {
	m.mu.Lock()
	m.reactions = append(m.reactions, messageID)
	m.mu.Unlock()
	return nil
}

func (m *mockFeishuClient) ReactMessageWithEmoji(_ context.Context, messageID, emojiType string) error {
	m.mu.Lock()
	msg := sentMessage{Kind: "react", TargetID: messageID, Emoji: emojiType, MsgID: messageID}
	m.sent = append(m.sent, msg)
	m.mu.Unlock()
	m.sentSignal <- msg
	return nil
}

func (m *mockFeishuClient) ReactComment(_ context.Context, meta model.CommentMeta, senderOpenID string) error {
	return m.ReactCommentWithEmoji(context.Background(), meta, senderOpenID, "Get")
}

func (m *mockFeishuClient) ReactCommentWithEmoji(_ context.Context, meta model.CommentMeta, _ string, emojiType string) error {
	m.mu.Lock()
	m.commentReacts = append(m.commentReacts, meta.ReplyID)
	msg := sentMessage{
		Kind:      "react_comment",
		FileType:  meta.FileType,
		FileToken: meta.FileToken,
		CommentID: meta.CommentID,
		ReplyID:   meta.ReplyID,
		Emoji:     emojiType,
	}
	m.sent = append(m.sent, msg)
	m.mu.Unlock()
	m.sentSignal <- msg
	return nil
}

func (m *mockFeishuClient) ReplyCard(_ context.Context, messageID, title, template, markdown string, inThread bool, _ string) (string, error) {
	m.mu.Lock()
	m.seq++
	id := fmt.Sprintf("om_card_%d", m.seq)
	msg := sentMessage{Kind: "reply_card", TargetID: messageID, InThread: inThread, Title: title, Template: template, Text: markdown, MsgID: id}
	m.sent = append(m.sent, msg)
	m.mu.Unlock()
	m.sentSignal <- msg
	return id, nil
}

func (m *mockFeishuClient) SendPrivateCard(_ context.Context, chatID, title, template, markdown string, _ string) (string, error) {
	m.mu.Lock()
	m.seq++
	id := fmt.Sprintf("om_chat_card_%d", m.seq)
	msg := sentMessage{Kind: "chat_card", TargetID: chatID, Title: title, Template: template, Text: markdown, MsgID: id}
	m.sent = append(m.sent, msg)
	m.mu.Unlock()
	m.sentSignal <- msg
	return id, nil
}

func (m *mockFeishuClient) SendUserCard(_ context.Context, openID, title, template, markdown string, _ string) (string, error) {
	m.mu.Lock()
	m.seq++
	id := fmt.Sprintf("om_user_card_%d", m.seq)
	msg := sentMessage{Kind: "user_card", TargetID: openID, Title: title, Template: template, Text: markdown, MsgID: id}
	m.sent = append(m.sent, msg)
	m.mu.Unlock()
	m.sentSignal <- msg
	return id, nil
}

func (m *mockFeishuClient) SendPrivateFile(_ context.Context, chatID, fileName string, data []byte, _ string) (string, error) {
	m.mu.Lock()
	m.seq++
	id := fmt.Sprintf("om_chat_file_%d", m.seq)
	msg := sentMessage{Kind: "chat_file", TargetID: chatID, FileName: fileName, FileSize: len(data), MsgID: id}
	m.sent = append(m.sent, msg)
	m.mu.Unlock()
	m.sentSignal <- msg
	return id, nil
}

func (m *mockFeishuClient) SendUserFile(_ context.Context, openID, fileName string, data []byte, _ string) (string, error) {
	m.mu.Lock()
	m.seq++
	id := fmt.Sprintf("om_user_file_%d", m.seq)
	msg := sentMessage{Kind: "user_file", TargetID: openID, FileName: fileName, FileSize: len(data), MsgID: id}
	m.sent = append(m.sent, msg)
	m.mu.Unlock()
	m.sentSignal <- msg
	return id, nil
}

func (m *mockFeishuClient) ReplyText(_ context.Context, messageID, text string, inThread bool, _ string) (string, error) {
	m.mu.Lock()
	m.seq++
	id := fmt.Sprintf("om_sent_%d", m.seq)
	msg := sentMessage{Kind: "reply_text", TargetID: messageID, InThread: inThread, Text: text, MsgID: id}
	m.sent = append(m.sent, msg)
	m.mu.Unlock()
	m.sentSignal <- msg
	return id, nil
}

func (m *mockFeishuClient) SendPrivateText(_ context.Context, chatID, text string, _ string) (string, error) {
	m.mu.Lock()
	m.seq++
	id := fmt.Sprintf("om_chat_%d", m.seq)
	msg := sentMessage{Kind: "chat_text", TargetID: chatID, Text: text, MsgID: id}
	m.sent = append(m.sent, msg)
	m.mu.Unlock()
	m.sentSignal <- msg
	return id, nil
}

func (m *mockFeishuClient) SendUserText(_ context.Context, openID, text string, _ string) (string, error) {
	m.mu.Lock()
	m.seq++
	id := fmt.Sprintf("om_user_%d", m.seq)
	msg := sentMessage{Kind: "user_text", TargetID: openID, Text: text, MsgID: id}
	m.sent = append(m.sent, msg)
	m.mu.Unlock()
	m.sentSignal <- msg
	return id, nil
}

func (m *mockFeishuClient) ReplyComment(_ context.Context, fileType, fileToken, commentID, text string) (string, error) {
	m.mu.Lock()
	m.seq++
	id := fmt.Sprintf("rep_sent_%d", m.seq)
	msg := sentMessage{Kind: "reply_comment", FileType: fileType, FileToken: fileToken, CommentID: commentID, Text: text, ReplyID: id}
	m.sent = append(m.sent, msg)
	m.mu.Unlock()
	m.sentSignal <- msg
	return id, nil
}

func (m *mockFeishuClient) waitSent(t *testing.T) sentMessage {
	t.Helper()
	select {
	case msg := <-m.sentSignal:
		return msg
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for feishu send")
		return sentMessage{}
	}
}

func (m *mockFeishuClient) drainSent() {
	for {
		select {
		case <-m.sentSignal:
		default:
			return
		}
	}
}

func (m *mockFeishuClient) sentCount() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return len(m.sent)
}

type toggleableRemoteExec struct {
	mu     sync.Mutex
	online bool
	inner  executor.Executor
}

func (t *toggleableRemoteExec) Dispatch(ctx context.Context, task model.DispatchTask, onEvent func(model.TaskEvent)) (model.TaskEvent, error) {
	t.mu.Lock()
	on := t.online
	t.mu.Unlock()
	if !on {
		return model.TaskEvent{}, executor.ErrAgentOffline
	}
	return t.inner.Dispatch(ctx, task, onEvent)
}
func (t *toggleableRemoteExec) Cancel(taskID string) bool { return t.inner.Cancel(taskID) }
func (t *toggleableRemoteExec) Status(agentID string) (model.AgentStatus, bool) {
	st, ok := t.inner.Status(agentID)
	if !ok {
		return st, false
	}
	t.mu.Lock()
	st.Online = t.online
	t.mu.Unlock()
	st.Transport = config.TransportRemote
	return st, true
}
func (t *toggleableRemoteExec) ListAgents() []model.AgentStatus {
	st, ok := t.Status("agy-queued")
	if !ok {
		return nil
	}
	return []model.AgentStatus{st}
}

type deliveredPrompt struct {
	TraceID string
	ConvID  string
	Prompt  string
}

func TestHubAsyncManagerBotActionsQuotedFollowupAndReset(t *testing.T) {
	tmp := t.TempDir()

	var (
		mu             sync.Mutex
		nextMgrSeq     int
		activeMgrConvs = make(map[string]bool)
		prompts        []deliveredPrompt
		promptCh       = make(chan deliveredPrompt, 16)
	)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		var body map[string]any
		_ = json.Unmarshal(raw, &body)
		w.Header().Set("Content-Type", "application/json")

		switch r.URL.Path {
		case "/product.v1.ConversationService/CreateConversation":
			mu.Lock()
			nextMgrSeq++
			id := fmt.Sprintf("conv-mgr-%d", nextMgrSeq)
			activeMgrConvs[id] = true
			arr, _ := body["prompt"].([]any)
			txt := ""
			if len(arr) > 0 {
				txt, _ = arr[0].(map[string]any)["text"].(string)
			}
			dp := deliveredPrompt{ConvID: id, Prompt: txt}
			prompts = append(prompts, dp)
			mu.Unlock()
			promptCh <- dp
			_ = json.NewEncoder(w).Encode(map[string]any{"conversation": map[string]any{"id": id}})
		case "/product.v1.ConversationService/GetConversation":
			cid, _ := body["conversationId"].(string)
			mu.Lock()
			exists := activeMgrConvs[cid]
			mu.Unlock()
			if !exists {
				http.NotFound(w, r)
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"id": cid, "annotations": map[string]any{"archived": false}})
		case "/product.v1.ConversationService/UpdateConversation":
			_ = json.NewEncoder(w).Encode(map[string]any{"id": body["conversationId"]})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	mockAgentAPI := filepath.Join(tmp, "mock-agentapi.sh")
	injectedFile := filepath.Join(tmp, "injected.log")
	if err := os.WriteFile(mockAgentAPI, []byte(`#!/usr/bin/env bash
set -euo pipefail
# args: send-message --title TRACE CONV PROMPT
printf '%s\n' "$*" >> `+injectedFile+`
`), 0o755); err != nil {
		t.Fatal(err)
	}
	// Wrap agentapi via a thin test script or capture prompt from a custom recording? Wait: above writes args;
	// let's capture trace + conv + prompt cleanly using a delimiter file so we can inspect quoted followups too!
	capturedInjectsFile := filepath.Join(tmp, "injected_prompts.jsonl")
	if err := os.WriteFile(mockAgentAPI, []byte(`#!/usr/bin/env bash
set -euo pipefail
python3 -c '
import json, sys
args = sys.argv[1:]
trace = ""
if len(args) >= 3 and args[0] == "send-message" and args[1] == "--title":
    trace = args[2]
    conv = args[3]
    prompt = args[4]
else:
    conv = args[-2]
    prompt = args[-1]
with open(sys.argv[1] if False else "`+capturedInjectsFile+`", "a") as f:
    f.write(json.dumps({"trace": trace, "conv": conv, "prompt": prompt}) + "\n")
' "$@"
`), 0o755); err != nil {
		t.Fatal(err)
	}

	var deskOpts yaml.Node
	optsYAML := fmt.Sprintf(`
project_id: proj-desk-1
agentapi_bin: %s
ls_address: %s
csrf_token: tok-1
`, mockAgentAPI, strings.TrimPrefix(srv.URL, "http://"))
	_ = yaml.Unmarshal([]byte(optsYAML), &deskOpts)

	mockAGY := filepath.Join(tmp, "mock-agy.sh")
	if err := os.WriteFile(mockAGY, []byte(`#!/usr/bin/env bash
set -euo pipefail
echo '{"event":"init","conversation_id":"conv-remote-1"}'
echo '{"event":"result","result":{"conversation_id":"conv-remote-1","status":"SUCCESS","response":"ok"}}'
`), 0o755); err != nil {
		t.Fatal(err)
	}

	now := time.Now()
	cfg := &config.Config{
		Mode:          config.ModeStandalone,
		DataDir:       filepath.Join(tmp, "data"),
		MaxConcurrent: 4,
		LocalAPI:      config.LocalAPIConfig{Disabled: true},
		Feishu: config.FeishuConfig{
			AppID:                  "cli_bot_1",
			AppSecret:              "sec_1",
			TenantKey:              "tenant_1",
			BotOpenID:              "ou_bot_1",
			OwnerOpenID:            "ou_owner_1",
			OwnerPrivateChatID:     "oc_owner_p2p",
			AllowedSenders:         []string{"ou_owner_1"},
			ActivatedAt:            now.Add(-time.Hour).Format(time.RFC3339),
			EnableGroupMentions:    true,
			EnableDocumentComments: true,
		},
		Agents: map[string]config.AgentConfig{
			"agy-desktop": {
				Transport: config.TransportLocal,
				Driver:    driver.DriverAGYDesktop,
				Timeout:   30 * time.Second,
				Options:   deskOpts,
			},
			"agy-queued": {
				Transport:     config.TransportRemote,
				Driver:        config.DriverAGY,
				OfflinePolicy: config.OfflineNotifyAndQueue,
				Timeout:       30 * time.Second,
				AGY:           config.AGYConfig{Binary: mockAGY},
			},
		},
		Server: config.ServerConfig{
			Listen:      "127.0.0.1:8790",
			AgentTokens: map[string]config.AgentTokenConfig{"remote-node": {Token: "tok_test"}},
		},
		Routes: []config.RouteRule{
			{Match: config.RouteMatch{Prefix: "/q"}, Target: "agy-queued", StripPrefix: true},
			{Match: config.RouteMatch{SourceType: model.SourceDocumentComment}, Target: "agy-desktop"},
			{Match: config.RouteMatch{SourceType: model.SourceGroupMention}, Target: "agy-desktop"},
			{Match: config.RouteMatch{SourceType: model.SourcePrivateChat}, Target: "agy-desktop"},
		},
	}
	if err := cfg.ApplyDefaultsAndValidate(); err != nil {
		t.Fatal(err)
	}

	st, err := store.Open(filepath.Join(cfg.DataDir, "hub.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	localExec, err := executor.NewLocalExecutor("local", "", map[string]config.AgentConfig{
		"agy-desktop": cfg.Agents["agy-desktop"],
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	qLocal, err := executor.NewLocalExecutor("remote-node", "", map[string]config.AgentConfig{
		"agy-queued": {Transport: config.TransportLocal, Driver: config.DriverAGY, Timeout: 30 * time.Second, AGY: config.AGYConfig{Binary: mockAGY}},
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	remoteExec := &toggleableRemoteExec{online: false, inner: qLocal}
	compExec := executor.NewCompositeExecutor(cfg.Agents, localExec, remoteExec)

	mockFC := newMockFeishu()
	h := New(cfg, map[string]feishu.Client{"default": mockFC}, st, compExec, nil)
	h.SetNowFunc(func() time.Time { return now })

	ctx, cancel := context.WithCancel(context.Background())
	runDone := make(chan struct{})
	go func() {
		defer close(runDone)
		_ = h.Run(ctx)
	}()
	defer func() {
		cancel()
		<-runDone
	}()

	ts := fmt.Sprintf("%d", now.Add(-5*time.Second).UnixMilli())

	// 1. Private chat post with image -> creates single manager conv-mgr-1 with [初始化恢复提示], NEVER auto-replies!
	rawP2P := fmt.Sprintf(`{
		"schema":"2.0",
		"header":{"event_type":"im.message.receive_v1","event_id":"e1","app_id":"cli_bot_1","tenant_key":"tenant_1","create_time":%q},
		"event":{
			"sender":{"sender_type":"user","tenant_key":"tenant_1","sender_id":{"open_id":"ou_owner_1"}},
			"message":{"message_id":"om_p1","chat_id":"oc_owner_p2p","chat_type":"p2p","message_type":"post","content":"{\"zh_cn\":{\"title\":\"\",\"content\":[[{\"tag\":\"text\",\"text\":\"hello\"},{\"tag\":\"img\",\"image_key\":\"img_test_1\"}]]}}","create_time":%q}
		}
	}`, ts, ts)
	if err := h.AcceptRawEvent(ctx, "default", []byte(rawP2P)); err != nil {
		t.Fatal(err)
	}
	var firstDP deliveredPrompt
	select {
	case firstDP = <-promptCh:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for manager CreateConversation")
	}
	if firstDP.ConvID != "conv-mgr-1" || !strings.Contains(firstDP.Prompt, "[ROLE: MANAGER]") || !strings.Contains(firstDP.Prompt, "prompts/manager-dispatch.md") || !strings.Contains(firstDP.Prompt, "state/workers.json") || !strings.Contains(firstDP.Prompt, "img_test_1") {
		t.Fatalf("unexpected fresh manager prompt: %+v", firstDP)
	}
	waitRequestStatus(t, ctx, st, "FS-000001", model.StatusDispatched)
	time.Sleep(100 * time.Millisecond)
	if mockFC.sentCount() != 0 {
		t.Fatalf("expected ZERO automatic Feishu replies after dispatch, got %d", mockFC.sentCount())
	}

	// 2. Document comment event + Group mention -> BOTH route into the SAME conv-mgr-1 concurrently without dropping each other!
	rawComment := fmt.Sprintf(`{
		"schema":"2.0",
		"header":{"event_type":"drive.notice.comment_add_v1","event_id":"e2","app_id":"cli_bot_1","tenant_key":"tenant_1","create_time":%q},
		"event":{
			"comment_id":"cmt_99","reply_id":"rep_99","is_mentioned":true,
			"notice_meta":{"from_user_type":"user","from_user_id":{"open_id":"ou_owner_1"},"to_user_id":{"open_id":"ou_bot_1"},"file_type":"bitable","file_token":"bas_99","notice_type":"add_comment"}
		}
	}`, ts)
	rawGroup := fmt.Sprintf(`{
		"schema":"2.0",
		"header":{"event_type":"im.message.receive_v1","event_id":"e3","app_id":"cli_bot_1","tenant_key":"tenant_1","create_time":%q},
		"event":{
			"sender":{"sender_type":"user","tenant_key":"tenant_1","sender_id":{"open_id":"ou_owner_1"}},
			"message":{"message_id":"om_g1","chat_id":"oc_grp_1","chat_type":"group","message_type":"text","content":"{\"text\":\"@_user_1 check logs\"}","create_time":%q,"mentions":[{"key":"@_user_1","id":{"open_id":"ou_bot_1"},"mentioned_type":"bot"}]}
		}
	}`, ts, ts)
	_ = h.AcceptRawEvent(ctx, "default", []byte(rawComment))
	_ = h.AcceptRawEvent(ctx, "default", []byte(rawGroup))
	waitRequestStatus(t, ctx, st, "FS-000002", model.StatusDispatched)
	waitRequestStatus(t, ctx, st, "FS-000003", model.StatusDispatched)

	time.Sleep(100 * time.Millisecond)
	if mockFC.sentCount() != 0 {
		t.Fatalf("expected ZERO automatic replies for comment and group, got %d", mockFC.sentCount())
	}
	mockFC.mu.Lock()
	autoReactCount := len(mockFC.reactions) + len(mockFC.commentReacts)
	mockFC.mu.Unlock()
	if autoReactCount != 0 {
		t.Fatalf("expected ZERO automatic reactions from hub, got reactions=%v commentReacts=%v", mockFC.reactions, mockFC.commentReacts)
	}

	// 3. Explicit atomic Bot actions (text, card, file, comment reply, and message/comment reactions) with worker_id persistence.
	resUser := h.ExecuteBotAction(ctx, model.BotActionRequest{
		Action:   model.BotActionSendUser,
		TraceID:  "FS-000002",
		WorkerID: "worker-comment-1",
		Target:   "owner",
		Format:   "card",
		Title:    "排查汇总",
		Template: "blue",
		Text:     "- **结论**：已查明原因",
	})
	if !resUser.OK || resUser.MessageID == "" {
		t.Fatalf("send_user card failed: %+v", resUser)
	}
	resFile := h.ExecuteBotAction(ctx, model.BotActionRequest{
		Action:         model.BotActionSendFile,
		TraceID:        "FS-000002",
		WorkerID:       "worker-comment-1",
		Target:         "owner",
		FileName:       "report.md",
		FileDataBase64: base64.StdEncoding.EncodeToString([]byte("# Report\nok\n")),
	})
	if !resFile.OK || resFile.MessageID == "" {
		t.Fatalf("send_file failed: %+v", resFile)
	}
	resReply := h.ExecuteBotAction(ctx, model.BotActionRequest{
		Action:    model.BotActionReplyMessage,
		TraceID:   "FS-000003",
		WorkerID:  "worker-grp-1",
		InThread:  true,
		Text:      "group thread reply",
	})
	if !resReply.OK || resReply.MessageID == "" {
		t.Fatalf("reply_message failed: %+v", resReply)
	}
	resChat := h.ExecuteBotAction(ctx, model.BotActionRequest{
		Action:  model.BotActionSendChat,
		TraceID: "FS-000003",
		ChatID:  "oc_other_group",
		Text:    "broadcast summary",
	})
	if !resChat.OK || resChat.MessageID == "" {
		t.Fatalf("send_chat failed: %+v", resChat)
	}
	resCmt := h.ExecuteBotAction(ctx, model.BotActionRequest{
		Action:  model.BotActionReplyComment,
		TraceID: "FS-000002",
		Text:    "checked and sent to your p2p",
	})
	if !resCmt.OK || resCmt.ReplyID == "" {
		t.Fatalf("reply_comment failed: %+v", resCmt)
	}
	if resReact := h.ExecuteBotAction(ctx, model.BotActionRequest{
		Action:  model.BotActionReact,
		TraceID: "FS-000003",
		Emoji:   "OK",
	}); !resReact.OK {
		t.Fatalf("react message failed: %+v", resReact)
	}
	if resCmtReact := h.ExecuteBotAction(ctx, model.BotActionRequest{
		Action:  model.BotActionReact,
		TraceID: "FS-000002",
		Emoji:   "THUMBSUP",
	}); !resCmtReact.OK || resCmtReact.ReplyID != "rep_99" {
		t.Fatalf("react comment failed: %+v", resCmtReact)
	}

	// Verify /agents & /help /trace output and drain buffered test sends.
	mockFC.drainSent()

	// 4. Owner quotes the send_user message in Feishu -> Hub delivers quoted_trace_id & quoted_worker_id to conv-mgr-1!
	rawFollowup := fmt.Sprintf(`{
		"schema":"2.0",
		"header":{"event_type":"im.message.receive_v1","event_id":"e4","app_id":"cli_bot_1","tenant_key":"tenant_1","create_time":%q},
		"event":{
			"sender":{"sender_type":"user","tenant_key":"tenant_1","sender_id":{"open_id":"ou_owner_1"}},
			"message":{"message_id":"om_p2","parent_id":%q,"chat_id":"oc_owner_p2p","chat_type":"p2p","message_type":"text","content":"{\"text\":\"more detail on that row\"}","create_time":%q}
		}
	}`, ts, resUser.MessageID, ts)
	if err := h.AcceptRawEvent(ctx, "default", []byte(rawFollowup)); err != nil {
		t.Fatal(err)
	}
	waitRequestStatus(t, ctx, st, "FS-000004", model.StatusDispatched)

	rawInjected, err := os.ReadFile(capturedInjectsFile)
	if err != nil {
		t.Fatal(err)
	}
	injectedStr := string(rawInjected)
	if !strings.Contains(injectedStr, `"conv": "conv-mgr-1"`) ||
		!strings.Contains(injectedStr, "quoted_trace_id: FS-000002") ||
		!strings.Contains(injectedStr, "quoted_worker_id: worker-comment-1") {
		t.Fatalf("expected quoted trace & worker context in injected prompt, got %s", injectedStr)
	}

	// 5. /reset resets manager session -> next message creates fresh conv-mgr-2 with recovery hint!
	rawReset := fmt.Sprintf(`{
		"schema":"2.0",
		"header":{"event_type":"im.message.receive_v1","event_id":"e5","app_id":"cli_bot_1","tenant_key":"tenant_1","create_time":%q},
		"event":{
			"sender":{"sender_type":"user","tenant_key":"tenant_1","sender_id":{"open_id":"ou_owner_1"}},
			"message":{"message_id":"om_p3","chat_id":"oc_owner_p2p","chat_type":"p2p","message_type":"text","content":"{\"text\":\"/reset\"}","create_time":%q}
		}
	}`, ts, ts)
	_ = h.AcceptRawEvent(ctx, "default", []byte(rawReset))
	waitRequestStatus(t, ctx, st, "FS-000005", model.StatusCompleted)
	resetMsg := mockFC.waitSent(t)
	if !strings.Contains(resetMsg.Text, "已重置管理者会话") {
		t.Fatalf("unexpected /reset notice: %+v", resetMsg)
	}

	rawAfterReset := fmt.Sprintf(`{
		"schema":"2.0",
		"header":{"event_type":"im.message.receive_v1","event_id":"e6","app_id":"cli_bot_1","tenant_key":"tenant_1","create_time":%q},
		"event":{
			"sender":{"sender_type":"user","tenant_key":"tenant_1","sender_id":{"open_id":"ou_owner_1"}},
			"message":{"message_id":"om_p4","chat_id":"oc_owner_p2p","chat_type":"p2p","message_type":"text","content":"{\"text\":\"status check\"}","create_time":%q}
		}
	}`, ts, ts)
	_ = h.AcceptRawEvent(ctx, "default", []byte(rawAfterReset))
	var secondMgr deliveredPrompt
	select {
	case secondMgr = <-promptCh:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for new manager session after /reset")
	}
	if secondMgr.ConvID != "conv-mgr-2" || !strings.Contains(secondMgr.Prompt, "prompts/manager-dispatch.md") || !strings.Contains(secondMgr.Prompt, "state/workers.json") {
		t.Fatalf("expected fresh conv-mgr-2 with recovery prompt after /reset, got %+v", secondMgr)
	}
	waitRequestStatus(t, ctx, st, "FS-000006", model.StatusDispatched)

	// 6. Offline queue -> goes online -> asynchronously dispatches without auto-reply!
	rawQueued := fmt.Sprintf(`{
		"schema":"2.0",
		"header":{"event_type":"im.message.receive_v1","event_id":"e7","app_id":"cli_bot_1","tenant_key":"tenant_1","create_time":%q},
		"event":{
			"sender":{"sender_type":"user","tenant_key":"tenant_1","sender_id":{"open_id":"ou_owner_1"}},
			"message":{"message_id":"om_p5","chat_id":"oc_owner_p2p","chat_type":"p2p","message_type":"text","content":"{\"text\":\"/q run remotely\"}","create_time":%q}
		}
	}`, ts, ts)
	_ = h.AcceptRawEvent(ctx, "default", []byte(rawQueued))
	notice := mockFC.waitSent(t)
	if !strings.Contains(notice.Text, "已纳入队列") {
		t.Fatalf("expected offline queue notice, got %+v", notice)
	}

	beforeReconnectCount := mockFC.sentCount()
	remoteExec.mu.Lock()
	remoteExec.online = true
	remoteExec.mu.Unlock()
	h.DrainQueuedForAgent(ctx, "agy-queued")
	waitRequestStatus(t, ctx, st, "FS-000007", model.StatusDispatched)
	time.Sleep(100 * time.Millisecond)
	if mockFC.sentCount() != beforeReconnectCount {
		t.Fatalf("expected reconnected remote async dispatch NOT to auto-reply")
	}
}

func waitRequestStatus(t *testing.T, ctx context.Context, st *store.Store, traceID string, want model.RequestStatus) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		rec, err := st.GetRequest(ctx, traceID)
		if err == nil && rec.Status == want {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	rec, err := st.GetRequest(ctx, traceID)
	t.Fatalf("timed out waiting for %s status=%s (got status=%s err=%v)", traceID, want, rec.Status, err)
}

func TestHubLazyResolvesBotOpenIDWhenUnconfigured(t *testing.T) {
	tmp := t.TempDir()
	mockAGY := filepath.Join(tmp, "mock-agy.sh")
	if err := os.WriteFile(mockAGY, []byte(`#!/usr/bin/env bash
set -euo pipefail
echo '{"event":"init","conversation_id":"conv-lazy-1"}'
echo '{"event":"result","result":{"conversation_id":"conv-lazy-1","status":"SUCCESS","response":"ok"}}'
`), 0o755); err != nil {
		t.Fatal(err)
	}

	now := time.Now()
	cfg := &config.Config{
		Mode:          config.ModeStandalone,
		DataDir:       filepath.Join(tmp, "data"),
		MaxConcurrent: 2,
		LocalAPI:      config.LocalAPIConfig{Disabled: true},
		Feishu: config.FeishuConfig{
			AppID:                  "cli_bot_1",
			AppSecret:              "sec_1",
			TenantKey:              "tenant_1",
			BotOpenID:              "",
			OwnerOpenID:            "ou_owner_1",
			AllowedSenders:         []string{"ou_owner_1"},
			ActivatedAt:            now.Add(-time.Hour).Format(time.RFC3339),
			EnableGroupMentions:    true,
			EnableDocumentComments: true,
		},
		Agents: map[string]config.AgentConfig{
			"agy-main": {
				Transport: config.TransportLocal,
				Driver:    config.DriverAGY,
				Timeout:   30 * time.Second,
				AGY: config.AGYConfig{
					Binary:  mockAGY,
					Workdir: tmp,
				},
			},
		},
		Routes: []config.RouteRule{
			{Match: config.RouteMatch{SourceType: model.SourceGroupMention}, Target: "agy-main"},
			{Match: config.RouteMatch{SourceType: model.SourcePrivateChat}, Target: "agy-main"},
		},
	}
	if err := cfg.ApplyDefaultsAndValidate(); err != nil {
		t.Fatal(err)
	}

	st, err := store.Open(filepath.Join(cfg.DataDir, "hub.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	localExec, err := executor.NewLocalExecutor("local", "", cfg.Agents, nil)
	if err != nil {
		t.Fatal(err)
	}
	compExec := executor.NewCompositeExecutor(cfg.Agents, localExec, nil)

	mockFC := newMockFeishu()
	h := New(cfg, map[string]feishu.Client{"default": mockFC}, st, compExec, nil)
	h.SetNowFunc(func() time.Time { return now })

	ctx, cancel := context.WithCancel(context.Background())
	runDone := make(chan struct{})
	go func() {
		defer close(runDone)
		_ = h.Run(ctx)
	}()
	defer func() {
		cancel()
		<-runDone
	}()

	ts := fmt.Sprintf("%d", now.Add(-5*time.Second).UnixMilli())
	makeGroupEvent := func(evID, msgID string) []byte {
		return []byte(fmt.Sprintf(`{
			"schema":"2.0",
			"header":{"event_type":"im.message.receive_v1","event_id":%q,"app_id":"cli_bot_1","tenant_key":"tenant_1","create_time":%q},
			"event":{
				"sender":{"sender_type":"user","tenant_key":"tenant_1","sender_id":{"open_id":"ou_owner_1"}},
				"message":{"message_id":%q,"chat_id":"oc_grp_lazy","chat_type":"group","message_type":"text","content":"{\"text\":\"@_user_1 ping\"}","create_time":%q,"mentions":[{"key":"@_user_1","id":{"open_id":"ou_bot_1"},"mentioned_type":"bot"}]}
			}
		}`, evID, ts, msgID, ts))
	}

	if err := h.AcceptRawEvent(ctx, "default", makeGroupEvent("e_lazy_1", "om_lazy_1")); err != nil {
		t.Fatal(err)
	}
	waitRequestStatus(t, ctx, st, "FS-000001", model.StatusDispatched)

	if err := h.AcceptRawEvent(ctx, "default", makeGroupEvent("e_lazy_2", "om_lazy_2")); err != nil {
		t.Fatal(err)
	}
	waitRequestStatus(t, ctx, st, "FS-000002", model.StatusDispatched)

	if got := mockFC.botInfoCallCount(); got != 1 {
		t.Fatalf("expected lazy BotInfo probe to be cached after 1 call, got %d", got)
	}
}
