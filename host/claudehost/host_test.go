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

// claudeOpener opens Claude sessions that run the real claude against a
// fake API (memoryModel) in a fresh HOME. It skips when claude is absent.
func claudeOpener(t *testing.T) host.Opener {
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
	return func(spec host.Spec) (host.Session, error) {
		return Open(Config{SessionConfig: client.SessionConfig{
			ID: spec.ID, Existing: spec.Existing, LockDir: lockDir,
			Config: client.Config{Model: spec.Model, MaxTurns: 2, WorkDir: spec.WorkDir, Env: env},
		}})
	}
}

func claudeHost(t *testing.T, cfg host.Config) *host.Host {
	t.Helper()
	if cfg.Open == nil {
		cfg.Open = claudeOpener(t)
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
	if !resumedIn(evs) {
		t.Fatal("a was not resumed")
	}
	sb, _ := h.Get(b)
	if sb.State() != host.StateIdle {
		t.Fatalf("b still %s after a came back", sb.State())
	}
}

func resumedIn(evs []host.Event) bool {
	for _, e := range evs {
		if e.Kind == host.EventStarted && e.Resumed {
			return true
		}
	}
	return false
}

// TestHost_RestartKeepsSessions (scenario S1): a host with two sessions, one
// live and one stopped, is shut down and a new host is started over the same
// registry. List returns both with their workdir and model, and a Send to
// each resumes it: the agent remembers what it was told before the restart.
func TestHost_RestartKeepsSessions(t *testing.T) {
	open := claudeOpener(t)
	reg, err := host.OpenRegistry(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	h1 := claudeHost(t, host.Config{Open: open, Registry: reg})
	words := map[string]string{}
	var ids []string
	for i, word := range []string{"ORCA-17", "LYNX-3"} {
		spec := host.Spec{ID: client.NewSessionID(), WorkDir: t.TempDir(), Model: []string{"haiku", "sonnet"}[i]}
		if _, err := h1.Create(spec); err != nil {
			t.Fatal(err)
		}
		ids = append(ids, spec.ID)
		words[spec.ID] = word
		if got, _ := answer(t, h1, spec.ID, "The code word is "+word+". Reply OK."); got != "OK" {
			t.Fatalf("%s: %q", spec.ID, got)
		}
	}
	idle, _ := h1.Get(ids[1])
	if err := idle.Stop(context.Background()); err != nil {
		t.Fatal(err)
	}
	before := h1.List()
	if before[0].State != host.StateLive || before[1].State != host.StateIdle {
		t.Fatalf("before restart: %s %s", before[0].State, before[1].State)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if err := h1.Shutdown(ctx); err != nil {
		t.Fatal(err)
	}

	h2 := claudeHost(t, host.Config{Open: open, Registry: reg})
	if errs := h2.LoadErrors(); len(errs) != 0 {
		t.Fatal(errs)
	}
	after := h2.List()
	if len(after) != 2 {
		t.Fatalf("List after restart: %+v", after)
	}
	for i, info := range after {
		if info.Spec.ID != ids[i] || info.Spec.WorkDir != before[i].Spec.WorkDir || info.Spec.Model != before[i].Spec.Model {
			t.Fatalf("session %d after restart: %+v, before %+v", i, info.Spec, before[i].Spec)
		}
		got, evs := answer(t, h2, info.Spec.ID, "What is the code word?")
		if got != words[info.Spec.ID] {
			t.Fatalf("%s after restart answered %q, want %q", info.Spec.Model, got, words[info.Spec.ID])
		}
		if !resumedIn(evs) {
			t.Fatalf("%s not resumed", info.Spec.Model)
		}
	}
	t.Logf("both sessions resumed after the restart: %s, %s", words[ids[0]], words[ids[1]])
}
