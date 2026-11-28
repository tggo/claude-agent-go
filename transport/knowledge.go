package transport

import (
	"fmt"
	"os"
	"path/filepath"
	"regexp"
)

var slugUnsafe = regexp.MustCompile(`[^A-Za-z0-9-]`)

// ProjectSlug is the directory name the claude CLI uses for a project under
// ~/.claude/projects: the absolute path with every character other than a
// letter, digit or '-' replaced by '-' ("/Volumes/A/x" → "-Volumes-A-x").
func ProjectSlug(path string) string {
	return slugUnsafe.ReplaceAllString(path, "-")
}

// KnowledgeMounts carries the knowledge the CLI reads from a local ~/.claude
// into a sandbox, read-only, at the sandbox's $HOME/.claude:
//
//   - CLAUDE.md, the user-level instructions;
//   - projects/<slug>/memory, the auto memory of workspace (the sandbox binds
//     the workspace at its host path, so the slug is the same inside);
//   - skills, all of them, or only the names given;
//   - agents and commands (custom subagents and slash commands).
//
// Missing layers are skipped. Nothing else is mounted: no credentials
// (.credentials.json, .claude.json), no settings.json (its hooks and MCP
// servers point at host paths and services), no plugins (their manifest
// holds host paths), no history. claudeDir is usually
// filepath.Join(os.UserHomeDir(), ".claude").
func KnowledgeMounts(claudeDir, workspace string, skills ...string) ([]Mount, error) {
	home := filepath.Join(agentHome, ".claude")
	var ms []Mount
	add := func(rel string, dir bool) error {
		p := filepath.Join(claudeDir, rel)
		// Resolve links: a bind mount of a symlink would point at a path
		// that does not exist inside the sandbox.
		real, err := filepath.EvalSymlinks(p)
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
		if fi.IsDir() != dir {
			return fmt.Errorf("knowledge: %s: unexpected file type", p)
		}
		ms = append(ms, Mount{HostPath: real, Target: filepath.Join(home, rel)})
		return nil
	}
	if err := add("CLAUDE.md", false); err != nil {
		return nil, err
	}
	if err := add(filepath.Join("projects", ProjectSlug(workspace), "memory"), true); err != nil {
		return nil, err
	}
	if len(skills) == 0 {
		if err := add("skills", true); err != nil {
			return nil, err
		}
	}
	for _, d := range []string{"agents", "commands"} {
		if err := add(d, true); err != nil {
			return nil, err
		}
	}
	for _, s := range skills {
		if s == "" || s != filepath.Base(s) || s == "." || s == ".." {
			return nil, fmt.Errorf("knowledge: bad skill name %q", s)
		}
		if err := add(filepath.Join("skills", s), true); err != nil {
			return nil, err
		}
	}
	return ms, nil
}
