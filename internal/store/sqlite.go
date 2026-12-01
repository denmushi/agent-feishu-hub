package store

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/denmushi/agent-feishu-hub/internal/model"
	_ "modernc.org/sqlite"
)

var ErrNotFound = errors.New("record_not_found")

// RequestRecord represents a persisted incoming Feishu request and its execution state.
type RequestRecord struct {
	ID              int64               `json:"id"`
	RequestID       string              `json:"request_id"`
	TraceID         string              `json:"trace_id"`
	BotID           string              `json:"bot_id"`
	SourceKey       string              `json:"source_key"`
	SourceType      model.SourceType    `json:"source_type"`
	ChatID          string              `json:"chat_id"`
	MessageID       string              `json:"message_id"`
	SenderOpenID    string              `json:"sender_open_id"`
	SessionKey      string              `json:"session_key"`
	AgentID         string              `json:"agent_id"`
	Status          model.RequestStatus `json:"status"`
	RawEventJSON    string              `json:"raw_event_json,omitempty"`
	DispatchJSON    string              `json:"dispatch_json,omitempty"`
	ConversationID  string              `json:"conversation_id,omitempty"`
	ReplyMessageID  string              `json:"reply_message_id,omitempty"`
	ResponsePreview string              `json:"response_preview,omitempty"`
	ErrorText       string              `json:"error_text,omitempty"`
	DurationMS      int64               `json:"duration_ms,omitempty"`
	Usage           *model.TokenUsage   `json:"usage,omitempty"`
	CreatedAt       int64               `json:"created_at"`
	UpdatedAt       int64               `json:"updated_at"`
}

// SessionRecord stores sticky routing and conversation state for a Feishu thread/chat/comment.
type SessionRecord struct {
	SessionKey     string          `json:"session_key"`
	BotID          string          `json:"bot_id"`
	AgentID        string          `json:"agent_id"`
	ConversationID string          `json:"conversation_id"`
	ReplyMode      model.ReplyMode `json:"reply_mode"`
	ReplyChatID    string          `json:"reply_chat_id"`
	ReplyMessageID string          `json:"reply_message_id"`
	UpdatedAt      int64           `json:"updated_at"`
}

// MessageLink maps an outbound bot message ID back to the session, trace, and worker it belongs to.
type MessageLink struct {
	FeishuMessageID string `json:"feishu_message_id"`
	SessionKey      string `json:"session_key"`
	AgentID         string `json:"agent_id"`
	TraceID         string `json:"trace_id"`
	WorkerID        string `json:"worker_id,omitempty"`
	CreatedAt       int64  `json:"created_at"`
}

// StatusSummary reports aggregate request counts by status.
type StatusSummary struct {
	TotalRequests int64            `json:"total_requests"`
	TotalSessions int64            `json:"total_sessions"`
	ByStatus      map[string]int64 `json:"by_status"`
}

// Store wraps SQLite persistence for requests, sessions, and outbound message links.
type Store struct {
	db *sql.DB
}

// Open opens (or creates) the SQLite database at dbPath with WAL mode, foreign keys, and schema migrations.
func Open(dbPath string) (*Store, error) {
	if err := os.MkdirAll(filepath.Dir(dbPath), 0o700); err != nil {
		return nil, fmt.Errorf("create db dir: %w", err)
	}
	dsn := dbPath + "?_pragma=journal_mode(WAL)&_pragma=synchronous(FULL)&_pragma=foreign_keys(ON)&_pragma=busy_timeout(5000)"
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, fmt.Errorf("open sqlite: %w", err)
	}
	db.SetMaxOpenConns(1)
	db.SetMaxIdleConns(1)

	s := &Store{db: db}
	if err := s.migrate(); err != nil {
		_ = db.Close()
		return nil, err
	}
	return s, nil
}

// Close closes the underlying SQLite connection.
func (s *Store) Close() error {
	if s == nil || s.db == nil {
		return nil
	}
	return s.db.Close()
}

