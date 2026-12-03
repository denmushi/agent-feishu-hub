package hub

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/denmushi/agent-feishu-hub/internal/config"
	"github.com/denmushi/agent-feishu-hub/internal/executor"
	"github.com/denmushi/agent-feishu-hub/internal/feishu"
	"github.com/denmushi/agent-feishu-hub/internal/intake"
	"github.com/denmushi/agent-feishu-hub/internal/model"
	"github.com/denmushi/agent-feishu-hub/internal/router"
	"github.com/denmushi/agent-feishu-hub/internal/store"
)

// Hub orchestrates Feishu event intake, verification, async manager dispatch, and explicit bot actions.
type Hub struct {
	cfg           *config.Config
	feishuClients map[string]feishu.Client
	store         *store.Store
	exec          executor.Executor
	router        *router.Router
	logger        *slog.Logger
	nowFn         func() time.Time

	activatedMS map[string]int64
	queue       chan store.RequestRecord

	enqueuedMu sync.Mutex
	enqueued   map[string]bool

	deliveryMu    sync.Mutex
	deliveryLocks map[string]*sync.Mutex

	ownerMu      sync.Mutex
	ownerChatIDs map[string]string

	botIDMu      sync.Mutex
	botOpenIDs   map[string]string
	botIDLastTry map[string]time.Time
}

// New constructs a Hub service coordinating Feishu bots, SQLite, routing, and async agent execution.
func New(
	cfg *config.Config,
	feishuClients map[string]feishu.Client,
	st *store.Store,
	exec executor.Executor,
	logger *slog.Logger,
) *Hub {
	if logger == nil {
		logger = slog.Default()
	}
	now := time.Now
	clientsCopy := make(map[string]feishu.Client, len(feishuClients))
	for k, v := range feishuClients {
		clientsCopy[k] = v
	}

	activated := make(map[string]int64)
	ownerChats := make(map[string]string)
	botOpenIDs := make(map[string]string)
	fallbackMS := now().UnixMilli()
	for botID, fc := range cfg.FeishuBots {
		activated[botID] = fc.ActivatedMS(fallbackMS)
		if fc.OwnerPrivateChatID != "" {
			ownerChats[botID] = fc.OwnerPrivateChatID
		}
		if fc.BotOpenID != "" {
			botOpenIDs[botID] = fc.BotOpenID
		}
	}
	if len(activated) == 0 && cfg.Feishu.AppID != "" {
		activated["default"] = cfg.Feishu.ActivatedMS(fallbackMS)
		if cfg.Feishu.OwnerPrivateChatID != "" {
			ownerChats["default"] = cfg.Feishu.OwnerPrivateChatID
		}
		if cfg.Feishu.BotOpenID != "" {
			botOpenIDs["default"] = cfg.Feishu.BotOpenID
		}
	}

	return &Hub{
		cfg:           cfg,
		feishuClients: clientsCopy,
		store:         st,
		exec:          exec,
		router:        router.New(cfg),
		logger:        logger,
		nowFn:         now,
		activatedMS:   activated,
		queue:         make(chan store.RequestRecord, 256),
		enqueued:      make(map[string]bool),
		deliveryLocks: make(map[string]*sync.Mutex),
		ownerChatIDs:  ownerChats,
		botOpenIDs:    botOpenIDs,
		botIDLastTry:  make(map[string]time.Time),
	}
}

// SetNowFunc overrides the clock (used in tests).
func (h *Hub) SetNowFunc(fn func() time.Time) {
	if fn != nil {
		h.nowFn = fn
	}
}

// Run recovers any pending work and runs the worker pool until ctx is canceled.
func (h *Hub) Run(ctx context.Context) error {
	if _, err := h.store.RequeueInterrupted(ctx); err != nil {
		return fmt.Errorf("requeue interrupted requests: %w", err)
	}
	pending, err := h.store.ListByStatus(ctx, model.StatusPending)
	if err != nil {
		return fmt.Errorf("load pending requests: %w", err)
	}
	for _, rec := range pending {
		h.enqueueWorker(rec)
	}

	workers := h.cfg.MaxConcurrent
	if workers <= 0 {
		workers = 4
	}
	var wg sync.WaitGroup
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				select {
				case <-ctx.Done():
					return
				case rec := <-h.queue:
					h.processRecord(ctx, rec)
				}
			}
		}()
	}
	<-ctx.Done()
	wg.Wait()
	return ctx.Err()
}

