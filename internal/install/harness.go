package install

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"

	"golang.org/x/sys/unix"

	"github.com/tehomio/lotan/internal/fspath"
	"github.com/tehomio/lotan/internal/payload"
)

const (
	// harnessEnvPi names the pi harness's own override of its user directory.
	harnessEnvPi = "PI_CODING_AGENT_DIR"
	// harnessDirMode is the mode every directory created on the way to, or
	// below, a harness root is made with.
	harnessDirMode = 0o700
	// scopeDirMode is the mode every directory created below a scope root is
	// made with.
	scopeDirMode = 0o755
	// privateResourcesPrefix holds the user scope's private Pi resources;
	// directories created below the scope root on the way there are 0700.
	privateResourcesPrefix = ".shachar/pi-resources/"
	// lotanPrivateResourcesPrefix is the same directory under the .lotan/ core.
	lotanPrivateResourcesPrefix = ".lotan/pi-resources/"
	// reasonScopeRootMissingFmt refuses a harness directory below a scope root
	// that does not exist: a scope root is never created.
	reasonScopeRootMissingFmt = "%s does not exist; a scope root is never created"
)

// HarnessDirs holds each harness's resolved user-level directory: the
// destination a payload path under .lotan/harness/<harness>/ (or the legacy
// .shachar/harness/<harness>/) maps to.
// Resolve fills it for the user scope only (a repo-scope Target leaves it
// zero); an empty field means the directory could not be resolved (no home
// directory, a dangling symlink, or a Target built by hand), and an entry for
// that harness is then never read or written.
type HarnessDirs struct {
	// Pi is the pi harness user directory: PI_CODING_AGENT_DIR when it is a
	// non-empty absolute path, else <home>/.pi/agent, prefix-resolved.
	// PI_CODING_AGENT_DIR is trusted as the operator's own choice: its owner
	// and permissions are not checked (a shared or foreign-owned directory is
	// written into as found; only directories shachar creates are made 0700),
	// and it may coincide with or lie below the scope root, in which case
	// harness and scope entries share that tree.
	Pi string
	// Gemini is the prefix-resolved <home>/.gemini/config directory.
	Gemini string
	// Home is the prefix-resolved home directory (the user scope's root), or
	// "" when it cannot be resolved. A harness write passes through it but
	// never creates it.
	Home string
	// piCause says why Pi is "" when Resolve tried and failed to resolve it
	// (the prefix-resolution error of PI_CODING_AGENT_DIR or <home>/.pi/agent);
	// "" when Pi is resolved or nothing was attempted (a repo-scope Target or
	// one built by hand).
	piCause     string
	geminiCause string
}

// harnessPrefix is one row of the prefix table: payload paths beginning with
// prefix install below the directory dir picks out of a HarnessDirs; cause
// picks out why that directory is "" when Resolve could not resolve it.
type harnessPrefix struct {
	prefix string
	dir    func(HarnessDirs) string
	cause  func(HarnessDirs) string
}

// harnessPrefixes is the prefix table. Every prefix ends in "/".
// Both core directories are recognised: .lotan/harness/<harness>/ installs to
// the same user directory as the legacy .shachar/harness/<harness>/.
var harnessPrefixes = []harnessPrefix{
	{
		prefix: ".lotan/harness/pi/",
		dir:    func(h HarnessDirs) string { return h.Pi },
		cause:  func(h HarnessDirs) string { return h.piCause },
	},
	{
		prefix: ".shachar/harness/pi/",
		dir:    func(h HarnessDirs) string { return h.Pi },
		cause:  func(h HarnessDirs) string { return h.piCause },
	},
	{
		prefix: ".lotan/harness/gemini/",
		dir:    func(h HarnessDirs) string { return h.Gemini },
		cause:  func(h HarnessDirs) string { return h.geminiCause },
	},
	{
		prefix: ".shachar/harness/gemini/",
		dir:    func(h HarnessDirs) string { return h.Gemini },
		cause:  func(h HarnessDirs) string { return h.geminiCause },
	},
}

// payloadRoots is the payload root list Verify and the installed rule read; a
// var only so a test can add a synthetic harness root.
var payloadRoots = payload.Roots

// IsHarnessPath reports whether payload path p ("/"-separated) lies under a
// harness prefix, and so installs into a harness user directory rather than
// under the scope root. Init and verify destination reporting
// (tevel-k1swsz.7) is its consumer outside this package.
func IsHarnessPath(p string) bool {
	_, ok := lookupHarness(p)
	return ok
}

func lookupHarness(p string) (harnessPrefix, bool) {
	for _, h := range harnessPrefixes {
		if strings.HasPrefix(p, h.prefix) && len(p) > len(h.prefix) {
			return h, true
		}
	}
	return harnessPrefix{}, false
}

