package garage

import (
	"errors"
	"fmt"

	"github.com/ashis05/modulo/contracts"
)

// Kind is what went wrong, mapped from the HTTP status and Garage's error code.
type Kind int

const (
	// KindUnavailable: Garage is down, not configured, has no layout yet or answered 5xx.
	KindUnavailable Kind = iota + 1
	// KindUnauthorized: the admin token was refused (401 or 403).
	KindUnauthorized
	// KindNotFound: no such bucket or key (404).
	KindNotFound
	// KindConflict: the id exists (409 KeyAlreadyExists, a deleted id too) or an alias is taken.
	KindConflict
	// KindBucketNotEmpty: DeleteBucket on a bucket that still holds objects.
	KindBucketNotEmpty
	// KindBadRequest: Garage refused the input (400).
	KindBadRequest
	// KindQuota: an S3 write was refused because the bucket quota is reached.
	KindQuota
	// KindTooLarge: a response was bigger than the client reads.
	KindTooLarge
)

func (k Kind) String() string {
	switch k {
	case KindUnavailable:
		return "unavailable"
	case KindUnauthorized:
		return "unauthorized"
	case KindNotFound:
		return "not_found"
	case KindConflict:
		return "conflict"
	case KindBucketNotEmpty:
		return "bucket_not_empty"
	case KindBadRequest:
		return "bad_request"
	case KindQuota:
		return "quota"
	case KindTooLarge:
		return "too_large"
	}
	return "unknown"
}

// Error is every failure of this package. It carries the operation name, a Kind
// and the HTTP status. It never carries Garage's message, body, a key or the token.
type Error struct {
	Op     string
	Kind   Kind
	Status int
	// cause is only ever a context error (so errors.Is(err, context.Canceled) works).
	cause error
}

func (e *Error) Error() string {
	if e.Status != 0 {
		return fmt.Sprintf("garage %s: %s (HTTP %d)", e.Op, e.Kind, e.Status)
	}
	return fmt.Sprintf("garage %s: %s", e.Op, e.Kind)
}

func (e *Error) Unwrap() error { return e.cause }

// Code is the fixed code a crate job or request records for this failure (the
// contracts.CrateErr* constants). It is never Garage's text.
func (e *Error) Code() string {
	switch e.Kind {
	case KindNotFound:
		return contracts.CrateErrNotFound
	case KindConflict, KindBucketNotEmpty:
		return contracts.CrateErrRefused
	case KindBadRequest:
		return contracts.CrateErrBadRequest
	case KindQuota:
		return contracts.CrateErrQuotaExceeded
	case KindTooLarge:
		return contracts.CrateErrTooLarge
	}
	return contracts.CrateErrGarageUnavailable
}

// IsKind reports whether err is (or wraps) an *Error of this Kind.
func IsKind(err error, k Kind) bool {
	var e *Error
	return errors.As(err, &e) && e.Kind == k
}

// IsNotFound, IsConflict and IsUnavailable are the common checks.
func IsNotFound(err error) bool    { return IsKind(err, KindNotFound) }
func IsConflict(err error) bool    { return IsKind(err, KindConflict) }
func IsUnavailable(err error) bool { return IsKind(err, KindUnavailable) }

// CodeOf returns the fixed crate error code for any error from this package, or
// contracts.CrateErrGarageUnavailable for anything else.
func CodeOf(err error) string {
	var e *Error
	if errors.As(err, &e) {
		return e.Code()
	}
	return contracts.CrateErrGarageUnavailable
}