// AcceptRawEvent parses, deduplicates, persists, and schedules a raw Feishu WebSocket payload for botID.
func (h *Hub) AcceptRawEvent(ctx context.Context, botID string, raw []byte) error {
	if botID == "" {
		botID, _ = h.cfg.PrimaryBot()
	}
	botCfg, ok := h.cfg.Bot(botID)
	if !ok {
		h.logger.WarnContext(ctx, "feishu_unknown_bot_event", "bot_id", botID)
		return nil
	}
	cutoffMS := h.activatedMS[botID]
	opts := intake.Options{
		AppID:                  botCfg.AppID,
		TenantKey:              botCfg.TenantKey,
		BotOpenID:              h.resolveBotOpenID(ctx, botID, botCfg.BotOpenID),
		AllowedSenders:         botCfg.AllowedSenders,
		ActivatedMS:            cutoffMS,
		EnableGroupMentions:    botCfg.EnableGroupMentions,
		EnableDocumentComments: botCfg.EnableDocumentComments,
		AllowedDocuments:       botCfg.AllowedDocuments,
	}
	ev, accepted, reason := intake.ParseEvent(raw, opts, h.nowFn())
	if !accepted {
		h.logger.DebugContext(ctx, "feishu_event_ignored", "bot_id", botID, "reason", reason)
		return nil
	}
	ev.BotID = botID

	evBytes, err := json.Marshal(ev)
	if err != nil {
		return err
	}
	rec, inserted, err := h.store.EnqueueIncoming(ctx, ev, evBytes)
	if err != nil {
		return err
	}
	if !inserted {
		h.logger.DebugContext(ctx, "feishu_event_duplicate", "bot_id", botID, "trace_id", rec.TraceID)
		return nil
	}
	h.logger.InfoContext(ctx, "feishu_request_enqueued", "bot_id", botID, "trace_id", rec.TraceID, "source_type", ev.SourceType)
	h.enqueueWorker(rec)
	return nil
}

// DrainQueuedForAgent re-dispatches offline-queued tasks once an agent reconnects.
func (h *Hub) DrainQueuedForAgent(ctx context.Context, agentID string) {
	recs, err := h.store.ListQueuedForAgent(ctx, agentID)
	if err != nil {
		h.logger.WarnContext(ctx, "drain_queued_failed", "agent_id", agentID, "error", err)
		return
	}
	for _, rec := range recs {
		h.enqueueWorker(rec)
	}
}

func (h *Hub) enqueueWorker(rec store.RequestRecord) {
	h.enqueuedMu.Lock()
	if h.enqueued[rec.TraceID] {
		h.enqueuedMu.Unlock()
		return
	}
	h.enqueued[rec.TraceID] = true
	h.enqueuedMu.Unlock()

	select {
	case h.queue <- rec:
	default:
		go func() {
			h.queue <- rec
		}()
	}
}

func (h *Hub) clearEnqueued(traceID string) {
	h.enqueuedMu.Lock()
	delete(h.enqueued, traceID)
	h.enqueuedMu.Unlock()
}

func (h *Hub) deliveryLockFor(sessionKey string) *sync.Mutex {
	if strings.TrimSpace(sessionKey) == "" {
		return &sync.Mutex{}
	}
	h.deliveryMu.Lock()
	mu, ok := h.deliveryLocks[sessionKey]
	if !ok {
		mu = &sync.Mutex{}
		h.deliveryLocks[sessionKey] = mu
	}
	h.deliveryMu.Unlock()
	return mu
}

func (h *Hub) clientForBot(botID string) (feishu.Client, config.FeishuConfig, error) {
	if botID == "" {
		botID, _ = h.cfg.PrimaryBot()
	}
	botCfg, ok := h.cfg.Bot(botID)
	if !ok {
		return nil, config.FeishuConfig{}, fmt.Errorf("unknown bot %q", botID)
	}
	fc, ok := h.feishuClients[botID]
	if !ok || fc == nil {
		return nil, botCfg, fmt.Errorf("feishu client for bot %q not initialized", botID)
	}
	return fc, botCfg, nil
}

