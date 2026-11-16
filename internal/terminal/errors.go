package terminal

import "errors"

// Sentinel errors carry the stable "[terminal:<code>]" prefix the desktop
// branches on (see docs/terminal-management-plan.md §6.7). The HTTP layer
// maps them to status codes in handleError, the same way backend.Err* are
// mapped, so the message text may change without breaking clients.
var (
	// ErrDisabled is returned when options.terminal_enabled is false.
	ErrDisabled = errors.New("[terminal:disabled] terminal is disabled by options.terminal_enabled")
	// ErrNotFound means the terminal id is unknown or was already reaped.
	ErrNotFound = errors.New("[terminal:not_found] terminal not found")
	// ErrLimit means a session quota (per workspace or total) was reached.
	ErrLimit = errors.New("[terminal:limit] terminal session limit reached")
	// ErrJobNotFound means the background shell job id is unknown.
	ErrJobNotFound = errors.New("[shelljob:not_found] shell job not found")

	// ErrTargetInvalid means the create request kind/target_id combination is
	// invalid, or a resolved target cannot be used.
	ErrTargetInvalid = errors.New("[terminal:target_invalid] invalid terminal target")
	// ErrTargetsInvalid means the target file cannot be parsed or fails
	// validation. It maps to 500 because the operator must fix the file.
	ErrTargetsInvalid = errors.New("[terminal:targets_invalid] terminal target configuration is invalid")
	// ErrTargetDisabled means the target exists but disabled=true.
	ErrTargetDisabled = errors.New("[terminal:target_disabled] terminal target is disabled")
	// ErrTargetNotFound means no target with the requested id exists.
	ErrTargetNotFound = errors.New("[terminal:target_not_found] terminal target not found")

	// ErrSSHDial means the TCP/SSH handshake to the target failed.
	ErrSSHDial = errors.New("[terminal:ssh_dial] cannot connect to the SSH target")
	// ErrSSHAuth means SSH authentication or local key loading failed.
	ErrSSHAuth = errors.New("[terminal:ssh_auth] SSH authentication failed")
	// ErrSSHHostKey means the target host key did not verify.
	ErrSSHHostKey = errors.New("[terminal:ssh_hostkey] SSH host key verification failed")
	// ErrPTYStart means the server-local pseudo-terminal or its shell could
	// not be started.
	ErrPTYStart = errors.New("[terminal:pty_start] cannot start the local terminal")

	// ErrReadOnly means the client is not the session controller.
	ErrReadOnly = errors.New("[terminal:readonly] terminal is controlled by another client")
	// ErrClosed means the session is closing and rejects new input.
	ErrClosed = errors.New("[terminal:closed] terminal is closing")
	// ErrInputInvalid means the input payload cannot be decoded.
	ErrInputInvalid = errors.New("[terminal:input_invalid] invalid terminal input")
	// ErrInputTooLarge means one input request exceeded the per-request cap.
	ErrInputTooLarge = errors.New("[terminal:input_too_large] terminal input is too large")
	// ErrInputOverflow means the session input queue is full.
	ErrInputOverflow = errors.New("[terminal:input_overflow] terminal input queue is full")
	// ErrResizeInvalid means cols/rows are outside the accepted range.
	ErrResizeInvalid = errors.New("[terminal:resize_invalid] invalid terminal size")
)
