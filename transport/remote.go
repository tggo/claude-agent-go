package transport

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Wire protocol shared with package runserver.
const (
	RemoteRunPath         = "/v1/run"
	RemoteTrailerExitCode = "Cag-Exit-Code"
	RemoteTrailerStderr   = "Cag-Stderr"
)

// RemoteRequest is the JSON line that opens a run on a runserver.
type RemoteRequest struct {
	Args    []string `json:"args"`
	Env     []string `json:"env,omitempty"`
	WorkDir string   `json:"work_dir,omitempty"`
	// RunID names the run for POST /v1/runs/{id}/stop.
	RunID string `json:"run_id,omitempty"`
}

// Remote runs claude on a runserver (cmd/cag-runserver) over HTTP. It is a
// Starter and a Terminator, so runner.WithTransport(Remote{...}) and
// client.Config{Transport: Remote{...}} behave as with a local binary:
// stdin streams up, stdout streams back, the exit code comes back, and cancel
// stops the far side.
//
// CommandOpts.WorkDir and Env are paths and values on the server's side.
type Remote struct {
	// URL is the server's base URL, e.g. "http://127.0.0.1:8090".
	URL string
	// Secret is the server's shared bearer secret.
	Secret string
	// Client is the HTTP client; nil means one with no overall timeout
	// (runs are long; cancel through the context).
	Client *http.Client
	// KeepsSessions says the server keeps transcripts between runs (a
	// runserver over Local does; one with a sandbox per run does not), so
	// --resume works. It is only reported (Capabilities), not checked.
	KeepsSessions bool
}

var _ Starter = Remote{}
var _ Terminator = Remote{}

// Command is not used: Remote is a Starter. It returns a command that fails.
func (Remote) Command(ctx context.Context, _ []string, _ CommandOpts) *exec.Cmd {
	return exec.CommandContext(ctx, "false")
}

func (r Remote) client() *http.Client {
	if r.Client != nil {
		return r.Client
	}
	return &http.Client{}
}

// RemoteExitError is a non-zero exit (or a lost stream) of a remote run.
type RemoteExitError struct {
	Code   int
	Stderr string
}

func (e *RemoteExitError) Error() string {
	if e.Code < 0 {
		return "remote run ended without an exit status"
	}
	return fmt.Sprintf("remote run exited with status %d", e.Code)
}

// ExitCode is the remote process's exit code, -1 if unknown.
func (e *RemoteExitError) ExitCode() int { return e.Code }

// Start opens the run. It returns once the server has started the process.
func (r Remote) Start(ctx context.Context, args []string, opt CommandOpts, stdio Stdio) (Process, error) {
	head, err := json.Marshal(RemoteRequest{Args: args, Env: opt.Env, WorkDir: opt.WorkDir, RunID: opt.RunID})
	if err != nil {
		return nil, err
	}
	pr, pw := io.Pipe()
	rctx, cancel := context.WithCancel(ctx)
	req, err := http.NewRequestWithContext(rctx, http.MethodPost, strings.TrimRight(r.URL, "/")+RemoteRunPath, pr)
	if err != nil {
		cancel()
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+r.Secret)
	req.Header.Set("Content-Type", "application/octet-stream")

	p := &remoteProcess{cancel: cancel, waited: make(chan struct{})}
	go func() {
		if _, err := pw.Write(append(head, '\n')); err != nil {
			return
		}
		if stdio.Stdin != nil {
			_, err := io.Copy(pw, stdio.Stdin)
			_ = pw.CloseWithError(err)
		}
	}()
	if stdio.Stdin == nil {
		p.stdin = pw
	}

	resp, err := r.client().Do(req)
	if err != nil {
		cancel()
		_ = pw.Close()
		return nil, fmt.Errorf("remote: %w", err)
	}
	if resp.StatusCode != http.StatusOK {
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		_ = resp.Body.Close()
		cancel()
		_ = pw.Close()
		return nil, fmt.Errorf("remote: %s: %s", resp.Status, strings.TrimSpace(string(b)))
	}
	p.resp = resp
	p.stderr = stdio.Stderr
	if stdio.Stdout == nil {
		p.stdout = &eofReader{r: resp.Body, p: p}
	} else {
		go func() {
			_, err := io.Copy(stdio.Stdout, resp.Body)
			p.finish(err)
		}()
	}
	return p, nil
}

// Terminate asks the server to stop the run tagged id.
func (r Remote) Terminate(ctx context.Context, id string) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, strings.TrimRight(r.URL, "/")+"/v1/runs/"+id+"/stop", nil)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+r.Secret)
	resp, err := r.client().Do(req)
	if err != nil {
		return fmt.Errorf("remote stop: %w", err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusNoContent && resp.StatusCode != http.StatusNotFound {
		return fmt.Errorf("remote stop: %s", resp.Status)
	}
	return nil
}

type remoteProcess struct {
	cancel context.CancelFunc
	resp   *http.Response
	stdin  io.WriteCloser
	stdout io.Reader
	stderr io.Writer

	once   sync.Once
	waited chan struct{}
	err    error
}

// finish records the outcome once the body has been read to its end (or
// failed): the trailers are only there after EOF.
func (p *remoteProcess) finish(readErr error) {
	p.once.Do(func() {
		_ = p.resp.Body.Close()
		code := -1
		if readErr == nil || errors.Is(readErr, io.EOF) {
			if c, err := strconv.Atoi(p.resp.Trailer.Get(RemoteTrailerExitCode)); err == nil {
				code = c
			}
		}
		var tail []byte
		if s := p.resp.Trailer.Get(RemoteTrailerStderr); s != "" {
			tail, _ = base64.StdEncoding.DecodeString(s)
		}
		if p.stderr != nil && len(tail) > 0 {
			_, _ = io.Copy(p.stderr, bytes.NewReader(tail))
		}
		if code != 0 {
			p.err = &RemoteExitError{Code: code, Stderr: string(tail)}
		}
		if p.stdin != nil {
			_ = p.stdin.Close()
		}
		p.cancel()
		close(p.waited)
	})
}

func (p *remoteProcess) Stdin() io.WriteCloser   { return p.stdin }
func (p *remoteProcess) Stdout() io.Reader       { return p.stdout }
func (p *remoteProcess) State() *os.ProcessState { return nil }

// Wait blocks until the stream has ended. With a Stdout pipe, read it to EOF
// first (exec.Cmd rules).
func (p *remoteProcess) Wait() error {
	if p.stdout != nil {
		// The caller reads the pipe; if it stopped early, drain the rest.
		_, _ = io.Copy(io.Discard, p.stdout)
	}
	<-p.waited
	return p.err
}

// Stop drops the connection, which makes the server stop the run (SIGTERM,
// then SIGKILL after its own grace). The runner also calls Terminate.
func (p *remoteProcess) Stop(grace time.Duration, done <-chan struct{}) {
	select {
	case <-done:
		return
	default:
	}
	p.cancel()
	select {
	case <-done:
	case <-time.After(grace):
	}
}

// eofReader finishes the process when the caller's read hits the end.
type eofReader struct {
	r io.Reader
	p *remoteProcess
}

func (e *eofReader) Read(b []byte) (int, error) {
	n, err := e.r.Read(b)
	if err != nil {
		e.p.finish(err)
	}
	return n, err
}
