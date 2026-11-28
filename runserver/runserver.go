// Package runserver serves claude runs over HTTP, so a program on another
// machine (or outside a container) can drive the CLI through
// transport.Remote as if it were local.
//
// Protocol (all requests need "Authorization: Bearer <Secret>"):
//
//	POST /v1/run              body: one JSON line (Request), then raw stdin
//	                          200: the process's stdout, streamed as it comes;
//	                          trailers Cag-Exit-Code and Cag-Stderr (base64 tail)
//	POST /v1/runs/{id}/stop   stops the run started with that RunID
//	GET  /healthz             204, no auth
//
// The request body stays open while the response streams (full duplex), so
// interactive client sessions work too. When the caller goes away the run is
// stopped. Runs go through Config.Transport: Local runs claude next to the
// server; a sandbox transport (transport.DockerSandbox, AppleSandbox,
// SbxSandbox) puts every run in its own box, on a network that cannot reach
// the server's port.
package runserver

import (
	"bufio"
	"context"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"regexp"
	"strconv"
	"sync"
	"time"

	"github.com/tggo/claude-agent-go/transport"
)

// Trailer names of a run response.
const (
	TrailerExitCode = transport.RemoteTrailerExitCode
	TrailerStderr   = transport.RemoteTrailerStderr
)

// maxHeaderLine caps the JSON line that opens a run.
const maxHeaderLine = 1 << 20

// MinSecretLen is the shortest accepted shared secret.
const MinSecretLen = 24

// Request is the JSON line that opens a run.
type Request = transport.RemoteRequest

// Config configures a Handler.
type Config struct {
	// Secret is the shared bearer secret, at least MinSecretLen bytes.
	Secret string
	// Transport launches each run. Nil means transport.Local{}.
	Transport transport.Transport
	// MaxConcurrent caps runs at once; further requests wait for a slot
	// while their caller is connected. Default 3.
	MaxConcurrent int
	// KillGrace is the SIGTERM→SIGKILL grace on stop. Default 2s.
	KillGrace time.Duration
	// StderrTail is how many trailing stderr bytes go into the trailer.
	// Default 8 KiB.
	StderrTail int
	// Logger; nil discards.
	Logger *slog.Logger
}

var validID = regexp.MustCompile(`^[A-Za-z0-9_-]{1,64}$`)

type server struct {
	cfg   Config
	slots chan struct{}
	mu    sync.Mutex
	runs  map[string]context.CancelFunc
}

// Handler returns the HTTP handler. It fails if the secret is too short.
func Handler(cfg Config) (http.Handler, error) {
	if len(cfg.Secret) < MinSecretLen {
		return nil, fmt.Errorf("runserver: secret must be at least %d bytes", MinSecretLen)
	}
	if cfg.Transport == nil {
		cfg.Transport = transport.Local{}
	}
	if cfg.MaxConcurrent <= 0 {
		cfg.MaxConcurrent = 3
	}
	if cfg.KillGrace <= 0 {
		cfg.KillGrace = 2 * time.Second
	}
	if cfg.StderrTail <= 0 {
		cfg.StderrTail = 8 << 10
	}
	if cfg.Logger == nil {
		cfg.Logger = slog.New(slog.DiscardHandler)
	}
	s := &server{cfg: cfg, slots: make(chan struct{}, cfg.MaxConcurrent), runs: map[string]context.CancelFunc{}}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusNoContent) })
	mux.Handle("POST "+transport.RemoteRunPath, s.auth(http.HandlerFunc(s.run)))
	mux.Handle("POST /v1/runs/{id}/stop", s.auth(http.HandlerFunc(s.stop)))
	return mux, nil
}

func (s *server) auth(next http.Handler) http.Handler {
	want := []byte("Bearer " + s.cfg.Secret)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Full duplex from the start: the request body is a live stdin
		// stream, and without this an early error reply (401, 400) would
		// first wait to drain it, which never ends.
		_ = http.NewResponseController(w).EnableFullDuplex()
		if subtle.ConstantTimeCompare([]byte(r.Header.Get("Authorization")), want) != 1 {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		next.ServeHTTP(w, r)
	})
}

