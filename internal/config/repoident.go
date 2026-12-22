// Repository identity from a Git remote URL: the host/owner/repo parser shared by the
// owner/repo layer key, Lotan source detection and the repository registry.
//
// The blank line below keeps this header out of package-doc position:
// validate.go owns this package's doc comment.

package config

import (
	"regexp"
	"strings"
)

// remoteSegmentPattern is the shape every host, owner and repo segment must have. A segment that
// fails it (or is "." / "..") makes the whole remote unusable, so no remote can steer a path built
// from the key outside its directory.
var remoteSegmentPattern = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{0,99}$`)

// lotanSourceHost, lotanSourceOwner and lotanSourceRepo name the one remote that marks a checkout
// as the Lotan source repository.
const (
	lotanSourceHost  = "github.com"
	lotanSourceOwner = "tehomio"
	lotanSourceRepo  = "lotan"
)

// ParseRemote normalizes a Git remote URL to its lowercase host, owner and repo. It understands
// scp-like [user@]host:owner/repo, ssh://, git+ssh://, ssh+git://, git://, http:// and https://
// URLs, drops userinfo, a port, a query or fragment, surrounding slashes and one trailing .git.
// ok is false for a local path (including file://), another scheme, a path that is not exactly
// two segments, and any host, owner or repo segment that fails ^[a-z0-9][a-z0-9._-]{0,99}$ or is
// "." or "..".
func ParseRemote(url string) (host, owner, repo string, ok bool) {
	remote := strings.ToLower(strings.TrimSpace(url))
	var authority, path string
	if i := strings.Index(remote, "://"); i >= 0 {
		switch remote[:i] {
		case "ssh", "git", "git+ssh", "ssh+git", "http", "https":
		default:
			return "", "", "", false
		}
		rest := remote[i+3:]
		slash := strings.IndexByte(rest, '/')
		if slash < 0 {
			return "", "", "", false
		}
		authority, path = rest[:slash], rest[slash+1:]
		if at := strings.LastIndexByte(authority, '@'); at >= 0 {
			authority = authority[at+1:]
		}
		if colon := strings.IndexByte(authority, ':'); colon >= 0 {
			authority = authority[:colon]
		}
	} else {
		// scp-like: [user@]host:path. A path-looking value is a local remote.
		if strings.HasPrefix(remote, "/") || strings.HasPrefix(remote, ".") || strings.HasPrefix(remote, "~") {
			return "", "", "", false
		}
		colon := strings.IndexByte(remote, ':')
		if colon <= 0 || strings.ContainsRune(remote[:colon], '/') {
			return "", "", "", false
		}
		authority, path = remote[:colon], remote[colon+1:]
		if at := strings.LastIndexByte(authority, '@'); at >= 0 {
			authority = authority[at+1:]
		}
	}
	if i := strings.IndexAny(path, "?#"); i >= 0 {
		path = path[:i]
	}
	path = strings.TrimSuffix(strings.Trim(path, "/"), ".git")
	segs := strings.Split(path, "/")
	if len(segs) != 2 {
		return "", "", "", false
	}
	for _, seg := range []string{authority, segs[0], segs[1]} {
		if seg == "." || seg == ".." || !remoteSegmentPattern.MatchString(seg) {
			return "", "", "", false
		}
	}
	return authority, segs[0], segs[1], true
}

// ownerRepoKey is the owner/repo layer key for an origin URL: "<owner>/<repo>" on github.com,
// "<host>/<owner>/<repo>" elsewhere, "" when the URL is unusable.
func ownerRepoKey(origin string) string {
	host, owner, repo, ok := ParseRemote(origin)
	switch {
	case !ok:
		return ""
	case host == lotanSourceHost:
		return owner + "/" + repo
	default:
		return host + "/" + owner + "/" + repo
	}
}

// isLotanRemote reports whether url names github.com tehomio/lotan.
func isLotanRemote(url string) bool {
	host, owner, repo, ok := ParseRemote(url)
	return ok && host == lotanSourceHost && owner == lotanSourceOwner && repo == lotanSourceRepo
}