func (h *Hub) processRecord(ctx context.Context, rec store.RequestRecord) {
	defer h.clearEnqueued(rec.TraceID)

	var ev model.IncomingEvent
	if err := json.Unmarshal([]byte(rec.RawEventJSON), &ev); err != nil {
		h.logger.ErrorContext(ctx, "invalid_stored_event", "trace_id", rec.TraceID, "error", err)
		_ = h.store.MarkTerminalError(ctx, rec.TraceID, model.StatusFailed, "invalid stored event", 0)
		return
	}
	if ev.BotID == "" {
		ev.BotID = rec.BotID
	}
	fc, botCfg, err := h.clientForBot(ev.BotID)
	if err != nil {
		h.logger.ErrorContext(ctx, "feishu_client_missing", "trace_id", rec.TraceID, "error", err)
		_ = h.store.MarkTerminalError(ctx, rec.TraceID, model.StatusFailed, err.Error(), 0)
		return
	}

	verified, err := h.verifyIncoming(ctx, fc, ev)
	if err != nil {
		h.logger.WarnContext(ctx, "feishu_verify_failed", "trace_id", rec.TraceID, "error", err)
		_ = h.store.MarkTerminalError(ctx, rec.TraceID, model.StatusFailed, err.Error(), 0)
		return
	}
	verified.BotID = ev.BotID
	ev = verified

	if ev.SourceType == model.SourcePrivateChat && ev.SenderOpenID == botCfg.OwnerOpenID && ev.ChatID != "" {
		h.ownerMu.Lock()
		if h.ownerChatIDs[ev.BotID] == "" {
			h.ownerChatIDs[ev.BotID] = ev.ChatID
		}
		h.ownerMu.Unlock()
	}

	var parentLink *store.MessageLink
	if ev.ParentID != "" {
		if link, found, lerr := h.store.GetMessageLink(ctx, ev.ParentID); lerr == nil && found {
			parentLink = &link
		}
	}

	dec, err := h.router.Resolve(ev, parentLink, func(sessionKey string) (store.SessionRecord, bool, error) {
		return h.store.GetSession(ctx, sessionKey)
	})
	if err != nil {
		h.logger.WarnContext(ctx, "route_not_matched", "trace_id", rec.TraceID, "error", err)
		_ = h.store.MarkTerminalError(ctx, rec.TraceID, model.StatusFailed, err.Error(), 0)
		_, _ = h.sendSystemReply(ctx, fc, botCfg, rec.TraceID, ev, routerReplyFallback(ev), fmt.Sprintf("[%s] 未匹配到任何路由规则，请检查配置中的 routes。", rec.TraceID))
		return
	}

	if dec.Command != router.CmdNone {
		h.handleCommand(ctx, fc, botCfg, rec, ev, dec)
		return
	}

	h.executeRoutedTask(ctx, fc, botCfg, rec, ev, dec)
}

func (h *Hub) verifyIncoming(ctx context.Context, fc feishu.Client, ev model.IncomingEvent) (model.IncomingEvent, error) {
	if ev.SourceType == model.SourceDocumentComment {
		return fc.VerifyComment(ctx, ev)
	}
	return fc.VerifyMessage(ctx, ev)
}

func (h *Hub) handleCommand(ctx context.Context, fc feishu.Client, botCfg config.FeishuConfig, rec store.RequestRecord, ev model.IncomingEvent, dec router.Decision) {
	var replyText string
	switch dec.Command {
	case router.CmdHelp:
		replyText = h.formatHelpText()
	case router.CmdAgents:
		replyText = h.formatAgentsText()
	case router.CmdReset:
		if dec.SessionKey == "" {
			replyText = fmt.Sprintf("[%s] 未找到可重置的管理者会话绑定。", rec.TraceID)
		} else if err := h.store.DeleteSession(ctx, dec.SessionKey); err != nil {
			replyText = fmt.Sprintf("[%s] 重置管理者会话失败: %v", rec.TraceID, err)
		} else {
			replyText = fmt.Sprintf("[%s] 已重置管理者会话（%s），下一条消息将创建新管理者会话并从 state/workers.json 恢复 Worker 上下文。", rec.TraceID, dec.SessionKey)
		}
	case router.CmdTrace:
		if dec.CommandArg == "" {
			replyText = fmt.Sprintf("[%s] 用法：/trace FS-000001", rec.TraceID)
		} else if target, err := h.store.GetRequest(ctx, dec.CommandArg); err != nil {
			replyText = fmt.Sprintf("[%s] 未找到请求 %q。", rec.TraceID, dec.CommandArg)
		} else {
			replyText = formatTraceText(target)
		}
	}

	sentID, err := h.sendSystemReply(ctx, fc, botCfg, rec.TraceID, ev, dec.ReplyMode, replyText)
	if err != nil {
		_ = h.store.MarkTerminalError(ctx, rec.TraceID, model.StatusFailed, err.Error(), 0)
		return
	}
	_ = h.store.MarkCompleted(ctx, rec.TraceID, "", sentID, replyText, 0, nil)
}