// resolveHarnessDirs computes HarnessDirs from the environment and the home
// user-scope home Resolve resolved once. It never fails: a directory it
// cannot resolve is left empty, with its own reason recorded, so only that
// harness's entries are refused rather than the whole scope.
func resolveHarnessDirs(home string) HarnessDirs {
	h := HarnessDirs{Home: home}
	pi := os.Getenv(harnessEnvPi)
	if pi == "" || !filepath.IsAbs(pi) {
		pi = filepath.Join(home, ".pi", "agent")
	}
	resolved, err := fspath.ResolvePrefix(pi)
	if err != nil {
		h.piCause = err.Error()
	} else {
		h.Pi = resolved
	}
	resolved, err = fspath.ResolvePrefix(filepath.Join(home, ".gemini", "config"))
	if err != nil {
		h.geminiCause = err.Error()
	} else {
		h.Gemini = resolved
	}
	return h
}

// placement is where one payload entry installs: rel ("/"-separated) below
// root, missing directories created with mode. prefix is the payload-relative
// path root stands for ("" for the scope root, the harness prefix including its
// trailing "/" for a harness root), so prefix+rel is the payload path refusals
// name. root is "" for a harness entry whose directory was never resolved;
// cause then says why ("" when nothing was attempted).
type placement struct {
	root, rel, prefix string
	mode              uint32
	cause             string
}

// place returns where payload path p ("/"-separated) installs: below its
// harness user directory when p lies under a harness prefix, otherwise below
// the scope root.
func (t Target) place(p string) placement {
	if h, ok := lookupHarness(p); ok {
		return placement{
			root:   h.dir(t.Harness),
			rel:    strings.TrimPrefix(p, h.prefix),
			prefix: h.prefix,
			mode:   harnessDirMode,
			cause:  h.cause(t.Harness),
		}
	}
	mode := uint32(scopeDirMode)
	if strings.HasPrefix(p, privateResourcesPrefix) || strings.HasPrefix(p, lotanPrivateResourcesPrefix) {
		mode = harnessDirMode
	}
	return placement{root: t.Root, rel: p, mode: mode}
}

// Split returns the destination root payload path p is written below, and p's
// "/"-separated path relative to that root. A scope entry splits into
// (t.Root, p); a harness entry into (its harness user directory, the rest of
// the path after the prefix). root is "" for a harness entry whose directory
// was never resolved.
func (t Target) Split(p string) (root, rel string) {
	pl := t.place(p)
	return pl.root, pl.rel
}

// HarnessDestination names where one harness payload root installs.
type HarnessDestination struct {
	Root string // payload-relative root, "/"-separated
	Path string // absolute destination directory (Target.Path(Root))
}

// HarnessDestinations lists every payload root under a harness prefix with
// its destination in t, sorted by Root. A root whose harness directory was
// never resolved is omitted. Init and verify destination reporting
// (tevel-k1swsz.7) is its consumer outside this package.
func (t Target) HarnessDestinations() []HarnessDestination {
	out := []HarnessDestination{}
	for _, r := range payloadRoots() {
		if !IsHarnessPath(r) {
			continue
		}
		if root, _ := t.Split(r); root == "" {
			continue
		}
		out = append(out, HarnessDestination{Root: r, Path: t.Path(r)})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Root < out[j].Root })
	return out
}

// NeverInstalled reports whether r looks like a scope nothing was ever
// installed into: every entry outside the harness prefixes is Missing and no
// Unexpected asset sits outside them. Harness assets live outside the
// scope root, in a harness user directory, so they never decide it either way.
func NeverInstalled(r Report) bool {
	n := 0
	for _, a := range r.Assets {
		if IsHarnessPath(a.Path) {
			continue
		}
		if a.State != Missing {
			return false
		}
		n++
	}
	return n > 0
}

// openHarnessRoot opens the harness user directory dir (absolute) without
// following any link, creating each missing component with mode 0700 except
// those in mustExist (scope roots), whose absence is a refusal. A symlink or
// non-directory component is a refusal naming that component; err is a real
// failure. On success the caller owns fd.
func openHarnessRoot(dir string, mustExist []string) (fd int, refusal string, err error) {
	if !filepath.IsAbs(dir) {
		return -1, fmt.Sprintf("harness directory %q is not an absolute path", dir), nil
	}
	fd, err = unix.Open("/", unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	if err != nil {
		return -1, "", err
	}
	walked := ""
	for _, c := range strings.Split(strings.TrimPrefix(filepath.Clean(dir), "/"), "/") {
		if c == "" {
			continue
		}
		walked += "/" + c
		if slices.Contains(mustExist, walked) {
			var st unix.Stat_t
			switch serr := unix.Fstatat(fd, c, &st, unix.AT_SYMLINK_NOFOLLOW); {
			case errors.Is(serr, unix.ENOENT):
				_ = unix.Close(fd)
				return -1, fmt.Sprintf(reasonScopeRootMissingFmt, walked), nil
			case serr != nil:
				_ = unix.Close(fd)
				return -1, "", serr
			}
		}
		child, ref, cerr := openChildDir(fd, c, walked, harnessDirMode)
		_ = unix.Close(fd)
		if cerr != nil || ref != "" {
			return -1, ref, cerr
		}
		fd = child
	}
	return fd, "", nil
}
