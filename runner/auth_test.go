package runner

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/tggo/claude-agent-go/claudecli"
)

func TestRunStreamStopsOnAuthRetry(t *testing.T) {
	// The real CLI retries a 401 ten times over minutes; the run must end at
	// the first api_retry for 401.
	bin := shFake(t, initLine+"\n"+
		`echo '{"type":"system","subtype":"api_retry","attempt":1,"error_status":401,"error":"authentication_failed","session_id":"sess-x"}'`+
		"\nsleep 20\n"+`echo '{"type":"result","result":"late"}'`)
	r := New(WithBinary(bin), WithTimeout(30*time.Second))
	start := time.Now()
	res, err := r.RunStream(context.Background(), Input{Prompt: "x"}, nil)
	assert.Less(t, time.Since(start), 10*time.Second, "waited out the retries")
	ae, ok := claudecli.IsAuthError(err)
	require.True(t, ok, "err = %v", err)
	assert.Equal(t, 401, ae.Status)
	assert.Equal(t, "sess-x", ae.SessionID)
	require.NotNil(t, res)
	assert.False(t, DefaultRetryable(res, err))
}

func TestRunStreamKeepsTransientRetries(t *testing.T) {
	bin := shFake(t, initLine+"\n"+
		`echo '{"type":"system","subtype":"api_retry","attempt":1,"error_status":529}'`+"\n"+
		`echo '{"type":"result","subtype":"success","result":"ok","session_id":"sess-x"}'`)
	res, err := New(WithBinary(bin)).RunStream(context.Background(), Input{Prompt: "x"}, nil)
	require.NoError(t, err)
	assert.Equal(t, "ok", res.ResultText)
}
