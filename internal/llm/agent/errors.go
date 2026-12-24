package llmagent

import "fmt"

// Error is a custom error type, mirroring charm.land/fantasy.Error. tigerAgent only
// uses it via errors.As in error presentation, so the shape (Message/Title/
// Cause) is what matters for call-site compatibility.
type Error struct {
	Message string
	Title   string
	Cause   error
}

func (err *Error) Error() string {
	if err.Title == "" {
		return err.Message
	}
	return fmt.Sprintf("%s: %s", err.Title, err.Message)
}

func (err Error) Unwrap() error {
	return err.Cause
}
