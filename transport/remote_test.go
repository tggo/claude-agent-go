package transport

import (
	"bufio"
	"context"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// fakeRunServer speaks the runserver wire protocol with canned behaviour.
func fakeRunServer(t *testing.T, h http.HandlerFunc) Remote {
	t.Helper()
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	return Remote{URL: srv.URL + "/", Secret: "s"}
}

func TestRemoteRoundTrip(t *testing.T) {
	var got RemoteRequest
	var stdin string
	r := fakeRunServer(t, func(w http.ResponseWriter, req *http.Request) {
		if req.Header.Get("Authorization") != "Bearer s" || req.URL.Path != RemoteRunPath {
			http.Error(w, "no", http.StatusUnauthorized)
			return
		}
		br := bufio.NewReader(req.Body)
		line, _ := br.ReadBytes('\n')
		_ = json.Unmarshal(line, &got)
		b, _ := io.ReadAll(br)
		stdin = string(b)
		w.Header().Set("Trailer", RemoteTrailerExitCode+", "+RemoteTrailerStderr)
		_, _ = io.WriteString(w, "out")
		w.Header().Set(RemoteTrailerExitCode, "2")
		w.Header().Set(RemoteTrailerStderr, base64.StdEncoding.EncodeToString([]byte("err-tail")))
	})
	var out, errb strings.Builder
	p, err := r.Start(context.Background(), []string{"-p"}, CommandOpts{WorkDir: "/w", Env: []string{"A=1"}, RunID: "id1"},
		Stdio{Stdin: strings.NewReader("prompt"), Stdout: &out, Stderr: &errb})
	if err != nil {
		t.Fatal(err)
	}
	err = p.Wait()
	ee, ok := err.(*RemoteExitError)
	if !ok || ee.ExitCode() != 2 || ee.Stderr != "err-tail" || ee.Error() == "" {
		t.Fatalf("wait: %v", err)
	}
	if out.String() != "out" || errb.String() != "err-tail" || stdin != "prompt" {
		t.Fatalf("out=%q err=%q stdin=%q", out.String(), errb.String(), stdin)
	}
	if got.WorkDir != "/w" || got.RunID != "id1" || got.Env[0] != "A=1" || got.Args[0] != "-p" {
		t.Fatalf("request %+v", got)
	}
	if p.Stdin() != nil || p.Stdout() != nil || p.State() != nil {
		t.Fatal("pipes set although Stdio was given")
	}
}

func TestRemoteLostStream(t *testing.T) {
	r := fakeRunServer(t, func(w http.ResponseWriter, _ *http.Request) {
		_ = http.NewResponseController(w).EnableFullDuplex()
		_, _ = io.WriteString(w, "x")
	})
	p, err := r.Start(context.Background(), nil, CommandOpts{}, Stdio{})
	if err != nil {
		t.Fatal(err)
	}
	_ = p.Stdin().Close()
	b, _ := io.ReadAll(p.Stdout())
	err = p.Wait()
	ee, ok := err.(*RemoteExitError)
	if string(b) != "x" || !ok || ee.Code != -1 || !strings.Contains(ee.Error(), "without an exit status") {
		t.Fatalf("%q %v", b, err)
	}
}

func TestRemoteErrors(t *testing.T) {
	r := fakeRunServer(t, func(w http.ResponseWriter, req *http.Request) {
		_ = http.NewResponseController(w).EnableFullDuplex()
		if strings.HasSuffix(req.URL.Path, "/stop") {
			w.WriteHeader(http.StatusTeapot)
			return
		}
		http.Error(w, "nope", http.StatusForbidden)
	})
	if _, err := r.Start(context.Background(), nil, CommandOpts{}, Stdio{Stdin: strings.NewReader("")}); err == nil || !strings.Contains(err.Error(), "nope") {
		t.Fatalf("start: %v", err)
	}
	if err := r.Terminate(context.Background(), "x"); err == nil {
		t.Fatal("terminate 418 accepted")
	}
	dead := Remote{URL: "http://127.0.0.1:1"}
	if _, err := dead.Start(context.Background(), nil, CommandOpts{}, Stdio{Stdin: strings.NewReader("")}); err == nil {
		t.Fatal("dead server accepted")
	}
	if err := dead.Terminate(context.Background(), "x"); err == nil {
		t.Fatal("dead terminate accepted")
	}
	bad := Remote{URL: "://bad"}
	if _, err := bad.Start(context.Background(), nil, CommandOpts{}, Stdio{}); err == nil {
		t.Fatal("bad url accepted")
	}
	if err := bad.Terminate(context.Background(), "x"); err == nil {
		t.Fatal("bad url terminate accepted")
	}
	if (Remote{}).Command(context.Background(), nil, CommandOpts{}) == nil {
		t.Fatal("nil command")
	}
	if (Remote{Client: http.DefaultClient}).client() != http.DefaultClient {
		t.Fatal("custom client ignored")
	}
}
