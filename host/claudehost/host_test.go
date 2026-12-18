package claudehost

import (
	"context"
	"os/exec"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/tggo/claude-agent-go/client"
	"github.com/tggo/claude-agent-go/host"
	"github.com/tggo/claude-agent-go/internal/fakeapi"
)

var codeWordRe = regexp.MustCompile(`code word is ([A-Z]+-[0-9]+)`)

// memoryModel answers a code-word question only from the conversation the
// CLI sent, so a right answer proves the conversation was resumed.
func memoryModel(r fakeapi.Request) fakeapi.Reply {
	if strings.Contains(r.Last().Text, "What is the code word") {
		var all string
		for _, m := range r.Messages {
			all += m.Text + "\n"
		}
		if m := codeWordRe.FindAllStringSubmatch(all, -1); m != nil {
			return fakeapi.Text(m[len(m)-1][1])
		}
		return fakeapi.Text("UNKNOWN")
	}
	return fakeapi.Text("OK")
}

func claudeHost(t *testing.T, cfg host.Config) *host.Host {
	t.Helper()
	if _, err := exec.LookPath("claude"); err != nil {
		t.Skip("claude binary not on PATH")
	}
	home := t.TempDir()
	t.Setenv("HOME", home)
	srv := fakeapi.Start(t, memoryModel)
	t.Cleanup(func() {
		if len(srv.Requests()) == 0 {
			t.Error("claude never reached the fake API")
		}
	})
	env := srv.Env(home)
	lockDir := t.TempDir()
	cfg.Open = func(spec host.Spec) (host.Session, error) {
		return Open(Config{SessionConfig: client.SessionConfig{
			ID: spec.ID, LockDir: lockDir,
			Config: client.Config{Model: spec.Model, MaxTurns: 2, WorkDir: spec.WorkDir, Env: env},
		}})
	}
	h, err := host.New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = h.Shutdown(context.Background()) })
	return h
}

// answer sends text and returns the text of the turn's end.
func answer(t *testing.T, h *host.Host, id, text string) (string, []host.Event) {
	t.Helper()
	s, err := h.Get(id)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	ch, err := s.Events(ctx, s.Log().Last())
	if err != nil {
		t.Fatal(err)
	}
	if err := h.Send(ctx, id, text); err != nil {
		t.Fatal(err)
	}
	var evs []host.Event
	for e := range ch {
		evs = append(evs, e)
		if e.Kind == host.EventTurnEnd {
			return e.Turn.Text, evs
		}
	}
	t.Fatalf("no turn end for %q", text)
	return "", nil
}

// TestHost_LiveCapOnClaude: with room for one process, starting B stops A;
// A's next message starts it again with --resume, and it still knows what
// it was told.
func TestHost_LiveCapOnClaude(t *testing.T) {
	h := claudeHost(t, host.Config{MaxLive: 1})
	work := t.TempDir()
	var ids []string
	for range 2 {
		s, err := h.Create(host.Spec{ID: client.NewSessionID(), WorkDir: work, Model: "haiku"})
		if err != nil {
			t.Fatal(err)
		}
		ids = append(ids, s.ID())
	}
	a, b := ids[0], ids[1]
	if got, _ := answer(t, h, a, "The code word is ORCA-17. Reply OK."); got != "OK" {
		t.Fatalf("a: %q", got)
	}
	if got, _ := answer(t, h, b, "hello"); got != "OK" {
		t.Fatalf("b: %q", got)
	}
	sa, _ := h.Get(a)
	if sa.State() != host.StateIdle {
		t.Fatalf("a still %s with MaxLive 1", sa.State())
	}
	got, evs := answer(t, h, a, "What is the code word?")
	if got != "ORCA-17" {
		t.Fatalf("a after eviction answered %q", got)
	}
	resumed := false
	for _, e := range evs {
		if e.Kind == host.EventStarted && e.Resumed {
			resumed = true
		}
	}
	if !resumed {
		t.Fatal("a was not resumed")
	}
	sb, _ := h.Get(b)
	if sb.State() != host.StateIdle {
		t.Fatalf("b still %s after a came back", sb.State())
	}
}