func (h *Hub) executeRoutedTask(ctx context.Context, fc feishu.Client, botCfg config.FeishuConfig, rec store.RequestRecord, ev model.IncomingEvent, dec router.Decision) {
	agCfg := h.cfg.Agents[dec.AgentID]
	taskID := rec.TraceID + "-" + fmt.Sprintf("%d", h.nowFn().UnixMilli())

	// Serialize only the fast async handoff step per manager session so concurrent events never race
	// on initial CreateConversation, while never dropping or preempting concurrent messages.
	sessLock := h.deliveryLockFor(dec.SessionKey)
	sessLock.Lock()
	defer sessLock.Unlock()

	isFreshManager := true
	if !agCfg.EffectiveResumeSessions() {
		dec.ConversationID = ""
	} else if sess, found, err := h.store.GetSession(ctx, dec.SessionKey); err == nil && found && sess.AgentID == dec.AgentID && sess.ConversationID != "" {
		dec.ConversationID = sess.ConversationID
		isFreshManager = false
	}

	task := model.DispatchTask{
		TaskID:         taskID,
		TraceID:        rec.TraceID,
		BotID:          ev.BotID,
		AgentID:        dec.AgentID,
		SessionKey:     dec.SessionKey,
		ConversationID: dec.ConversationID,
		Prompt:         BuildPrompt(rec.TraceID, ev, dec, botCfg, isFreshManager, agCfg.EffectivePromptPrefix()),
		Event:          ev,
		ReplyContext:   dec.ReplyContext,
		TimeoutSec:     int(agCfg.Timeout.Seconds()),
	}
	dispatchBytes, _ := json.Marshal(task)

	if err := h.store.MarkRunning(ctx, rec.TraceID, dec.SessionKey, dec.AgentID, string(dispatchBytes)); err != nil {
		h.logger.ErrorContext(ctx, "mark_running_failed", "trace_id", rec.TraceID, "error", err)
		return
	}

	replyChatID := ev.ChatID
	if dec.ReplyMode == model.ReplyModeOwnerPrivateChat {
		replyChatID = h.resolvedOwnerChatID(ev.BotID)
	}

	started := time.Now()
	resultEv, dispatchErr := h.exec.Dispatch(ctx, task, func(streamEv model.TaskEvent) {
		if streamEv.Type == model.TaskEventSession && streamEv.ConversationID != "" {
			_ = h.store.UpdateRequestConversation(context.Background(), rec.TraceID, streamEv.ConversationID)
			_ = h.store.UpsertSession(context.Background(), store.SessionRecord{
				SessionKey:     dec.SessionKey,
				BotID:          ev.BotID,
				AgentID:        dec.AgentID,
				ConversationID: streamEv.ConversationID,
				ReplyMode:      dec.ReplyMode,
				ReplyChatID:    replyChatID,
				ReplyMessageID: ev.MessageID,
			})
		}
	})
	durationMS := time.Since(started).Milliseconds()

	if dispatchErr != nil {
		if errors.Is(dispatchErr, executor.ErrAgentOffline) {
			if agCfg.OfflinePolicy == config.OfflineNotifyAndQueue {
				_ = h.store.MarkQueuedOffline(ctx, rec.TraceID, dec.SessionKey, dec.AgentID, string(dispatchBytes))
				msg := fmt.Sprintf("[%s | %s] 目标本地 Agent 当前离线，已纳入队列等待上线后自动投递。", rec.TraceID, dec.AgentID)
				_, _ = h.sendSystemReply(ctx, fc, botCfg, rec.TraceID, ev, dec.ReplyMode, msg)
				return
			}
			_ = h.store.MarkTerminalError(ctx, rec.TraceID, model.StatusFailed, dispatchErr.Error(), durationMS)
			msg := fmt.Sprintf("[%s | %s] 目标本地 Agent 当前离线，请检查对应电脑是否运行并连接 Hub。", rec.TraceID, dec.AgentID)
			_, _ = h.sendSystemReply(ctx, fc, botCfg, rec.TraceID, ev, dec.ReplyMode, msg)
			return
		}

		_ = h.store.MarkTerminalError(ctx, rec.TraceID, model.StatusFailed, dispatchErr.Error(), durationMS)
		msg := fmt.Sprintf("[%s | %s] 异步投递失败: %s", rec.TraceID, dec.AgentID, dispatchErr.Error())
		_, _ = h.sendSystemReply(ctx, fc, botCfg, rec.TraceID, ev, dec.ReplyMode, msg)
		return
	}

	convID := resultEv.ConversationID
	if convID == "" {
		convID = dec.ConversationID
	}
	if convID != "" {
		_ = h.store.UpsertSession(ctx, store.SessionRecord{
			SessionKey:     dec.SessionKey,
			BotID:          ev.BotID,
			AgentID:        dec.AgentID,
			ConversationID: convID,
			ReplyMode:      dec.ReplyMode,
			ReplyChatID:    replyChatID,
			ReplyMessageID: ev.MessageID,
		})
	}
	_ = h.store.MarkDispatched(ctx, rec.TraceID, convID, durationMS)
	h.logger.InfoContext(ctx, "feishu_request_dispatched",
		"trace_id", rec.TraceID,
		"bot_id", ev.BotID,
		"agent_id", dec.AgentID,
		"conversation_id", convID,
		"duration_ms", durationMS,
	)
}

