package browser

import (
	"errors"
	"fmt"
)

// Error kinds are rendered by the browser tool as stable contract tokens:
//
//	browser_error: <kind>: <message>. Next: <next>
const (
	ErrNotStarted        = "not_started"
	ErrStaleRef          = "stale_ref"
	ErrElementNotFound   = "element_not_found"
	ErrHostNotAllowed    = "host_not_allowed"
	ErrFileURLNotAllowed = "file_url_not_allowed"
	ErrLaunchFailed      = "launch_failed"
	ErrMissingDependency = "missing_dependency"
	ErrTimeout           = "timeout"
	ErrInvalidAction     = "invalid_action"
	ErrPageClosed        = "page_closed"
)

// Error is a browser failure with a machine-readable kind and a suggested
// next action for the model.
type Error struct {
	Kind    string
	Message string
	Next    string
}

func (e *Error) Error() string {
	if e.Next == "" {
		return fmt.Sprintf("%s: %s", e.Kind, e.Message)
	}
	return fmt.Sprintf("%s: %s. Next: %s", e.Kind, e.Message, e.Next)
}

func newError(kind, message, next string) *Error {
	return &Error{Kind: kind, Message: message, Next: next}
}

// NewNotStarted reports that the session has no browser right now. The state is
// process-local, so this also happens after an idle reap or a server restart.
func NewNotStarted() *Error {
	return newError(ErrNotStarted, "no browser is running for this session (it was closed, idle-reaped, or the server restarted)", "call action=start first")
}

// NewElementNotFound reports a selector that matched nothing after the
// lookup window; unlike a timeout it will not match by waiting longer.
func NewElementNotFound(selector string) *Error {
	if len(selector) > 160 {
		selector = selector[:160] + "…"
	}
	return newError(ErrElementNotFound, fmt.Sprintf("no element matched selector %q", selector), "call action=snapshot again, or wait for the element with action=wait")
}

// NewInvalidAction reports an unknown or incomplete action.
func NewInvalidAction(action string) *Error {
	return newError(ErrInvalidAction, "unknown action "+action, "use start/status/navigate/snapshot/click/type/press/scroll/wait/screenshot/evaluate/console/network/close")
}

// AsError extracts a browser Error from err.
func AsError(err error) (*Error, bool) {
	var be *Error
	if errors.As(err, &be) {
		return be, true
	}
	return nil, false
}
