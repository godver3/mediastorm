package importer

import (
	"errors"
	"fmt"
)

// NonRetryableError represents an error that should not be retried
type NonRetryableError struct {
	message string
	cause   error
}

// Error implements the error interface
func (e *NonRetryableError) Error() string {
	if e.cause != nil {
		return fmt.Sprintf("%s: %v", e.message, e.cause)
	}
	return e.message
}

// Unwrap returns the underlying cause error for error unwrapping
func (e *NonRetryableError) Unwrap() error {
	return e.cause
}

// Is checks if the target error is a NonRetryableError
func (e *NonRetryableError) Is(target error) bool {
	_, ok := target.(*NonRetryableError)
	return ok
}

// NewNonRetryableError creates a new non-retryable error with a message and optional cause
func NewNonRetryableError(message string, cause error) error {
	return &NonRetryableError{
		message: message,
		cause:   cause,
	}
}

// IsNonRetryable checks if an error is non-retryable
func IsNonRetryable(err error) bool {
	if err == nil {
		return false
	}
	var nonRetryableErr *NonRetryableError
	return errors.As(err, &nonRetryableErr)
}

// ErrArticleUnavailable identifies releases whose sampled articles are absent
// from every configured provider. Callers can use this to permanently reject
// the release instead of repeatedly attempting to import it.
var ErrArticleUnavailable = errors.New("article not available from any provider")

// IsArticleUnavailable reports whether an import failed because its sampled
// articles were unavailable from every configured provider.
func IsArticleUnavailable(err error) bool {
	return errors.Is(err, ErrArticleUnavailable)
}