// ExecuteBotAction performs an explicit Feishu bot action invoked by an agent via local API or WS tunnel.
func (h *Hub) ExecuteBotAction(ctx context.Context, req model.BotActionRequest) model.BotActionResult {
	actionID := strings.TrimSpace(req.ActionID)
	if actionID == "" {
		actionID = fmt.Sprintf("%d", h.nowFn().UnixNano())
	}

	var (
		hasRec bool
		rec    store.RequestRecord
		ev     model.IncomingEvent
	)
	if traceID := strings.TrimSpace(req.TraceID); traceID != "" {
		if loaded, err := h.store.GetRequest(ctx, traceID); err == nil {
			rec = loaded
			hasRec = true
			if rec.RawEventJSON != "" {
				_ = json.Unmarshal([]byte(rec.RawEventJSON), &ev)
			}
		}
	}

	botID := strings.TrimSpace(req.BotID)
	if botID == "" && hasRec && rec.BotID != "" {
		botID = rec.BotID
	}
	if botID == "" {
		botID, _ = h.cfg.PrimaryBot()
	}

	fc, botCfg, err := h.clientForBot(botID)
	if err != nil {
		return model.BotActionResult{
			ActionID: actionID,
			OK:       false,
			BotID:    botID,
			Error:    err.Error(),
		}
	}

	agentID := ""
	sessionKey := ""
	if hasRec {
		agentID = rec.AgentID
		sessionKey = rec.SessionKey
	}
	if agentID != "" && sessionKey == "" {
		sessionKey = router.ManagerSessionKey(botID, agentID)
	}

	uuid := "act-" + actionID
	if len(uuid) > 50 {
		uuid = uuid[:50]
	}

	recordIMLink := func(sentMsgID, text string) {
		if sentMsgID != "" {
			_ = h.store.SaveMessageLink(ctx, sentMsgID, sessionKey, agentID, strings.TrimSpace(req.TraceID), strings.TrimSpace(req.WorkerID))
		}
		if strings.TrimSpace(req.TraceID) != "" {
			_ = h.store.RecordBotReply(ctx, req.TraceID, sentMsgID, text)
		}
	}

	switch req.Action {
	case model.BotActionSendUser:
		if strings.TrimSpace(req.Text) == "" {
			return model.BotActionResult{ActionID: actionID, OK: false, BotID: botID, Error: "text is required for send_user"}
		}
		openID, fallbackChatID, terr := h.resolveUserActionTarget(botID, req.Target, botCfg, hasRec, rec)
		if terr != nil {
			return model.BotActionResult{ActionID: actionID, OK: false, BotID: botID, Error: terr.Error()}
		}
		isCard := strings.EqualFold(strings.TrimSpace(req.Format), "card") || strings.TrimSpace(req.Title) != ""
		var msgID string
		var serr error
		if fallbackChatID != "" {
			if isCard {
				msgID, serr = fc.SendPrivateCard(ctx, fallbackChatID, req.Title, req.Template, req.Text, uuid)
			} else {
				msgID, serr = fc.SendPrivateText(ctx, fallbackChatID, req.Text, uuid)
			}
		} else {
			if isCard {
				msgID, serr = fc.SendUserCard(ctx, openID, req.Title, req.Template, req.Text, uuid)
			} else {
				msgID, serr = fc.SendUserText(ctx, openID, req.Text, uuid)
			}
		}
		if serr != nil {
			return model.BotActionResult{ActionID: actionID, OK: false, BotID: botID, Error: serr.Error()}
		}
		recordIMLink(msgID, req.Text)
		return model.BotActionResult{ActionID: actionID, OK: true, BotID: botID, MessageID: msgID}

	case model.BotActionReplyMessage:
		if strings.TrimSpace(req.Text) == "" {
			return model.BotActionResult{ActionID: actionID, OK: false, BotID: botID, Error: "text is required for reply_message"}
		}
		msgTarget := strings.TrimSpace(req.MessageID)
		if msgTarget == "" && hasRec {
			msgTarget = rec.MessageID
		}
		if msgTarget == "" {
			return model.BotActionResult{ActionID: actionID, OK: false, BotID: botID, Error: "message_id is required for reply_message"}
		}
		isCard := strings.EqualFold(strings.TrimSpace(req.Format), "card") || strings.TrimSpace(req.Title) != ""
		var sentID string
		var rerr error
		if isCard {
			sentID, rerr = fc.ReplyCard(ctx, msgTarget, req.Title, req.Template, req.Text, req.InThread, uuid)
		} else {
			sentID, rerr = fc.ReplyText(ctx, msgTarget, req.Text, req.InThread, uuid)
		}
		if rerr != nil {
			return model.BotActionResult{ActionID: actionID, OK: false, BotID: botID, Error: rerr.Error()}
		}
		recordIMLink(sentID, req.Text)
		return model.BotActionResult{ActionID: actionID, OK: true, BotID: botID, MessageID: sentID}

	case model.BotActionSendChat:
		if strings.TrimSpace(req.Text) == "" {
			return model.BotActionResult{ActionID: actionID, OK: false, BotID: botID, Error: "text is required for send_chat"}
		}
		chatID := strings.TrimSpace(req.ChatID)
		if chatID == "" && hasRec {
			chatID = rec.ChatID
		}
		if chatID == "" {
			return model.BotActionResult{ActionID: actionID, OK: false, BotID: botID, Error: "chat_id is required for send_chat"}
		}
		isCard := strings.EqualFold(strings.TrimSpace(req.Format), "card") || strings.TrimSpace(req.Title) != ""
		var sentID string
		var serr error
		if isCard {
			sentID, serr = fc.SendPrivateCard(ctx, chatID, req.Title, req.Template, req.Text, uuid)
		} else {
			sentID, serr = fc.SendPrivateText(ctx, chatID, req.Text, uuid)
		}
		if serr != nil {
			return model.BotActionResult{ActionID: actionID, OK: false, BotID: botID, Error: serr.Error()}
		}
		recordIMLink(sentID, req.Text)
		return model.BotActionResult{ActionID: actionID, OK: true, BotID: botID, MessageID: sentID}

	case model.BotActionReplyComment:
		if strings.TrimSpace(req.Text) == "" {
			return model.BotActionResult{ActionID: actionID, OK: false, BotID: botID, Error: "text is required for reply_comment"}
		}
		fileType, fileToken, commentID, _ := mergeCommentCoords(req, ev)
		if fileType == "" || fileToken == "" || commentID == "" {
			return model.BotActionResult{ActionID: actionID, OK: false, BotID: botID, Error: "file_type, file_token, and comment_id are required for reply_comment"}
		}
		replyID, cerr := fc.ReplyComment(ctx, fileType, fileToken, commentID, req.Text)
		if cerr != nil {
			return model.BotActionResult{ActionID: actionID, OK: false, BotID: botID, Error: cerr.Error()}
		}
		if strings.TrimSpace(req.TraceID) != "" {
			_ = h.store.RecordBotReply(ctx, req.TraceID, "", req.Text)
		}
		return model.BotActionResult{ActionID: actionID, OK: true, BotID: botID, ReplyID: replyID}

	case model.BotActionSendFile:
		rawB64 := strings.TrimSpace(req.FileDataBase64)
		if rawB64 == "" {
			return model.BotActionResult{ActionID: actionID, OK: false, BotID: botID, Error: "file_data_base64 is required for send_file"}
		}
		data, derr := base64.StdEncoding.DecodeString(rawB64)
		if derr != nil {
			return model.BotActionResult{ActionID: actionID, OK: false, BotID: botID, Error: fmt.Sprintf("invalid file_data_base64: %v", derr)}
		}
		if len(data) == 0 {
			return model.BotActionResult{ActionID: actionID, OK: false, BotID: botID, Error: "file content is empty"}
		}
		if len(data) > feishu.MaxUploadFileBytes {
			return model.BotActionResult{ActionID: actionID, OK: false, BotID: botID, Error: fmt.Sprintf("file exceeds %dMB upload limit", feishu.MaxUploadFileBytes/(1024*1024))}
		}
		fileName := strings.TrimSpace(filepath.Base(strings.TrimSpace(req.FileName)))
		if fileName == "" || fileName == "." || fileName == "/" {
			fileName = "attachment.bin"
		}

		var sentID string
		var ferr error
		if chatID := strings.TrimSpace(req.ChatID); chatID != "" {
			sentID, ferr = fc.SendPrivateFile(ctx, chatID, fileName, data, uuid)
		} else {
			openID, fallbackChatID, terr := h.resolveUserActionTarget(botID, req.Target, botCfg, hasRec, rec)
			if terr != nil {
				return model.BotActionResult{ActionID: actionID, OK: false, BotID: botID, Error: terr.Error()}
			}
			if fallbackChatID != "" {
				sentID, ferr = fc.SendPrivateFile(ctx, fallbackChatID, fileName, data, uuid)
			} else {
				sentID, ferr = fc.SendUserFile(ctx, openID, fileName, data, uuid)
			}
		}
		if ferr != nil {
			return model.BotActionResult{ActionID: actionID, OK: false, BotID: botID, Error: ferr.Error()}
		}
		recordIMLink(sentID, fmt.Sprintf("[file] %s", fileName))
		return model.BotActionResult{ActionID: actionID, OK: true, BotID: botID, MessageID: sentID}

	case model.BotActionReact:
		hasExplicitComment := strings.TrimSpace(req.FileType) != "" ||
			strings.TrimSpace(req.FileToken) != "" ||
			strings.TrimSpace(req.CommentID) != "" ||
			strings.TrimSpace(req.ReplyID) != ""
		isCommentTrace := strings.TrimSpace(req.MessageID) == "" && hasRec && ev.SourceType == model.SourceDocumentComment && ev.Comment != nil
		if hasExplicitComment || isCommentTrace {
			fileType, fileToken, commentID, replyID := mergeCommentCoords(req, ev)
			if fileType == "" || fileToken == "" || commentID == "" || replyID == "" {
				return model.BotActionResult{ActionID: actionID, OK: false, BotID: botID, Error: "file_type, file_token, comment_id, and reply_id are required to react to a comment"}
			}
			emoji := strings.TrimSpace(req.Emoji)
			if emoji == "" {
				emoji = "Get"
			}
			meta := model.CommentMeta{
				FileType:  fileType,
				FileToken: fileToken,
				CommentID: commentID,
				ReplyID:   replyID,
			}
			if rerr := fc.ReactCommentWithEmoji(ctx, meta, "", emoji); rerr != nil {
				return model.BotActionResult{ActionID: actionID, OK: false, BotID: botID, Error: rerr.Error()}
			}
			return model.BotActionResult{ActionID: actionID, OK: true, BotID: botID, ReplyID: replyID}
		}

		msgTarget := strings.TrimSpace(req.MessageID)
		if msgTarget == "" && hasRec {
			msgTarget = rec.MessageID
		}
		if msgTarget == "" {
			return model.BotActionResult{ActionID: actionID, OK: false, BotID: botID, Error: "message_id is required for react"}
		}
		emoji := strings.TrimSpace(req.Emoji)
		if emoji == "" {
			emoji = "OK"
		}
		if rerr := fc.ReactMessageWithEmoji(ctx, msgTarget, emoji); rerr != nil {
			return model.BotActionResult{ActionID: actionID, OK: false, BotID: botID, Error: rerr.Error()}
		}
		return model.BotActionResult{ActionID: actionID, OK: true, BotID: botID, MessageID: msgTarget}

	default:
		return model.BotActionResult{ActionID: actionID, OK: false, BotID: botID, Error: fmt.Sprintf("unsupported bot action %q", req.Action)}
	}
}