func (s *Store) migrate() error {
	const schema = `
CREATE TABLE IF NOT EXISTS requests (
	id INTEGER PRIMARY KEY AUTOINCREMENT,
	request_id TEXT NOT NULL UNIQUE,
	trace_id TEXT UNIQUE,
	bot_id TEXT NOT NULL DEFAULT '',
	source_key TEXT NOT NULL UNIQUE,
	source_type TEXT NOT NULL,
	chat_id TEXT NOT NULL DEFAULT '',
	message_id TEXT NOT NULL DEFAULT '',
	sender_open_id TEXT NOT NULL DEFAULT '',
	session_key TEXT NOT NULL DEFAULT '',
	agent_id TEXT NOT NULL DEFAULT '',
	status TEXT NOT NULL,
	raw_event_json TEXT NOT NULL,
	dispatch_json TEXT NOT NULL DEFAULT '',
	conversation_id TEXT NOT NULL DEFAULT '',
	reply_message_id TEXT NOT NULL DEFAULT '',
	response_preview TEXT NOT NULL DEFAULT '',
	error_text TEXT NOT NULL DEFAULT '',
	duration_ms INTEGER NOT NULL DEFAULT 0,
	usage_json TEXT NOT NULL DEFAULT '',
	created_at INTEGER NOT NULL,
	updated_at INTEGER NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_requests_status_id ON requests(status, id);
CREATE INDEX IF NOT EXISTS idx_requests_agent_status ON requests(agent_id, status, id);

CREATE TABLE IF NOT EXISTS sessions (
	session_key TEXT PRIMARY KEY,
	bot_id TEXT NOT NULL DEFAULT '',
	agent_id TEXT NOT NULL,
	conversation_id TEXT NOT NULL DEFAULT '',
	reply_mode TEXT NOT NULL DEFAULT '',
	reply_chat_id TEXT NOT NULL DEFAULT '',
	reply_message_id TEXT NOT NULL DEFAULT '',
	updated_at INTEGER NOT NULL
);

CREATE TABLE IF NOT EXISTS message_links (
	feishu_message_id TEXT PRIMARY KEY,
	session_key TEXT NOT NULL,
	agent_id TEXT NOT NULL,
	trace_id TEXT NOT NULL,
	worker_id TEXT NOT NULL DEFAULT '',
	created_at INTEGER NOT NULL
);
`
	if _, err := s.db.Exec(schema); err != nil {
		return fmt.Errorf("migrate sqlite schema: %w", err)
	}
	if err := s.ensureColumn("requests", "bot_id", "TEXT NOT NULL DEFAULT ''"); err != nil {
		return err
	}
	if err := s.ensureColumn("sessions", "bot_id", "TEXT NOT NULL DEFAULT ''"); err != nil {
		return err
	}
	if err := s.ensureColumn("message_links", "worker_id", "TEXT NOT NULL DEFAULT ''"); err != nil {
		return err
	}
	return nil
}

func (s *Store) ensureColumn(table, column, colDef string) error {
	rows, err := s.db.Query(fmt.Sprintf(`PRAGMA table_info(%s)`, table))
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var (
			cid        int
			name, ctype string
			notnull    int
			dflt       sql.NullString
			pk         int
		)
		if err := rows.Scan(&cid, &name, &ctype, &notnull, &dflt, &pk); err != nil {
			return err
		}
		if name == column {
			return nil
		}
	}
	if err := rows.Err(); err != nil {
		return err
	}
	_, err = s.db.Exec(fmt.Sprintf(`ALTER TABLE %s ADD COLUMN %s %s`, table, column, colDef))
	return err
}

