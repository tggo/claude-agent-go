package runserver

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/tggo/claude-agent-go/claudecli"
	"github.com/tggo/claude-agent-go/client"
	"github.com/tggo/claude-agent-go/clitest"
	"github.com/tggo/claude-agent-go/runner"
	"github.com/tggo/claude-agent-go/transport"
)

const secret = "0123456789abcdef0123456789abcdef"

// serve starts a runserver over bin and returns the Remote that reaches it.
func serve(t *testing.T, bin string, mod ...func(*Config)) transport.Remote {
	t.Helper()
	cfg := Config{Secret: secret, Transport: transport.Local{Binary: bin}, KillGrace: 500 * time.Millisecond}
	for _, m := range mod {
		m(&cfg)
	}
	h, err := Handler(cfg)
	require.NoError(t, err)
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	return transport.Remote{URL: srv.URL, Secret: secret}
}

func shScript(t *testing.T, body string) string {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("fake binary uses /bin/sh")
	}
	p := filepath.Join(t.TempDir(), "claude")
	require.NoError(t, os.WriteFile(p, []byte("#!/bin/sh\n"+body), 0o755))
	return p
}

func TestRunJSONThroughRemote(t *testing.T) {
	bin := clitest.FakeCLI(t, clitest.RecordStdin(),
		clitest.Raw(`{"type":"result","subtype":"success","result":"remote-ok","session_id":"s1","total_cost_usd":0.01}`))
	r := runner.New(runner.WithTransport(serve(t, bin)), runner.WithModel("haiku"))
	res, err := r.RunJSON(context.Background(), runner.Input{Prompt: "the prompt"})
	require.NoError(t, err)
	assert.Equal(t, "remote-ok", res.ResultText)
	assert.Equal(t, "the prompt", clitest.Stdin(t, bin))
	assert.Contains(t, strings.Join(clitest.Args(t, bin), " "), "--model haiku")
}

func TestRunStreamThroughRemote(t *testing.T) {
	bin := clitest.FakeCLI(t, clitest.Init("s1"), clitest.Text("partial"), clitest.Sleep(200*time.Millisecond), clitest.Result("done", 0))
	var n int
	res, err := runner.New(runner.WithTransport(serve(t, bin))).RunStream(context.Background(), runner.Input{Prompt: "x"},
		func(claudecli.StreamEvent, int) { n++ })
	require.NoError(t, err)
	assert.Equal(t, "done", res.ResultText)
	assert.GreaterOrEqual(t, n, 3)
}

func TestClientSessionThroughRemote(t *testing.T) {
	// Full duplex: two turns over one connection.
	bin := shScript(t, `while IFS= read -r line; do
  case "$line" in *control_request*) continue ;; esac
  printf '%s\n' '{"type":"system","subtype":"init","session_id":"s"}'
  printf '%s\n' '{"type":"result","subtype":"success","session_id":"s","result":"REPLY"}'
done
`)
	ctx := context.Background()
	c, err := client.New(ctx, client.Config{Transport: serve(t, bin)})
	require.NoError(t, err)
	for i := 0; i < 2; i++ {
		turn, err := c.Query(ctx, "hi", nil)
		require.NoError(t, err)
		assert.Equal(t, "REPLY", turn.Text)
	}
	require.NoError(t, c.Close())
}

func TestExitCodeAndStderr(t *testing.T) {
	bin := shScript(t, "cat >/dev/null; echo boom >&2; exit 3\n")
	_, err := runner.New(runner.WithTransport(serve(t, bin))).Run(context.Background(), runner.Input{Prompt: "x"})
	pe, ok := runner.IsProcessError(err)
	require.True(t, ok, "err = %v", err)
	assert.Equal(t, 3, pe.ExitCode)
	assert.Contains(t, pe.Stderr, "boom")
}

func TestCancelStopsTheRemoteProcess(t *testing.T) {
	pidFile := filepath.Join(t.TempDir(), "pid")
	bin := shScript(t, "echo $$ > "+pidFile+"\nexec sleep 30\n")
	r := runner.New(runner.WithTransport(serve(t, bin)), runner.WithTimeout(5*time.Second))
	start := time.Now()
	_, err := r.Run(context.Background(), runner.Input{Prompt: "x"})
	assert.True(t, runner.IsTimeout(err), "err = %v", err)
	assert.Less(t, time.Since(start), 20*time.Second)
	b, rerr := os.ReadFile(pidFile)
	require.NoError(t, rerr)
	pid, _ := strconv.Atoi(strings.TrimSpace(string(b)))
	require.Eventually(t, func() bool { return syscall.Kill(pid, 0) != nil }, 5*time.Second, 50*time.Millisecond, "remote process still alive")
}

func TestStopByRunID(t *testing.T) {
	bin := shScript(t, "exec sleep 30\n")
	rem := serve(t, bin)
	ctx := context.Background()
	p, err := rem.Start(ctx, nil, transport.CommandOpts{RunID: "run-1"}, transport.Stdio{Stdin: strings.NewReader(""), Stdout: io.Discard})
	require.NoError(t, err)
	// Duplicate run ids are refused while the first is running.
	_, err = rem.Start(ctx, nil, transport.CommandOpts{RunID: "run-1"}, transport.Stdio{Stdin: strings.NewReader(""), Stdout: io.Discard})
	assert.ErrorContains(t, err, "409")
	require.NoError(t, rem.Terminate(ctx, "run-1"))
	done := make(chan error, 1)
	go func() { done <- p.Wait() }()
	select {
	case err := <-done:
		var ee *transport.RemoteExitError
		require.ErrorAs(t, err, &ee)
		assert.NotEqual(t, 0, ee.ExitCode())
	case <-time.After(10 * time.Second):
		t.Fatal("stop did not end the run")
	}
	assert.NoError(t, rem.Terminate(ctx, "unknown"), "404 is not an error")
}