func (h *Hub) resolveUserActionTarget(botID, target string, botCfg config.FeishuConfig, hasRec bool, rec store.RequestRecord) (openID string, fallbackChatID string, err error) {
	t := strings.TrimSpace(target)
	switch {
	case t == "" || strings.EqualFold(t, "owner"):
		if strings.HasPrefix(botCfg.OwnerOpenID, "ou_") {
			return botCfg.OwnerOpenID, "", nil
		}
		if chatID := h.resolvedOwnerChatID(botID); chatID != "" {
			return "", chatID, nil
		}
		return "", "", errors.New("owner_open_id or owner_private_chat_id is not configured")
	case strings.EqualFold(t, "sender"):
		if !hasRec || !strings.HasPrefix(rec.SenderOpenID, "ou_") {
			return "", "", errors.New("cannot resolve sender open_id without valid trace_id")
		}
		return rec.SenderOpenID, "", nil
	case strings.HasPrefix(t, "ou_"):
		return t, "", nil
	default:
		return "", "", fmt.Errorf("invalid target %q (expected owner, sender, or ou_...)", t)
	}
}

func mergeCommentCoords(req model.BotActionRequest, ev model.IncomingEvent) (fileType, fileToken, commentID, replyID string) {
	fileType = strings.TrimSpace(req.FileType)
	fileToken = strings.TrimSpace(req.FileToken)
	commentID = strings.TrimSpace(req.CommentID)
	replyID = strings.TrimSpace(req.ReplyID)
	if ev.Comment != nil {
		if fileType == "" {
			fileType = ev.Comment.FileType
		}
		if fileToken == "" {
			fileToken = ev.Comment.FileToken
		}
		if commentID == "" {
			commentID = ev.Comment.CommentID
		}
		if replyID == "" {
			replyID = ev.Comment.ReplyID
		}
	}
	return fileType, fileToken, commentID, replyID
}