// EnqueueIncoming persists an incoming event idempotently by source_key and allocates FS-xxxxxx trace IDs.
func (s *Store) EnqueueIncoming(ctx context.Context, ev model.IncomingEvent, rawJSON []byte) (RequestRecord, bool, error) {
	now := time.Now().UnixMilli()
	reqID := newRequestUUID()
	rawStr := string(rawJSON)
	if rawStr == "" {
		b, _ := json.Marshal(ev)
		rawStr = string(b)
	}
	botID := ev.BotID
	if botID == "" {
		botID = "default"
	}

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return RequestRecord{}, false, err
	}
	defer func() { _ = tx.Rollback() }()

	res, err := tx.ExecContext(ctx, `
		INSERT OR IGNORE INTO requests (
			request_id, bot_id, source_key, source_type, chat_id, message_id, sender_open_id,
			status, raw_event_json, created_at, updated_at
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
	`, reqID, botID, ev.SourceKey, string(ev.SourceType), ev.ChatID, ev.MessageID, ev.SenderOpenID,
		string(model.StatusPending), rawStr, now, now)
	if err != nil {
		return RequestRecord{}, false, err
	}
	rows, err := res.RowsAffected()
	if err != nil {
		return RequestRecord{}, false, err
	}
	inserted := rows > 0
	if inserted {
		lastID, err := res.LastInsertId()
		if err != nil {
			return RequestRecord{}, false, err
		}
		traceID := fmt.Sprintf("FS-%06d", lastID)
		if _, err := tx.ExecContext(ctx, `UPDATE requests SET trace_id = ? WHERE id = ?`, traceID, lastID); err != nil {
			return RequestRecord{}, false, err
		}
	}

	rec, err := getRequestByQuery(ctx, tx, `WHERE source_key = ?`, ev.SourceKey)
	if err != nil {
		return RequestRecord{}, false, err
	}
	if err := tx.Commit(); err != nil {
		return RequestRecord{}, false, err
	}
	return rec, inserted, nil
}

// RequeueInterrupted resets previously interrupted "running" tasks back to "pending" on startup.
func (s *Store) RequeueInterrupted(ctx context.Context) (int64, error) {
	res, err := s.db.ExecContext(ctx, `
		UPDATE requests SET status = ?, updated_at = ? WHERE status = ?
	`, string(model.StatusPending), time.Now().UnixMilli(), string(model.StatusRunning))
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}

// MarkRunning transitions a request to running and stores routing metadata.
func (s *Store) MarkRunning(ctx context.Context, traceID, sessionKey, agentID, dispatchJSON string) error {
	_, err := s.db.ExecContext(ctx, `
		UPDATE requests
		SET status = ?, session_key = ?, agent_id = ?, dispatch_json = ?, error_text = '', updated_at = ?
		WHERE trace_id = ?
	`, string(model.StatusRunning), sessionKey, agentID, dispatchJSON, time.Now().UnixMilli(), traceID)
	return err
}

// MarkQueuedOffline marks a request as queued waiting for an offline agent to reconnect.
func (s *Store) MarkQueuedOffline(ctx context.Context, traceID, sessionKey, agentID, dispatchJSON string) error {
	_, err := s.db.ExecContext(ctx, `
		UPDATE requests
		SET status = ?, session_key = ?, agent_id = ?, dispatch_json = ?, updated_at = ?
		WHERE trace_id = ?
	`, string(model.StatusQueuedOffline), sessionKey, agentID, dispatchJSON, time.Now().UnixMilli(), traceID)
	return err
}

// UpdateRequestConversation records the conversation_id discovered during execution.
func (s *Store) UpdateRequestConversation(ctx context.Context, traceID, conversationID string) error {
	_, err := s.db.ExecContext(ctx, `
		UPDATE requests SET conversation_id = ?, updated_at = ? WHERE trace_id = ?
	`, conversationID, time.Now().UnixMilli(), traceID)
	return err
}

// MarkDispatched marks a request as asynchronously dispatched to the downstream agent/manager.
func (s *Store) MarkDispatched(ctx context.Context, traceID, conversationID string, durationMS int64) error {
	_, err := s.db.ExecContext(ctx, `
		UPDATE requests
		SET status = ?, conversation_id = COALESCE(NULLIF(?, ''), conversation_id),
		    error_text = '', duration_ms = ?, updated_at = ?
		WHERE trace_id = ?
	`, string(model.StatusDispatched), conversationID, durationMS, time.Now().UnixMilli(), traceID)
	return err
}

