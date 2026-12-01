package store

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/denmushi/agent-feishu-hub/internal/model"
)

func TestStoreLifecycleAndPersistence(t *testing.T) {
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "hub.sqlite")

	st, err := Open(dbPath)
	if err != nil {
		t.Fatalf("Open failed: %v", err)
	}

	ev := model.IncomingEvent{
		BotID:        "personal",
		SourceKey:    "src_key_1",
		SourceType:   model.SourcePrivateChat,
		EventID:      "evt_1",
		AppID:        "cli_1",
		SenderOpenID: "ou_1",
		ChatID:       "oc_p2p",
		MessageID:    "om_1",
		Text:         "hello",
	}

	rec1, inserted, err := st.EnqueueIncoming(ctx, ev, []byte(`{"test":1}`))
	if err != nil || !inserted {
		t.Fatalf("expected first enqueue inserted, err=%v inserted=%v", err, inserted)
	}
	if rec1.TraceID != "FS-000001" || rec1.BotID != "personal" || rec1.Status != model.StatusPending {
		t.Fatalf("unexpected record: %+v", rec1)
	}

	// Duplicate source_key must be idempotent.
	recDup, insertedDup, err := st.EnqueueIncoming(ctx, ev, []byte(`{"test":1}`))
	if err != nil || insertedDup {
		t.Fatalf("expected duplicate ignored, err=%v inserted=%v", err, insertedDup)
	}
	if recDup.TraceID != rec1.TraceID || recDup.RequestID != rec1.RequestID {
		t.Fatalf("duplicate returned mismatched record: %+v vs %+v", recDup, rec1)
	}

	if err := st.MarkQueuedOffline(ctx, rec1.TraceID, "p2p:oc_p2p:mb-agy", "mb-agy", `{"task":"1"}`); err != nil {
		t.Fatal(err)
	}
	queued, err := st.ListQueuedForAgent(ctx, "mb-agy")
	if err != nil || len(queued) != 1 {
		t.Fatalf("expected 1 queued request, got %d (err=%v)", len(queued), err)
	}

	if err := st.MarkRunning(ctx, rec1.TraceID, "manager:personal:mb-agy", "mb-agy", `{"task":"1"}`); err != nil {
		t.Fatal(err)
	}
	if err := st.UpdateRequestConversation(ctx, rec1.TraceID, "conv-uuid-123"); err != nil {
		t.Fatal(err)
	}
	if err := st.UpsertSession(ctx, SessionRecord{
		SessionKey:     "manager:personal:mb-agy",
		BotID:          "personal",
		AgentID:        "mb-agy",
		ConversationID: "conv-uuid-123",
		ReplyMode:      model.ReplyModePrivateChat,
		ReplyChatID:    "oc_p2p",
	}); err != nil {
		t.Fatal(err)
	}
	if err := st.SaveMessageLink(ctx, "om_reply_1", "manager:personal:mb-agy", "mb-agy", rec1.TraceID, "worker-alpha"); err != nil {
		t.Fatal(err)
	}
	if err := st.MarkCompleted(ctx, rec1.TraceID, "conv-uuid-123", "om_reply_1", "done!", 1250, &model.TokenUsage{TotalTokens: 42}); err != nil {
		t.Fatal(err)
	}

	// Test MarkDispatched + RecordBotReply + standalone SaveMessageLink (empty sessionKey).
	ev2 := ev
	ev2.SourceKey = "src_key_2"
	ev2.MessageID = "om_2"
	rec2, _, err := st.EnqueueIncoming(ctx, ev2, []byte(`{"test":2}`))
	if err != nil {
		t.Fatal(err)
	}
	if err := st.MarkDispatched(ctx, rec2.TraceID, "conv-mgr-9", 320); err != nil {
		t.Fatal(err)
	}
	if err := st.RecordBotReply(ctx, rec2.TraceID, "om_bot_out_2", "worker-beta 正在排查日志"); err != nil {
		t.Fatal(err)
	}
	if err := st.SaveMessageLink(ctx, "om_proactive_3", "", "mb-agy", "", "worker-beta"); err != nil {
		t.Fatal(err)
	}
	got2, err := st.GetRequest(ctx, rec2.TraceID)
	if err != nil || got2.Status != model.StatusDispatched || got2.ReplyMessageID != "om_bot_out_2" || got2.ResponsePreview != "worker-beta 正在排查日志" {
		t.Fatalf("unexpected dispatched record: %+v err=%v", got2, err)
	}

	// Re-open database to verify durability across restarts.
	_ = st.Close()
	st2, err := Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer st2.Close()

	got, err := st2.GetRequest(ctx, "FS-000001")
	if err != nil {
		t.Fatalf("GetRequest failed: %v", err)
	}
	if got.Status != model.StatusCompleted || got.BotID != "personal" || got.ConversationID != "conv-uuid-123" || got.Usage == nil || got.Usage.TotalTokens != 42 {
		t.Fatalf("unexpected persisted request: %+v", got)
	}

	sess, ok, err := st2.GetSession(ctx, "manager:personal:mb-agy")
	if err != nil || !ok || sess.BotID != "personal" || sess.ConversationID != "conv-uuid-123" {
		t.Fatalf("unexpected persisted session: %+v ok=%v err=%v", sess, ok, err)
	}

	link, ok, err := st2.GetMessageLink(ctx, "om_reply_1")
	if err != nil || !ok || link.SessionKey != "manager:personal:mb-agy" || link.WorkerID != "worker-alpha" {
		t.Fatalf("unexpected persisted link: %+v ok=%v err=%v", link, ok, err)
	}

	proLink, ok, err := st2.GetMessageLink(ctx, "om_proactive_3")
	if err != nil || !ok || proLink.WorkerID != "worker-beta" || proLink.AgentID != "mb-agy" {
		t.Fatalf("unexpected proactive link: %+v ok=%v err=%v", proLink, ok, err)
	}

	if err := st2.DeleteSession(ctx, "manager:personal:mb-agy"); err != nil {
		t.Fatal(err)
	}
	if _, ok, _ := st2.GetSession(ctx, "manager:personal:mb-agy"); ok {
		t.Fatalf("expected session deleted")
	}

	sum, err := st2.Summary(ctx)
	if err != nil || sum.TotalRequests != 2 || sum.ByStatus[string(model.StatusCompleted)] != 1 || sum.ByStatus[string(model.StatusDispatched)] != 1 {
		t.Fatalf("unexpected summary: %+v err=%v", sum, err)
	}
}
