package transport

import (
	"os"
	"path/filepath"
	"testing"
)

func TestProjectSlug(t *testing.T) {
	for in, want := range map[string]string{
		"/Volumes/A/code/agent-sdk":            "-Volumes-A-code-agent-sdk",
		"/private/tmp/claude-501/x_y.z":        "-private-tmp-claude-501-x-y-z",
		"/Users/a/Library/com~apple~CloudDocs": "-Users-a-Library-com-apple-CloudDocs",
	} {
		if got := ProjectSlug(in); got != want {
			t.Errorf("%s: %s", in, got)
		}
	}
}

func TestKnowledgeMounts(t *testing.T) {
	dir := t.TempDir()
	ws := "/w/proj"
	mem := filepath.Join(dir, "projects", ProjectSlug(ws), "memory")
	real := filepath.Join(t.TempDir(), "real-skill")
	for _, d := range []string{mem, filepath.Join(dir, "skills", "a"), real, filepath.Join(dir, "agents")} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	_ = os.WriteFile(filepath.Join(dir, "CLAUDE.md"), []byte("x"), 0o644)
	_ = os.Symlink(real, filepath.Join(dir, "skills", "linked"))

	ms, err := KnowledgeMounts(dir, ws)
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]string{}
	for _, m := range ms {
		if m.Writable {
			t.Errorf("writable mount %+v", m)
		}
		got[m.Target] = m.HostPath
	}
	h := "/home/agent/.claude/"
	if len(ms) != 4 || got[h+"CLAUDE.md"] == "" || got[h+"skills"] == "" || got[h+"agents"] == "" ||
		got[h+"projects/"+ProjectSlug(ws)+"/memory"] == "" {
		t.Fatalf("mounts %v", got)
	}

	// Named skills only; a symlinked skill mounts its real directory.
	ms, err = KnowledgeMounts(dir, ws, "a", "linked", "absent")
	if err != nil {
		t.Fatal(err)
	}
	got = map[string]string{}
	for _, m := range ms {
		got[m.Target] = m.HostPath
	}
	realResolved, _ := filepath.EvalSymlinks(real)
	if got[h+"skills"] != "" || got[h+"skills/a"] == "" || got[h+"skills/linked"] != realResolved {
		t.Fatalf("named skills %v", got)
	}

	for _, bad := range []string{"", "..", "a/b"} {
		if _, err := KnowledgeMounts(dir, ws, bad); err == nil {
			t.Errorf("skill %q accepted", bad)
		}
	}
	// A directory where a file is expected is an error.
	odd := t.TempDir()
	_ = os.MkdirAll(filepath.Join(odd, "CLAUDE.md"), 0o755)
	if _, err := KnowledgeMounts(odd, ws); err == nil {
		t.Error("CLAUDE.md directory accepted")
	}
	// An empty directory gives no mounts.
	if ms, err := KnowledgeMounts(t.TempDir(), ws); err != nil || len(ms) != 0 {
		t.Errorf("empty: %v %v", ms, err)
	}
}
