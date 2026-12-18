package transport

import (
	"os"
	"path/filepath"
)

// Capabilities says what a transport keeps between two processes of one
// conversation. A session host (host/claudehost) restarts the agent with
// --resume after a crash, an idle stop or a host restart, and puts the
// session's lock next to the transcript; both need to know this.
type Capabilities struct {
	// Resume: a later process finds the conversation an earlier one wrote,
	// so --resume works.
	Resume bool
	// TranscriptDir is the directory on this machine where the CLI writes
	// the transcripts of this work dir; "" when they are not on this
	// machine. A session lock (client.LockSession) belongs there, so that
	// `cag attach` and other hosts see it.
	TranscriptDir string
}

// Capable is a transport that reports its own Capabilities.
type Capable interface {
	Capabilities(workDir string) Capabilities
}

// CapabilitiesOf returns t's capabilities for a work dir (as the agent sees
// it). A nil transport is Local.
func CapabilitiesOf(t Transport, workDir string) Capabilities {
	if t == nil {
		t = Local{}
	}
	if c, ok := t.(Capable); ok {
		return c.Capabilities(workDir)
	}
	return Capabilities{}
}

// Capabilities: transcripts under ~/.claude/projects. With HOME changed in
// the process environment they are under that HOME instead.
func (Local) Capabilities(workDir string) Capabilities {
	home, _ := os.UserHomeDir()
	return Capabilities{Resume: true, TranscriptDir: LocalTranscriptDir(home, workDir)}
}

// LocalTranscriptDir is where a local CLI with this HOME writes the
// transcripts of workDir; "" if either is empty.
func LocalTranscriptDir(home, workDir string) string {
	if home == "" || workDir == "" {
		return ""
	}
	abs, err := filepath.Abs(workDir)
	if err != nil {
		return ""
	}
	if real, err := filepath.EvalSymlinks(abs); err == nil {
		abs = real // the CLI names the folder after the real path
	}
	return filepath.Join(home, ".claude", "projects", ProjectSlug(abs))
}

// Capabilities: the container outlives the process, and so does its HOME.
func (DockerExec) Capabilities(string) Capabilities { return Capabilities{Resume: true} }

// Capabilities: every run is a new container; the conversation dies with it.
func (DockerRun) Capabilities(string) Capabilities { return Capabilities{} }

// Capabilities: the remote HOME stays.
func (SSH) Capabilities(string) Capabilities { return Capabilities{Resume: true} }

// Capabilities: Resume as the server says (Remote.KeepsSessions).
func (r Remote) Capabilities(string) Capabilities { return Capabilities{Resume: r.KeepsSessions} }

// Capabilities: a fresh box per run with a tmpfs HOME, so only a
// SessionMount carries the conversation over; its host dir is the
// transcript dir.
func (d DockerSandbox) Capabilities(string) Capabilities { return sandboxCaps(d.Sandbox) }

// Capabilities: as DockerSandbox.
func (a AppleSandbox) Capabilities(string) Capabilities { return sandboxCaps(a.Sandbox) }

// sandboxCaps finds a writable mount over the CLI's projects folder of the
// sandbox's work dir (see SessionMount).
func sandboxCaps(s Sandbox) Capabilities {
	want := filepath.Join(agentHome, ".claude", "projects", ProjectSlug(filepath.Clean(s.WorkDir())))
	for _, m := range s.Mounts {
		if m.Writable && filepath.Clean(m.Target) == want {
			return Capabilities{Resume: true, TranscriptDir: m.HostPath}
		}
	}
	return Capabilities{}
}
