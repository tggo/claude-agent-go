package claudecli

import (
	"fmt"
	"testing"
)

func TestAuthFailure(t *testing.T) {
	for _, c := range []struct {
		line   string
		status int
		ok     bool
	}{
		{`{"type":"system","subtype":"api_retry","attempt":1,"error_status":401,"error":"authentication_failed"}`, 401, true},
		{`{"type":"system","subtype":"api_retry","error_status":403}`, 403, true},
		{`{"type":"system","subtype":"api_retry","error_status":529}`, 0, false},
		{`{"type":"system","subtype":"api_retry","error_status":"401"}`, 0, false},
		{`{"type":"system","subtype":"init","error_status":401}`, 0, false},
		{`{"type":"result","subtype":"api_retry","error_status":401}`, 0, false},
	} {
		st, ok := ParseStreamLine([]byte(c.line)).AuthFailure()
		if st != c.status || ok != c.ok {
			t.Errorf("%s: got %d %v", c.line, st, ok)
		}
	}
}

func TestAuthError(t *testing.T) {
	err := fmt.Errorf("wrap: %w", &AuthError{Status: 401, SessionID: "s"})
	e, ok := IsAuthError(err)
	if !ok || e.Status != 401 || e.Error() == "" {
		t.Fatalf("%v %v", e, ok)
	}
	if _, ok := IsAuthError(fmt.Errorf("other")); ok {
		t.Fatal("false positive")
	}
}
