package claudecli

import (
	"encoding/json"
	"errors"
	"fmt"
)

// AuthFailure reports whether this is a system/api_retry event for a 401 or
// 403: the CLI retries those like any API error (10 attempts with backoff,
// minutes in total), but a bad key does not get better. The status is
// returned so the caller can stop the run at once with an AuthError.
func (e *StreamEvent) AuthFailure() (status int, ok bool) {
	if e.Type != "system" || e.Subtype != "api_retry" {
		return 0, false
	}
	var r struct {
		Status int `json:"error_status"`
	}
	if json.Unmarshal(e.Raw, &r) != nil || (r.Status != 401 && r.Status != 403) {
		return 0, false
	}
	return r.Status, true
}

// AuthError is returned when the API rejected the credentials (401/403) and
// the run was stopped instead of waiting out the CLI's retries. Not retryable.
type AuthError struct {
	Status    int
	SessionID string
}

func (e *AuthError) Error() string {
	return fmt.Sprintf("claude cli: API rejected the credentials (HTTP %d); check the key or the gateway route", e.Status)
}

// IsAuthError reports whether err is (or wraps) an AuthError, and returns it.
func IsAuthError(err error) (*AuthError, bool) {
	var e *AuthError
	if errors.As(err, &e) {
		return e, true
	}
	return nil, false
}
