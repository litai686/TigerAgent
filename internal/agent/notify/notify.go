package notify

type Type string

const (
	TypeAgentFinished Type = "agent_finished"
	TypeAgentError    Type = "error"
	TypeAgentThinking Type = "thinking"
)

type Notification struct {
	SessionID    string
	SessionTitle string
	Type         Type
	ProviderID   string
	RunID        string
	Message      string
}

type RunComplete struct {
	SessionID       string
	RunID           string
	MessageID       string
	Text            string
	Error           string
	Cancelled       bool
	EmptyOutput     bool
	IncompleteTodos int
}
