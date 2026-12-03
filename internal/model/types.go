package model

import "time"

// SourceType identifies the origin channel of an incoming Feishu event.
type SourceType string

const (
	SourcePrivateChat     SourceType = "private_chat"
	SourceGroupMention    SourceType = "group_mention"
	SourceDocumentComment SourceType = "document_comment"
)

// ReplyMode determines where an agent response should be sent back in Feishu.
type ReplyMode string

const (
	ReplyModeAuto             ReplyMode = "auto"
	ReplyModePrivateChat      ReplyMode = "private_chat"
	ReplyModeThread           ReplyMode = "thread"
	ReplyModeOwnerPrivateChat ReplyMode = "owner_private_chat"
)

// RequestStatus tracks the lifecycle of an incoming Feishu request in SQLite.
type RequestStatus string

const (
	StatusPending       RequestStatus = "pending"
	StatusQueuedOffline RequestStatus = "queued_offline"
	StatusRunning       RequestStatus = "running"
	StatusDispatched    RequestStatus = "dispatched"
	StatusCompleted     RequestStatus = "completed"
	StatusFailed        RequestStatus = "failed"
)

// ResourceRef describes an image or file embedded in a Feishu message.
type ResourceRef struct {
	Key       string `json:"key"`
	Type      string `json:"type"` // "image" or "file"
	MessageID string `json:"message_id"`
}

// RecordLocation identifies a Bitable record anchored by a comment notification.
type RecordLocation struct {
	TableID  string `json:"table_id"`
	RecordID string `json:"record_id"`
	ViewID   string `json:"view_id,omitempty"`
	URL      string `json:"url,omitempty"`
}

// CommentMeta holds verified document/bitable comment coordinates.
type CommentMeta struct {
	FileType   string          `json:"file_type"`
	FileToken  string          `json:"file_token"`
	CommentID  string          `json:"comment_id"`
	ReplyID    string          `json:"reply_id"`
	NoticeType string          `json:"notice_type"`
	Quote      string          `json:"quote,omitempty"`
	DocURL     string          `json:"doc_url,omitempty"`
	Record     *RecordLocation `json:"record,omitempty"`
}

// IncomingEvent represents a normalized Feishu message or comment event.
type IncomingEvent struct {
	BotID        string        `json:"bot_id,omitempty"`
	SourceKey    string        `json:"source_key"`
	SourceType   SourceType    `json:"source_type"`
	EventID      string        `json:"event_id"`
	AppID        string        `json:"app_id"`
	TenantKey    string        `json:"tenant_key"`
	SenderOpenID string        `json:"sender_open_id"`
	ChatID       string        `json:"chat_id,omitempty"`
	ChatType     string        `json:"chat_type,omitempty"` // "p2p" or "group"
	MessageID    string        `json:"message_id,omitempty"`
	RootID       string        `json:"root_id,omitempty"`
	ParentID     string        `json:"parent_id,omitempty"`
	ThreadID     string        `json:"thread_id,omitempty"`
	MessageType  string        `json:"message_type,omitempty"`
	RawContent   string        `json:"raw_content,omitempty"`
	Text         string        `json:"text"`
	Resources    []ResourceRef `json:"resources,omitempty"`
	Comment      *CommentMeta  `json:"comment,omitempty"`
	CreatedAtMS  int64         `json:"created_at_ms"`
}

// ReplyContext carries the quoted Feishu message metadata resolved from outbound message links.
type ReplyContext struct {
	QuotedMessageID string `json:"quoted_message_id"`
	QuotedTraceID   string `json:"quoted_trace_id,omitempty"`
	QuotedWorkerID  string `json:"quoted_worker_id,omitempty"`
	QuotedAgentID   string `json:"quoted_agent_id,omitempty"`
}

// DispatchTask carries structured Feishu coordinates and rendered prompt to an Executor/Driver.
type DispatchTask struct {
	TaskID         string        `json:"task_id"`
	TraceID        string        `json:"trace_id"`
	BotID          string        `json:"bot_id,omitempty"`
	AgentID        string        `json:"agent_id"`
	SessionKey     string        `json:"session_key"`
	ConversationID string        `json:"conversation_id,omitempty"`
	Prompt         string        `json:"prompt"`
	Event          IncomingEvent `json:"event"`
	ReplyContext   *ReplyContext `json:"reply_context,omitempty"`
	TimeoutSec     int           `json:"timeout_sec"`
}