func (h *Hub) sendSystemReply(ctx context.Context, fc feishu.Client, botCfg config.FeishuConfig, traceID string, ev model.IncomingEvent, mode model.ReplyMode, text string) (string, error) {
	uuid := "sys-" + traceID + "-" + fmt.Sprintf("%d", h.nowFn().UnixMilli())
	if len(uuid) > 50 {
		uuid = uuid[:50]
	}
	switch mode {
	case model.ReplyModeOwnerPrivateChat:
		if chatID := h.resolvedOwnerChatID(ev.BotID); chatID != "" {
			return fc.SendPrivateText(ctx, chatID, text, uuid)
		}
		if strings.HasPrefix(botCfg.OwnerOpenID, "ou_") {
			return fc.SendUserText(ctx, botCfg.OwnerOpenID, text, uuid)
		}
		return "", errors.New("owner_private_chat_id and owner_open_id are not configured")
	case model.ReplyModeThread:
		if ev.MessageID != "" {
			return fc.ReplyText(ctx, ev.MessageID, text, true, uuid)
		}
	case model.ReplyModePrivateChat:
		if ev.MessageID != "" {
			return fc.ReplyText(ctx, ev.MessageID, text, false, uuid)
		}
	}
	if ev.ChatID != "" {
		return fc.SendPrivateText(ctx, ev.ChatID, text, uuid)
	}
	if strings.HasPrefix(botCfg.OwnerOpenID, "ou_") {
		return fc.SendUserText(ctx, botCfg.OwnerOpenID, text, uuid)
	}
	return "", errors.New("no valid reply target")
}

