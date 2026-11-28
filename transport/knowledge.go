package transport

import (
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
)

var slugUnsafe = regexp.MustCompile(`[^A-Za-z0-9-]`)

// ProjectSlug is the directory name the claude CLI uses for a project under
// ~/.claude/projects: the absolute path with every character other than a
// letter, digit or '-' replaced by '-' ("/Volumes/A/x" → "-Volumes-A-x").
func ProjectSlug(path string) string {
	return slugUnsafe.ReplaceAllString(path, "-")
}

// KnowledgeMounts carries the knowledge the CLI reads from a local ~/.claude
// into sandbox s, read-only, at the sandbox's $HOME/.claude:
//
//   - CLAUDE.md, the user-level instructions;
//   - projects/<slug>/memory, the auto memory of s's workspace. It is read
//     from the host checkout's slug and mounted under the slug of the
//     directory claude runs in inside the sandbox (the same path for a bind
//     workspace, /home/agent/work for a clone). A run whose Input.WorkDir is
//     a subdirectory has its own slug, as it does locally;
//   - skills, every entry (or only the names given), each mounted on its own
//     so that a symlinked skill is resolved to its real directory;
//   - agents and commands (custom subagents and slash commands).
//
// Missing layers are skipped. Nothing else is mounted: no credentials
// (.credentials.json, .claude.json), no settings.json (its hooks and MCP
// servers point at host paths and services), no plugins (their manifest
// holds host paths), no history. claudeDir is usually
// filepath.Join(os.UserHomeDir(), ".claude").
func KnowledgeMounts(claudeDir string, s Sandbox, skills ...string) ([]Mount, error) {
	home := filepath.Join(agentHome, ".claude")
	var ms []Mount
	// add mounts claudeDir/src at home/dst. Links are resolved: a bind mount
	// of a symlink would point at a path that does not exist inside.
	add := func(src, dst string, wantDir bool) error {
		real, err := filepath.EvalSymlinks(filepath.Join(claudeDir, src))
		if os.IsNotExist(err) {
			return nil
		}
		if err != nil {
			return err
		}
		fi, err := os.Stat(real)
		if err != nil {
			return err
		}
		if fi.IsDir() != wantDir {
			return fmt.Errorf("knowledge: %s: unexpected file type", filepath.Join(claudeDir, src))
		}
		ms = append(ms, Mount{HostPath: real, Target: filepath.Join(home, dst)})
		return nil
	}
	if err := add("CLAUDE.md", "CLAUDE.md", false); err != nil {
		return nil, err
	}
	hostSlug := ProjectSlug(filepath.Clean(s.Workspace.HostPath))
	boxSlug := ProjectSlug(filepath.Clean(s.WorkDir()))
	if err := add(filepath.Join("projects", hostSlug, "memory"), filepath.Join("projects", boxSlug, "memory"), true); err != nil {
		return nil, err
	}
	if len(skills) == 0 {
		entries, err := os.ReadDir(filepath.Join(claudeDir, "skills"))
		if err != nil && !os.IsNotExist(err) {
			return nil, err
		}
		for _, e := range entries {
			skills = append(skills, e.Name())
		}
		sort.Strings(skills)
	}
	for _, name := range skills {
		if name == "" || name != filepath.Base(name) || name == "." || name == ".." {
			return nil, fmt.Errorf("knowledge: bad skill name %q", name)
		}
		p := filepath.Join("skills", name)
		real, err := filepath.EvalSymlinks(filepath.Join(claudeDir, p))
		if err != nil {
			continue // missing, or a dangling link: nothing to carry
		}
		if fi, err := os.Stat(real); err == nil && fi.IsDir() {
			ms = append(ms, Mount{HostPath: real, Target: filepath.Join(home, p)})
		}
	}
	for _, d := range []string{"agents", "commands"} {
		if err := add(d, d, true); err != nil {
			return nil, err
		}
	}
	return ms, nil
}
