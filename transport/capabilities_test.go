package transport

import (
	"os"
	"path/filepath"
	"testing"
)

func TestCapabilities(t *testing.T) {
	ws, _ := filepath.EvalSymlinks(t.TempDir())
	home, _ := os.UserHomeDir()
	if c := CapabilitiesOf(nil, ws); !c.Resume || c.TranscriptDir != filepath.Join(home, ".claude", "projects", ProjectSlug(ws)) {
		t.Fatalf("nil = %+v", c)
	}
	if c := (Local{}).Capabilities(""); !c.Resume || c.TranscriptDir != "" {
		t.Fatalf("local, no work dir = %+v", c)
	}
	if d := LocalTranscriptDir("", ws); d != "" {
		t.Fatal(d)
	}
	for name, c := range map[string]struct {
		tr   Transport
		want Capabilities
	}{
		"docker exec":          {DockerExec{}, Capabilities{Resume: true}},
		"docker run":           {DockerRun{}, Capabilities{}},
		"ssh":                  {SSH{}, Capabilities{Resume: true}},
		"remote":               {Remote{}, Capabilities{}},
		"remote keeps":         {Remote{KeepsSessions: true}, Capabilities{Resume: true}},
		"sbx (not capable)":    {SbxSandbox{}, Capabilities{}},
		"docker sandbox, bare": {DockerSandbox{Sandbox: Sandbox{Workspace: Workspace{HostPath: ws}}}, Capabilities{}},
	} {
		if got := CapabilitiesOf(c.tr, ws); got != c.want {
			t.Errorf("%s: %+v, want %+v", name, got, c.want)
		}
	}
	sb := Sandbox{Workspace: Workspace{HostPath: ws}}
	m, err := SessionMount(t.TempDir(), sb)
	if err != nil {
		t.Fatal(err)
	}
	ro := m
	ro.Writable = false
	sb.Mounts = []Mount{ro}
	if c := (AppleSandbox{Sandbox: sb}).Capabilities(ws); c.Resume {
		t.Fatal("a read-only session mount counts")
	}
	sb.Mounts = []Mount{{HostPath: "/x", Target: "/elsewhere", Writable: true}, m}
	want := Capabilities{Resume: true, TranscriptDir: m.HostPath}
	if c := (DockerSandbox{Sandbox: sb}).Capabilities(ws); c != want {
		t.Fatalf("docker sandbox = %+v", c)
	}
	if c := (AppleSandbox{Sandbox: sb}).Capabilities(ws); c != want {
		t.Fatalf("apple sandbox = %+v", c)
	}
}
