package terminal

// Event kinds published on the workspace event stream.
const (
	EventOutput = "output"
	EventState  = "state"
)

// Event is one terminal update. Output events carry one retained chunk and
// are best-effort; state events describe open/exited/disconnected transitions
// and are reconciled by the client's list/output polling as well.
type Event struct {
	TerminalID string
	Kind       Kind
	Event      string
	Chunk      *Chunk
	State      string
	ExitCode   *int
	Message    string
}
