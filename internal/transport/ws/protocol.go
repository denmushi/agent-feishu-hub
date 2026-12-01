package ws

import "github.com/denmushi/agent-feishu-hub/internal/model"

const (
	TypeRegister        = "register"
	TypeRegistered      = "registered"
	TypeHeartbeat       = "heartbeat"
	TypeDispatch        = "dispatch"
	TypeTaskEvent       = "task_event"
	TypeCancel          = "cancel"
	TypeBotAction       = "bot_action"
	TypeBotActionResult = "bot_action_result"
)

// Envelope is the JSON WebSocket frame exchanged between Hub and remote Agent nodes.
type Envelope struct {
	Type            string                  `json:"type"`
	NodeID          string                  `json:"node_id,omitempty"`
	Agents          []AgentInfo             `json:"agents,omitempty"`
	Accepted        []string                `json:"accepted,omitempty"`
	Rejected        map[string]string       `json:"rejected,omitempty"`
	Task            *model.DispatchTask     `json:"task,omitempty"`
	Event           *model.TaskEvent        `json:"event,omitempty"`
	TaskID          string                  `json:"task_id,omitempty"`
	BotAction       *model.BotActionRequest `json:"bot_action,omitempty"`
	BotActionResult *model.BotActionResult  `json:"bot_action_result,omitempty"`
	Timestamp       int64                   `json:"timestamp,omitempty"`
}

// AgentInfo advertises one locally hosted agent to the Hub upon WebSocket registration.
type AgentInfo struct {
	AgentID            string `json:"agent_id"`
	Driver             string `json:"driver"`
	SupportsLiveInject bool   `json:"supports_live_inject,omitempty"`
}
