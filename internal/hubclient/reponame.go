package hubclient

import (
	"context"
	"net/url"
	"os/exec"
	"strings"
	"time"
)

// gitTimeout bounds each git call made while deriving the repo name.
const gitTimeout = 5 * time.Second

// RepoName is the repository's display name, owner/repo, from the git remote
// of repoRoot: origin, else the first configured remote. It is "" when the
// directory is not a git repository, has no remote, or no remote URL parses.
func RepoName(ctx context.Context, repoRoot string) string {
	ctx, cancel := context.WithTimeout(ctx, gitTimeout)
	defer cancel()
	if name := ParseRemoteURL(gitOutput(ctx, repoRoot, "remote", "get-url", "origin")); name != "" {
		return name
	}
	for _, remote := range strings.Fields(gitOutput(ctx, repoRoot, "remote")) {
		if remote == "origin" {
			continue
		}
		if name := ParseRemoteURL(gitOutput(ctx, repoRoot, "remote", "get-url", remote)); name != "" {
			return name
		}
	}
	return ""
}

func gitOutput(ctx context.Context, dir string, args ...string) string {
	out, err := exec.CommandContext(ctx, "git", append([]string{"-C", dir}, args...)...).Output() //nolint:gosec // fixed git subcommands
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(out))
}

// ParseRemoteURL reduces a git remote URL (scp-style SSH, ssh://, https://)
// to owner/repo, trimming a .git suffix and surrounding slashes. It is ""
// when the URL has no owner/repo path.
func ParseRemoteURL(raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return ""
	}
	var path string
	if strings.Contains(raw, "://") {
		u, err := url.Parse(raw)
		if err != nil {
			return ""
		}
		path = u.Path
	} else if _, rest, ok := strings.Cut(raw, ":"); ok && !strings.HasPrefix(raw, "/") {
		path = rest // scp-style: [user@]host:owner/repo.git
	} else {
		return ""
	}
	path = strings.TrimSuffix(strings.Trim(path, "/"), ".git")
	path = strings.Trim(path, "/")
	parts := strings.Split(path, "/")
	if len(parts) < 2 {
		return ""
	}
	owner, repo := parts[len(parts)-2], parts[len(parts)-1]
	if owner == "" || repo == "" {
		return ""
	}
	return owner + "/" + repo
}