// RecordBotReply records an outbound bot message ID and preview on traceID without mutating terminal status.
func (s *Store) RecordBotReply(ctx context.Context, traceID, sentMsgID, preview string) error {
	traceID = strings.TrimSpace(traceID)
	if traceID == "" {
		return nil
	}
	preview = truncatePreview(preview, 400)
	_, err := s.db.ExecContext(ctx, `
		UPDATE requests
		SET reply_message_id = COALESCE(NULLIF(?, ''), reply_message_id),
		    response_preview = CASE WHEN ? != '' THEN ? ELSE response_preview END,
		    updated_at = ?
		WHERE trace_id = ?
	`, sentMsgID, preview, preview, time.Now().UnixMilli(), traceID)
	return err
}

// MarkCompleted marks a request as completed along with response preview, reply ID, and usage.
func (s *Store) MarkCompleted(ctx context.Context, traceID, conversationID, replyMsgID, preview string, durationMS int64, usage *model.TokenUsage) error {
	usageJSON := ""
	if usage != nil {
		if b, err := json.Marshal(usage); err == nil {
			usageJSON = string(b)
		}
	}
	preview = truncatePreview(preview, 400)
	_, err := s.db.ExecContext(ctx, `
		UPDATE requests
		SET status = ?, conversation_id = COALESCE(NULLIF(?, ''), conversation_id),
		    reply_message_id = ?, response_preview = ?, error_text = '',
		    duration_ms = ?, usage_json = ?, updated_at = ?
		WHERE trace_id = ?
	`, string(model.StatusCompleted), conversationID, replyMsgID, preview, durationMS, usageJSON, time.Now().UnixMilli(), traceID)
	return err
}

func truncatePreview(text string, maxRunes int) string {
	text = strings.TrimSpace(text)
	if maxRunes <= 0 {
		return text
	}
	r := []rune(text)
	if len(r) > maxRunes {
		return string(r[:maxRunes]) + "..."
	}
	return text
}

// MarkTerminalError marks a request as failed or canceled.
func (s *Store) MarkTerminalError(ctx context.Context, traceID string, status model.RequestStatus, errText string, durationMS int64) error {
	_, err := s.db.ExecContext(ctx, `
		UPDATE requests
		SET status = ?, error_text = ?, duration_ms = ?, updated_at = ?
		WHERE trace_id = ?
	`, string(status), errText, durationMS, time.Now().UnixMilli(), traceID)
	return err
}

// GetRequest looks up a request by trace_id (e.g. FS-000001) or request_id UUID.
func (s *Store) GetRequest(ctx context.Context, id string) (RequestRecord, error) {
	id = strings.TrimSpace(id)
	return getRequestByQuery(ctx, s.db, `WHERE trace_id = ? OR request_id = ?`, id, id)
}

// ListByStatus returns requests matching any of the provided statuses ordered oldest-first.
func (s *Store) ListByStatus(ctx context.Context, statuses ...model.RequestStatus) ([]RequestRecord, error) {
	if len(statuses) == 0 {
		return nil, nil
	}
	placeholders := make([]string, len(statuses))
	args := make([]any, len(statuses))
	for i, st := range statuses {
		placeholders[i] = "?"
		args[i] = string(st)
	}
	q := fmt.Sprintf(`%s WHERE status IN (%s) ORDER BY id ASC`, requestSelectColumns, strings.Join(placeholders, ","))
	rows, err := s.db.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return scanRequestRows(rows)
}