// BotActionType identifies an explicit outbound Feishu bot action invoked by a local agent.
type BotActionType string

const (
	BotActionSendUser     BotActionType = "send_user"
	BotActionReplyMessage BotActionType = "reply_message"
	BotActionSendChat     BotActionType = "send_chat"
	BotActionReplyComment BotActionType = "reply_comment"
	BotActionSendFile     BotActionType = "send_file"
	BotActionReact        BotActionType = "react"
)

// BotActionRequest describes an explicit Feishu bot action requested over local API / WS tunnel.
type BotActionRequest struct {
	ActionID       string        `json:"action_id,omitempty"`
	Action         BotActionType `json:"action"`
	BotID          string        `json:"bot_id,omitempty"`
	TraceID        string        `json:"trace_id,omitempty"`
	WorkerID       string        `json:"worker_id,omitempty"`
	Target         string        `json:"target,omitempty"` // owner | sender | ou_...
	ChatID         string        `json:"chat_id,omitempty"`
	MessageID      string        `json:"message_id,omitempty"`
	InThread       bool          `json:"in_thread,omitempty"`
	FileType       string        `json:"file_type,omitempty"`
	FileToken      string        `json:"file_token,omitempty"`
	CommentID      string        `json:"comment_id,omitempty"`
	ReplyID        string        `json:"reply_id,omitempty"`
	Emoji          string        `json:"emoji,omitempty"`
	Format         string        `json:"format,omitempty"` // "" | "text" | "card"
	Title          string        `json:"title,omitempty"`
	Template       string        `json:"template,omitempty"`
	Text           string        `json:"text,omitempty"`
	FileName       string        `json:"file_name,omitempty"`
	FileDataBase64 string        `json:"file_data_base64,omitempty"`
}

// BotActionResult returns the outcome of executing a BotActionRequest.
type BotActionResult struct {
	ActionID  string `json:"action_id,omitempty"`
	OK        bool   `json:"ok"`
	BotID     string `json:"bot_id,omitempty"`
	MessageID string `json:"message_id,omitempty"`
	ReplyID   string `json:"reply_id,omitempty"`
	Error     string `json:"error,omitempty"`
}

// TokenUsage mirrors the usage object returned by headless or desktop agent runs.
type TokenUsage struct {
	InputTokens     int64 `json:"input_tokens"`
	OutputTokens    int64 `json:"output_tokens"`
	ThinkingTokens  int64 `json:"thinking_tokens"`
	CacheReadTokens int64 `json:"cache_read_tokens"`
	TotalTokens     int64 `json:"total_tokens"`
}

// TaskEventType classifies streaming updates emitted while an agent task executes.
type TaskEventType string

const (
	TaskEventSession  TaskEventType = "session"
	TaskEventProgress TaskEventType = "progress"
	TaskEventResult   TaskEventType = "result"
	TaskEventError    TaskEventType = "error"
)

// TaskEvent represents a single streaming or terminal event from an agent execution.
type TaskEvent struct {
	Type           TaskEventType `json:"type"`
	TaskID         string        `json:"task_id"`
	ConversationID string        `json:"conversation_id,omitempty"`
	Message        string        `json:"message,omitempty"`
	Response       string        `json:"response,omitempty"`
	Status         string        `json:"status,omitempty"`
	Error          string        `json:"error,omitempty"`
	DurationSec    float64       `json:"duration_sec,omitempty"`
	NumTurns       int           `json:"num_turns,omitempty"`
	Usage          *TokenUsage   `json:"usage,omitempty"`
}

// AgentStatus reports the runtime registration, capabilities, and load state of a configured agent.
type AgentStatus struct {
	AgentID            string    `json:"agent_id"`
	Driver             string    `json:"driver"`
	Transport          string    `json:"transport"`
	NodeID             string    `json:"node_id,omitempty"`
	SupportsLiveInject bool      `json:"supports_live_inject,omitempty"`
	Online             bool      `json:"online"`
	BusyCount          int       `json:"busy_count"`
	LastSeen           time.Time `json:"last_seen,omitempty"`
}
