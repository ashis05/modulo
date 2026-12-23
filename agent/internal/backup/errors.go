package backup

import (
	"errors"

	"github.com/ashis05/modulo/contracts"
)

// Error is a failure with a fixed code from contracts (BackupErr*). Its text is
// the code and nothing else, so it can be logged and stored as is.
type Error struct{ Code string }

func (e *Error) Error() string { return e.Code }

// Is lets errors.Is match two Errors by code.
func (e *Error) Is(target error) bool {
	t, ok := target.(*Error)
	return ok && t.Code == e.Code
}

func fail(code string) error { return &Error{Code: code} }

// CodeOf returns the fixed code for any error: an *Error's own, "timeout" for a
// deadline, "interrupted" for a cancelled context, otherwise "internal".
func CodeOf(err error) string {
	var e *Error
	switch {
	case err == nil:
		return ""
	case errors.As(err, &e):
		return e.Code
	case errors.Is(err, contextDeadline):
		return contracts.BackupErrTimeout
	case errors.Is(err, contextCanceled):
		return contracts.BackupErrInterrupted
	}
	return contracts.BackupErrInternal
}