func TestStdinPipe(t *testing.T) {
	rem := serve(t, shScript(t, "cat\n"))
	p, err := rem.Start(context.Background(), nil, transport.CommandOpts{}, transport.Stdio{})
	require.NoError(t, err)
	_, _ = io.WriteString(p.Stdin(), "round-trip")
	require.NoError(t, p.Stdin().Close())
	got, _ := io.ReadAll(p.Stdout())
	require.NoError(t, p.Wait())
	assert.Equal(t, "round-trip", string(got))
	assert.Nil(t, p.State())
}

func TestStopDropsConnection(t *testing.T) {
	rem := serve(t, shScript(t, "exec sleep 30\n"))
	p, err := rem.Start(context.Background(), nil, transport.CommandOpts{}, transport.Stdio{Stdin: strings.NewReader(""), Stdout: io.Discard})
	require.NoError(t, err)
	done := make(chan struct{})
	go func() { _ = p.Wait(); close(done) }()
	p.Stop(5*time.Second, done)
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("Stop did not end the run")
	}
	p.Stop(time.Second, done) // idempotent
}

func TestConcurrencyLimit(t *testing.T) {
	log := filepath.Join(t.TempDir(), "log")
	bin := shScript(t, "cat >/dev/null; echo start >> "+log+"; sleep 1; echo end >> "+log+"\n")
	rem := serve(t, bin, func(c *Config) { c.MaxConcurrent = 1 })
	var wg sync.WaitGroup
	for i := 0; i < 2; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, err := runner.New(runner.WithTransport(rem)).Run(context.Background(), runner.Input{Prompt: "x"})
			assert.NoError(t, err)
		}()
	}
	wg.Wait()
	b, _ := os.ReadFile(log)
	assert.Equal(t, "start\nend\nstart\nend\n", string(b), "runs overlapped")
}

func TestAuthAndBadRequests(t *testing.T) {
	_, err := Handler(Config{Secret: "short"})
	assert.Error(t, err)

	rem := serve(t, shScript(t, "true\n"))
	bad := rem
	bad.Secret = "wrong-secret-wrong-secret-wrong"
	_, err = bad.Start(context.Background(), nil, transport.CommandOpts{}, transport.Stdio{Stdin: strings.NewReader("")})
	assert.ErrorContains(t, err, "401")
	// With a live stdin pipe (client sessions) the 401 must not hang.
	_, err = client.New(context.Background(), client.Config{Transport: bad})
	assert.ErrorContains(t, err, "401")
	assert.Error(t, bad.Terminate(context.Background(), "x"))

	post := func(body string) int {
		req, _ := http.NewRequest(http.MethodPost, rem.URL+"/v1/run", strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+secret)
		resp, err := http.DefaultClient.Do(req)
		require.NoError(t, err)
		_ = resp.Body.Close()
		return resp.StatusCode
	}
	assert.Equal(t, http.StatusBadRequest, post("not json\n"))
	h, _ := json.Marshal(Request{RunID: "bad id!"})
	assert.Equal(t, http.StatusBadRequest, post(string(h)+"\n"))

	resp, err := http.Get(rem.URL + "/healthz")
	require.NoError(t, err)
	assert.Equal(t, http.StatusNoContent, resp.StatusCode)
}

func TestStartFailure(t *testing.T) {
	rem := serve(t, filepath.Join(t.TempDir(), "missing"))
	_, err := rem.Start(context.Background(), nil, transport.CommandOpts{}, transport.Stdio{Stdin: strings.NewReader("")})
	assert.ErrorContains(t, err, "502")
}

func TestTail(t *testing.T) {
	tl := &tail{max: 4}
	_, _ = tl.Write([]byte("abc"))
	_, _ = tl.Write([]byte("defg"))
	assert.Equal(t, "defg", string(tl.bytes()))
	assert.Equal(t, 0, exitCode(nil))
	assert.Equal(t, -1, exitCode(io.EOF))
	assert.True(t, bytes.Equal(nil, nil))
}

func TestExitWhileStdinOpen(t *testing.T) {
	// The CLI exits on its own while the caller's stdin stays open (an
	// interactive session whose claude crashed): the run must still end.
	rem := serve(t, shScript(t, "echo bye; exit 4\n"))
	p, err := rem.Start(context.Background(), nil, transport.CommandOpts{}, transport.Stdio{}) // stdin pipe left open
	require.NoError(t, err)
	done := make(chan error, 1)
	go func() {
		b, _ := io.ReadAll(p.Stdout())
		assert.Equal(t, "bye\n", string(b))
		done <- p.Wait()
	}()
	select {
	case err := <-done:
		var ee *transport.RemoteExitError
		require.ErrorAs(t, err, &ee)
		assert.Equal(t, 4, ee.ExitCode())
	case <-time.After(15 * time.Second):
		t.Fatal("run did not end while stdin was open")
	}
	_ = p.Stdin().Close()
}

func TestHeaderLineTooLong(t *testing.T) {
	rem := serve(t, shScript(t, "true\n"))
	req, _ := http.NewRequest(http.MethodPost, rem.URL+"/v1/run", io.LimitReader(zeros{}, 2<<20))
	req.Header.Set("Authorization", "Bearer "+secret)
	resp, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	_ = resp.Body.Close()
	assert.Equal(t, http.StatusRequestEntityTooLarge, resp.StatusCode)
}

type zeros struct{}

func (zeros) Read(p []byte) (int, error) {
	for i := range p {
		p[i] = 'x'
	}
	return len(p), nil
}
