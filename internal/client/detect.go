package client

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"net/url"
	"os/exec"
	"path/filepath"
	"strings"

	"github.com/vitarb/swarm/internal/model"
)

// DetectSession honors SWARM_SESSION, otherwise the CLI and every Lead in
// the same checkout on this machine share a session.
func DetectSession(getenv func(string) string, root string, node model.NodeID) string {
	if id := model.NameFrom(getenv("SWARM_SESSION")); id != "" {
		return id
	}
	sum := sha256.Sum256([]byte(string(node) + "\x00" + filepath.Clean(root)))
	return "dir-" + hex.EncodeToString(sum[:])[:12]
}

var harnessSessionIDs = []struct{ key, harness string }{
	{"CLAUDE_CODE_SESSION_ID", "claude"},
	{"CODEX_THREAD_ID", "codex"},
	{"AGY_CONVERSATION_ID", "agy"},
}

// DetectInstance names the Lead instance within a session: one harness
// conversation, or "" for a plain terminal. Only what an instance has been
// told is kept per instance.
func DetectInstance(getenv func(string) string) string {
	if id := model.NameFrom(getenv("SWARM_INSTANCE")); id != "" {
		return id
	}
	for _, v := range harnessSessionIDs {
		if id := model.NameFrom(getenv(v.key)); id != "" {
			return id
		}
	}
	return ""
}

// DetectLeadHarness infers the host for CLI and untagged MCP calls. Nested
// assistants can expose multiple session IDs, so only trust a single signal.
func DetectLeadHarness(getenv func(string) string) string {
	var lead string
	for _, v := range harnessSessionIDs {
		if model.NameFrom(getenv(v.key)) == "" {
			continue
		}
		if lead != "" {
			return ""
		}
		lead = v.harness
	}
	return lead
}

// DetectRepoKey returns a canonical repository key shared across git worktrees
// and hosts. When remote.origin.url is a remote URL it normalizes to
// "<host>/<owner>/<repo>" (stripping scheme, credentials, and trailing ".git");
// otherwise it hashes the canonical realpath of the local remote or git common
// directory as "local:<node>:<16-hex>". Returns "" outside a git checkout.
func DetectRepoKey(ctx context.Context, root string, node model.NodeID) string {
	if root == "" {
		return ""
	}
	if raw, err := git(ctx, root, "config", "--get", "remote.origin.url"); err == nil && strings.TrimSpace(raw) != "" {
		if norm, isRemote := NormalizeRepoURL(raw); norm != "" {
			if isRemote {
				return norm
			}
			// Local filesystem remote (file:// or bare path): canonicalize path so
			// separate clones of the same local bare repo share one RepoKey.
			real := realPath(norm)
			sum := sha256.Sum256([]byte(real))
			return fmt.Sprintf("local:%s:%s", node, hex.EncodeToString(sum[:])[:16])
		}
	}
	commonDir, err := git(ctx, root, "rev-parse", "--path-format=absolute", "--git-common-dir")
	if err != nil || commonDir == "" {
		commonDir = root
	}
	real := realPath(commonDir)
	sum := sha256.Sum256([]byte(real))
	return fmt.Sprintf("local:%s:%s", node, hex.EncodeToString(sum[:])[:16])
}

// NormalizeRepoURL normalizes a git remote URL. For remote URLs (http, https,
// ssh, git, or SCP-style host:path) it returns ("host/owner/repo", true) with
// credentials, scheme, and trailing ".git" removed. For file:// or local paths
// it returns (cleanPath, false).
func NormalizeRepoURL(raw string) (string, bool) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return "", false
	}
	if strings.Contains(s, "://") {
		u, err := url.Parse(s)
		if err != nil {
			return "", false
		}
		if strings.EqualFold(u.Scheme, "file") {
			p := filepath.Clean(u.Path)
			return p, false
		}
		host := strings.ToLower(u.Host)
		p := strings.Trim(u.Path, "/")
		p = strings.TrimSuffix(p, ".git")
		p = strings.TrimSuffix(p, "/")
		if host == "" || p == "" {
			return "", false
		}
		return host + "/" + p, true
	}
	// Local filesystem path?
	if strings.HasPrefix(s, "/") || strings.HasPrefix(s, "./") || strings.HasPrefix(s, "../") {
		return filepath.Clean(s), false
	}
	// SCP-like SSH syntax: [user@]host:owner/repo[.git]
	if colon := strings.IndexByte(s, ':'); colon > 0 {
		hostPart := s[:colon]
		pathPart := s[colon+1:]
		if at := strings.LastIndexByte(hostPart, '@'); at >= 0 {
			hostPart = hostPart[at+1:]
		}
		host := strings.ToLower(strings.TrimSpace(hostPart))
		p := strings.Trim(pathPart, "/")
		p = strings.TrimSuffix(p, ".git")
		p = strings.TrimSuffix(p, "/")
		if host != "" && p != "" && !strings.ContainsAny(host, "/\\ ") {
			return host + "/" + p, true
		}
	}
	return filepath.Clean(s), false
}

// CheckoutID returns the canonical "<node>:<realpath(root)>" identifier for a
// checkout, or "" outside a git repository.
func CheckoutID(root string, node model.NodeID) string {
	if root == "" {
		return ""
	}
	return string(node) + ":" + realPath(root)
}

// GitDir returns the canonical absolute per-worktree git directory
// (repo/.git or repo/.git/worktrees/<name>), or "" outside a git checkout.
func GitDir(ctx context.Context, root string) string {
	if root == "" {
		return ""
	}
	dir, err := git(ctx, root, "rev-parse", "--path-format=absolute", "--git-dir")
	if err != nil || dir == "" {
		return ""
	}
	return realPath(dir)
}

func realPath(p string) string {
	if r, err := filepath.EvalSymlinks(p); err == nil {
		return filepath.Clean(r)
	}
	return filepath.Clean(p)
}

// git runs a read-only git command in dir and returns its trimmed output.
func git(ctx context.Context, dir string, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, "git", append([]string{"-C", dir}, args...)...)
	var out, errb bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errb
	if err := cmd.Run(); err != nil {
		if msg := strings.TrimSpace(errb.String()); msg != "" {
			return "", &gitError{args: args, msg: msg}
		}
		return "", err
	}
	return strings.TrimSpace(out.String()), nil
}

type gitError struct {
	args []string
	msg  string
}

func (e *gitError) Error() string { return "git " + strings.Join(e.args, " ") + ": " + e.msg }

// RepoRoot returns the checkout holding dir, or "" outside one.
func RepoRoot(ctx context.Context, dir string) string {
	root, err := git(ctx, dir, "rev-parse", "--show-toplevel")
	if err != nil {
		return ""
	}
	return filepath.Clean(root)
}

// headOf returns the checkout's HEAD commit and its tree; both are empty in
// a repository with no commits yet.
func headOf(ctx context.Context, root string) (head, tree model.GitHash) {
	out, err := git(ctx, root, "rev-parse", "HEAD", "HEAD^{tree}")
	if err != nil {
		return "", ""
	}
	f := strings.Fields(out)
	if len(f) != 2 {
		return "", ""
	}
	return model.GitHash(f[0]), model.GitHash(f[1])
}