func (s *server) run(w http.ResponseWriter, r *http.Request) {
	// The header line is bounded by the buffer: ReadSlice fails with
	// ErrBufferFull instead of growing without limit.
	body := bufio.NewReaderSize(r.Body, maxHeaderLine)
	line, err := body.ReadSlice('\n')
	if errors.Is(err, bufio.ErrBufferFull) {
		http.Error(w, "request line too long", http.StatusRequestEntityTooLarge)
		return
	}
	if err != nil && !errors.Is(err, io.EOF) {
		http.Error(w, "bad request", http.StatusBadRequest)
		return
	}
	var req Request
	if json.Unmarshal(line, &req) != nil {
		http.Error(w, "bad request: first line must be a JSON Request", http.StatusBadRequest)
		return
	}
	if req.RunID != "" && !validID.MatchString(req.RunID) {
		http.Error(w, "bad run_id", http.StatusBadRequest)
		return
	}

	select { // wait for a slot while the caller is still there
	case s.slots <- struct{}{}:
		defer func() { <-s.slots }()
	case <-r.Context().Done():
		return
	}

	ctx, cancel := context.WithCancel(r.Context())
	defer cancel()
	if req.RunID != "" {
		if !s.register(req.RunID, cancel) {
			http.Error(w, "run_id in use", http.StatusConflict)
			return
		}
		defer s.unregister(req.RunID)
	}

	opt := transport.CommandOpts{WorkDir: req.WorkDir, Env: req.Env}
	if _, ok := s.cfg.Transport.(transport.Terminator); ok {
		opt.RunID = transport.NewRunID()
	}
	stderr := &tail{max: s.cfg.StderrTail}
	out := &flushWriter{w: w, rc: http.NewResponseController(w)}
	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set("Trailer", TrailerExitCode+", "+TrailerStderr)
	// Stdin through a pipe we feed ourselves: given the body as a reader,
	// exec's Wait would wait for its copier, which is blocked reading a body
	// the caller may keep open after the process has exited.
	proc, err := transport.Start(ctx, s.cfg.Transport, req.Args, opt, transport.Stdio{Stdout: out, Stderr: stderr})
	if err != nil {
		s.cfg.Logger.Warn("runserver: start failed", "err", err)
		w.Header().Del("Trailer")
		http.Error(w, "start failed: "+err.Error(), http.StatusBadGateway)
		return
	}
	out.start()
	go func() {
		_, _ = io.Copy(proc.Stdin(), body)
		_ = proc.Stdin().Close()
	}()

	done := make(chan struct{})
	stopped := make(chan struct{})
	go func() {
		defer close(stopped)
		select {
		case <-ctx.Done():
			s.kill(proc, opt.RunID, done)
		case <-done:
		}
	}()
	werr := proc.Wait()
	close(done)
	<-stopped

	w.Header().Set(TrailerExitCode, strconv.Itoa(exitCode(werr)))
	w.Header().Set(TrailerStderr, base64.StdEncoding.EncodeToString(stderr.bytes()))
	s.cfg.Logger.Info("runserver: run done", "exit", exitCode(werr), "run_id", req.RunID)
}

// kill stops proc and, for a Terminator transport, the far-side process too.
func (s *server) kill(proc transport.Process, runID string, done <-chan struct{}) {
	var wg sync.WaitGroup
	if term, ok := s.cfg.Transport.(transport.Terminator); ok && runID != "" {
		wg.Add(1)
		go func() {
			defer wg.Done()
			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()
			if err := term.Terminate(ctx, runID); err != nil {
				s.cfg.Logger.Warn("runserver: terminate failed", "err", err)
			}
		}()
	}
	proc.Stop(s.cfg.KillGrace, done)
	wg.Wait()
}

func (s *server) stop(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	s.mu.Lock()
	cancel, ok := s.runs[id]
	s.mu.Unlock()
	if !ok {
		http.Error(w, "no such run", http.StatusNotFound)
		return
	}
	cancel()
	w.WriteHeader(http.StatusNoContent)
}

func (s *server) register(id string, cancel context.CancelFunc) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.runs[id]; ok {
		return false
	}
	s.runs[id] = cancel
	return true
}

func (s *server) unregister(id string) {
	s.mu.Lock()
	delete(s.runs, id)
	s.mu.Unlock()
}

// exitCode is 0 for nil, the code for an error with ExitCode(), else -1.
func exitCode(err error) int {
	if err == nil {
		return 0
	}
	var ee interface{ ExitCode() int }
	if errors.As(err, &ee) {
		return ee.ExitCode()
	}
	return -1
}

// flushWriter writes stdout to the response and flushes every chunk, so
// stream-json lines reach the caller as they are produced.
type flushWriter struct {
	mu sync.Mutex
	w  io.Writer
	rc *http.ResponseController
}

// start sends the 200 header now, so the caller's Start returns before the
// process has written anything. Under the same lock as Write: the process's
// stdout copier may already be writing.
func (f *flushWriter) start() {
	f.mu.Lock()
	defer f.mu.Unlock()
	if rw, ok := f.w.(http.ResponseWriter); ok {
		rw.WriteHeader(http.StatusOK)
	}
	_ = f.rc.Flush()
}

func (f *flushWriter) Write(p []byte) (int, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	n, err := f.w.Write(p)
	if err == nil {
		err = f.rc.Flush()
	}
	return n, err
}

// tail keeps the last max bytes written.
type tail struct {
	mu  sync.Mutex
	max int
	b   []byte
}

func (t *tail) Write(p []byte) (int, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.b = append(t.b, p...)
	if len(t.b) > t.max {
		t.b = append([]byte(nil), t.b[len(t.b)-t.max:]...)
	}
	return len(p), nil
}

func (t *tail) bytes() []byte {
	t.mu.Lock()
	defer t.mu.Unlock()
	return append([]byte(nil), t.b...)
}