func (h *Hub) resolvedOwnerChatID(botID string) string {
	if botID == "" {
		botID, _ = h.cfg.PrimaryBot()
	}
	h.ownerMu.Lock()
	defer h.ownerMu.Unlock()
	return h.ownerChatIDs[botID]
}

func (h *Hub) formatAgentsText() string {
	list := h.exec.ListAgents()
	if len(list) == 0 {
		return "暂无已配置的 Agent。"
	}
	var sb strings.Builder
	sb.WriteString("当前 Agent 状态：\n")
	for _, st := range list {
		state := "离线"
		if st.Online {
			state = "在线"
		}
		node := st.NodeID
		if node == "" {
			node = "-"
		}
		sb.WriteString(fmt.Sprintf("- %s [%s] | 传输=%s | 节点=%s | 驱动=%s\n",
			st.AgentID, state, st.Transport, node, st.Driver))
	}
	return strings.TrimSpace(sb.String())
}

func (h *Hub) formatHelpText() string {
	var prefixes []string
	for _, r := range h.cfg.Routes {
		if r.Match.Prefix != "" {
			prefixes = append(prefixes, fmt.Sprintf("- %s -> %s", r.Match.Prefix, r.Target))
		}
	}
	var sb strings.Builder
	sb.WriteString("可用控制指令：\n")
	sb.WriteString("- /agents : 查看所有本地/远端 Agent 在线状态\n")
	sb.WriteString("- /reset [agent_id] : 换班重置管理者会话（下次来信新建管理者会话并从 state/workers.json 恢复）\n")
	sb.WriteString("- /trace FS-xxxxxx : 查询请求状态、管理者会话 ID 与近期回信\n")
	sb.WriteString("\n提示：Hub 以纯异步模式将事件投递给管理者会话，并由 Agent 通过本地原子工具自行决定是否回复及回复位置。")
	if len(prefixes) > 0 {
		sb.WriteString("\n\n路由前缀：\n")
		sb.WriteString(strings.Join(prefixes, "\n"))
	}
	return strings.TrimSpace(sb.String())
}

func formatTraceText(rec store.RequestRecord) string {
	var sb strings.Builder
	sb.WriteString(fmt.Sprintf("请求追踪 %s：\n", rec.TraceID))
	sb.WriteString(fmt.Sprintf("- 状态: %s\n", rec.Status))
	sb.WriteString(fmt.Sprintf("- 来源: %s\n", rec.SourceType))
	if rec.AgentID != "" {
		sb.WriteString(fmt.Sprintf("- 目标 Agent: %s\n", rec.AgentID))
	}
	if rec.ConversationID != "" {
		sb.WriteString(fmt.Sprintf("- 管理者会话 ID: %s\n", rec.ConversationID))
	}
	if rec.DurationMS > 0 {
		sb.WriteString(fmt.Sprintf("- 投递耗时: %dms\n", rec.DurationMS))
	}
	if rec.ErrorText != "" {
		sb.WriteString(fmt.Sprintf("- 说明: %s\n", rec.ErrorText))
	}
	if rec.ResponsePreview != "" {
		sb.WriteString(fmt.Sprintf("- 回信摘要: %s\n", rec.ResponsePreview))
	}
	return strings.TrimSpace(sb.String())
}

func routerReplyFallback(ev model.IncomingEvent) model.ReplyMode {
	switch ev.SourceType {
	case model.SourceGroupMention:
		return model.ReplyModeThread
	case model.SourceDocumentComment:
		return model.ReplyModeOwnerPrivateChat
	default:
		return model.ReplyModePrivateChat
	}
}

const botOpenIDRetryInterval = 30 * time.Second

// resolveBotOpenID returns the configured or cached bot open_id, lazily probing Feishu BotInfo with backoff if unset.
func (h *Hub) resolveBotOpenID(ctx context.Context, botID, configured string) string {
	if configured != "" {
		return configured
	}
	h.botIDMu.Lock()
	defer h.botIDMu.Unlock()

	if cached := h.botOpenIDs[botID]; cached != "" {
		return cached
	}
	now := h.nowFn()
	if lastTry, ok := h.botIDLastTry[botID]; ok && !lastTry.IsZero() && now.Sub(lastTry) < botOpenIDRetryInterval {
		return ""
	}
	fc := h.feishuClients[botID]
	if fc == nil {
		return ""
	}
	h.botIDLastTry[botID] = now
	probeCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()

	openID, name, err := fc.BotInfo(probeCtx)
	if err != nil || !strings.HasPrefix(openID, "ou_") {
		h.logger.WarnContext(ctx, "lazy_resolve_bot_identity_failed", "bot_id", botID, "error", err)
		return ""
	}
	h.botOpenIDs[botID] = openID
	h.logger.InfoContext(ctx, "lazy_resolved_bot_identity", "bot_id", botID, "bot_open_id", openID, "bot_name", name)
	return openID
}