// ListQueuedForAgent returns all queued_offline requests assigned to agentID ordered oldest-first.
func (s *Store) ListQueuedForAgent(ctx context.Context, agentID string) ([]RequestRecord, error) {
	rows, err := s.db.QueryContext(ctx, requestSelectColumns+` WHERE status = ? AND agent_id = ? ORDER BY id ASC`, string(model.StatusQueuedOffline), agentID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return scanRequestRows(rows)
}

// ListRecentRequests returns the newest N requests.
func (s *Store) ListRecentRequests(ctx context.Context, limit int) ([]RequestRecord, error) {
	if limit <= 0 {
		limit = 20
	}
	rows, err := s.db.QueryContext(ctx, requestSelectColumns+` ORDER BY id DESC LIMIT ?`, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return scanRequestRows(rows)
}

// GetSession returns the stored session mapping for sessionKey.
func (s *Store) GetSession(ctx context.Context, sessionKey string) (SessionRecord, bool, error) {
	var rec SessionRecord
	var replyMode string
	err := s.db.QueryRowContext(ctx, `
		SELECT session_key, bot_id, agent_id, conversation_id, reply_mode, reply_chat_id, reply_message_id, updated_at
		FROM sessions WHERE session_key = ?
	`, sessionKey).Scan(&rec.SessionKey, &rec.BotID, &rec.AgentID, &rec.ConversationID, &replyMode, &rec.ReplyChatID, &rec.ReplyMessageID, &rec.UpdatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return SessionRecord{}, false, nil
	}
	if err != nil {
		return SessionRecord{}, false, err
	}
	rec.ReplyMode = model.ReplyMode(replyMode)
	return rec, true, nil
}

// UpsertSession creates or updates sticky session state.
func (s *Store) UpsertSession(ctx context.Context, rec SessionRecord) error {
	if rec.UpdatedAt == 0 {
		rec.UpdatedAt = time.Now().UnixMilli()
	}
	if rec.BotID == "" {
		rec.BotID = "default"
	}
	_, err := s.db.ExecContext(ctx, `
		INSERT INTO sessions (session_key, bot_id, agent_id, conversation_id, reply_mode, reply_chat_id, reply_message_id, updated_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(session_key) DO UPDATE SET
			bot_id = CASE WHEN excluded.bot_id != '' THEN excluded.bot_id ELSE sessions.bot_id END,
			agent_id = excluded.agent_id,
			conversation_id = CASE WHEN excluded.conversation_id != '' THEN excluded.conversation_id ELSE sessions.conversation_id END,
			reply_mode = CASE WHEN excluded.reply_mode != '' THEN excluded.reply_mode ELSE sessions.reply_mode END,
			reply_chat_id = CASE WHEN excluded.reply_chat_id != '' THEN excluded.reply_chat_id ELSE sessions.reply_chat_id END,
			reply_message_id = CASE WHEN excluded.reply_message_id != '' THEN excluded.reply_message_id ELSE sessions.reply_message_id END,
			updated_at = excluded.updated_at
	`, rec.SessionKey, rec.BotID, rec.AgentID, rec.ConversationID, string(rec.ReplyMode), rec.ReplyChatID, rec.ReplyMessageID, rec.UpdatedAt)
	return err
}

// DeleteSession clears a sticky session so the next turn starts a fresh conversation.
func (s *Store) DeleteSession(ctx context.Context, sessionKey string) error {
	_, err := s.db.ExecContext(ctx, `DELETE FROM sessions WHERE session_key = ?`, sessionKey)
	return err
}

// SaveMessageLink associates a sent Feishu message ID with its logical session, trace, and worker for reply follow-ups.
func (s *Store) SaveMessageLink(ctx context.Context, feishuMsgID, sessionKey, agentID, traceID, workerID string) error {
	if strings.TrimSpace(feishuMsgID) == "" {
		return nil
	}
	_, err := s.db.ExecContext(ctx, `
		INSERT OR REPLACE INTO message_links (feishu_message_id, session_key, agent_id, trace_id, worker_id, created_at)
		VALUES (?, ?, ?, ?, ?, ?)
	`, feishuMsgID, sessionKey, agentID, traceID, workerID, time.Now().UnixMilli())
	return err
}

// GetMessageLink looks up the session and worker context associated with an outbound Feishu message ID.
func (s *Store) GetMessageLink(ctx context.Context, feishuMsgID string) (MessageLink, bool, error) {
	if feishuMsgID == "" {
		return MessageLink{}, false, nil
	}
	var link MessageLink
	err := s.db.QueryRowContext(ctx, `
		SELECT feishu_message_id, session_key, agent_id, trace_id, worker_id, created_at
		FROM message_links WHERE feishu_message_id = ?
	`, feishuMsgID).Scan(&link.FeishuMessageID, &link.SessionKey, &link.AgentID, &link.TraceID, &link.WorkerID, &link.CreatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return MessageLink{}, false, nil
	}
	if err != nil {
		return MessageLink{}, false, err
	}
	return link, true, nil
}

// Summary returns aggregate counts for CLI status diagnostics.
func (s *Store) Summary(ctx context.Context) (StatusSummary, error) {
	out := StatusSummary{ByStatus: make(map[string]int64)}
	rows, err := s.db.QueryContext(ctx, `SELECT status, COUNT(*) FROM requests GROUP BY status`)
	if err != nil {
		return out, err
	}
	defer rows.Close()
	for rows.Next() {
		var status string
		var cnt int64
		if err := rows.Scan(&status, &cnt); err != nil {
			return out, err
		}
		out.ByStatus[status] = cnt
		out.TotalRequests += cnt
	}
	if err := rows.Err(); err != nil {
		return out, err
	}
	if err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM sessions`).Scan(&out.TotalSessions); err != nil {
		return out, err
	}
	return out, nil
}

const requestSelectColumns = `
SELECT id, request_id, COALESCE(trace_id, ''), bot_id, source_key, source_type, chat_id, message_id,
       sender_open_id, session_key, agent_id, status, raw_event_json, dispatch_json,
       conversation_id, reply_message_id, response_preview, error_text, duration_ms,
       usage_json, created_at, updated_at
FROM requests`

type rowQuerier interface {
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}

func getRequestByQuery(ctx context.Context, q rowQuerier, where string, args ...any) (RequestRecord, error) {
	row := q.QueryRowContext(ctx, requestSelectColumns+" "+where, args...)
	rec, err := scanRequestRow(row)
	if errors.Is(err, sql.ErrNoRows) {
		return RequestRecord{}, ErrNotFound
	}
	return rec, err
}

type rowScanner interface {
	Scan(dest ...any) error
}

func scanRequestRow(s rowScanner) (RequestRecord, error) {
	var rec RequestRecord
	var sourceType, status, usageJSON string
	err := s.Scan(
		&rec.ID, &rec.RequestID, &rec.TraceID, &rec.BotID, &rec.SourceKey, &sourceType, &rec.ChatID, &rec.MessageID,
		&rec.SenderOpenID, &rec.SessionKey, &rec.AgentID, &status, &rec.RawEventJSON, &rec.DispatchJSON,
		&rec.ConversationID, &rec.ReplyMessageID, &rec.ResponsePreview, &rec.ErrorText, &rec.DurationMS,
		&usageJSON, &rec.CreatedAt, &rec.UpdatedAt,
	)
	if err != nil {
		return RequestRecord{}, err
	}
	rec.SourceType = model.SourceType(sourceType)
	rec.Status = model.RequestStatus(status)
	if usageJSON != "" {
		var u model.TokenUsage
		if json.Unmarshal([]byte(usageJSON), &u) == nil {
			rec.Usage = &u
		}
	}
	return rec, nil
}

func scanRequestRows(rows *sql.Rows) ([]RequestRecord, error) {
	var out []RequestRecord
	for rows.Next() {
		rec, err := scanRequestRow(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, rec)
	}
	return out, rows.Err()
}

func newRequestUUID() string {
	var b [16]byte
	_, _ = rand.Read(b[:])
	b[6] = (b[6] & 0x0f) | 0x40
	b[8] = (b[8] & 0x3f) | 0x80
	raw := hex.EncodeToString(b[:])
	return fmt.Sprintf("%s-%s-%s-%s-%s", raw[:8], raw[8:12], raw[12:16], raw[16:20], raw[20:32])
}
