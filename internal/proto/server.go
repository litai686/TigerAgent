package proto

const (
	ServerControlShutdown       = "shutdown"
	ServerControlShutdownIfIdle = "shutdown_if_idle"
)

type ServerControl struct {
	Command string `json:"command"`
}
