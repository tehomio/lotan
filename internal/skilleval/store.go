package skilleval

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/tehomio/lotan/internal/evalcore"
)

// The evidence store is a durable, content-addressed copy of verified child
// plan evidence that outlives the suite (and the worktree) that produced it.
// An entry lives at <store>/skills/<name>/<reuse-key>/<identity-digest>/ and
// holds exactly what copyEvidence copies, so it re-verifies like any reuse
// source. There is one entry per (content, run identity): a passing entry is
// replaced only by a newer passing one, a non-passing entry by a newer one
// or any pass, and a non-passing result never replaces a passing entry.
const (
	storeSkills = "skills"
	storeTmp    = ".tmp-"
	storeOld    = ".old-"
)

// GitEvidenceStore is the evidence store of the git repository holding dir:
// <git-common-dir>/lotan/eval-evidence, shared by every worktree of the
// repository and surviving any worktree's removal. ok is false when dir is
// not inside a git work tree or git cannot resolve it.
func GitEvidenceStore(dir string) (string, bool) {
	out, err := gitRun(dir, "rev-parse", "--path-format=absolute", "--git-common-dir")
	if err != nil {
		return "", false
	}
	common := strings.TrimSpace(out)
	if common == "" || !filepath.IsAbs(common) {
		return "", false
	}
	return filepath.Join(common, "lotan", "eval-evidence"), true
}

// storeEntries are the store's entry directories for one skill's reuse key;
// temporary and displaced entries and anything not a plain directory are
// skipped.
func storeEntries(store, name, key string) []string {
	if store == "" || !nameRE.MatchString(name) || !isHexDigest(key) {
		return nil
	}
	parent := filepath.Join(store, storeSkills, name, key)
	entries, err := os.ReadDir(parent)
	if err != nil {
		return nil
	}
	var out []string
	for _, e := range entries {
		if e.IsDir() && isHexDigest(e.Name()) {
			out = append(out, filepath.Join(parent, e.Name()))
		}
	}
	return out
}

func isHexDigest(s string) bool {
	if len(s) != 64 {
		return false
	}
	for _, c := range s {
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	return true
}

// evidencePasses reports whether a child plan's evidence scores a suite
// pass.
func evidencePasses(dir string) bool {
	sr, err := Score(dir)
	return err == nil && skillPasses(sr)
}

// supersedes reports whether evidence completed at completed (passing or
// not) should replace the store entry at dst: an absent or unverifiable
// entry always, a passing entry only by a newer pass, a non-passing entry
// by any pass or a newer non-pass.
func supersedes(dst string, completed time.Time, pass bool) bool {
	if _, err := os.Lstat(dst); errors.Is(err, fs.ErrNotExist) {
		return true
	}
	m, err := verifyEvidence(dst)
	if err != nil {
		return true
	}
	have, err := time.Parse(time.RFC3339Nano, m.CompletedAt)
	if err != nil {
		return true
	}
	switch old := evidencePasses(dst); {
	case old && !pass:
		return false
	case !old && pass:
		return true
	}
	return completed.After(have)
}

// publishEvidence copies the verified evidence of child plan src, for the
// suite entry e, into the store. Evidence whose manifest does not verify,
// names another skill or has an unknown identity is refused. The copy is
// written beside its destination and renamed into place; losing a race to
// an equal or better entry is success.
func publishEvidence(store, src string, e SuiteSkillEntry) error {
	if store == "" {
		return nil
	}
	m, err := verifyEvidence(src)
	if err != nil {
		return err
	}
	if !nameRE.MatchString(e.Name) || m.Skill != e.Name || !m.Identity.known() {
		return refusef("%s: run manifest is for another skill or has an unknown identity", src)
	}
	completed, err := time.Parse(time.RFC3339Nano, m.CompletedAt)
	if err != nil {
		return refusef("%s: run manifest completed_at: %v", src, err)
	}
	key, err := reuseKey(src, e)
	if err != nil {
		return err
	}
	parent := filepath.Join(store, storeSkills, e.Name, key)
	dst := filepath.Join(parent, evalcore.DigestJSON(m.Identity))
	pass := evidencePasses(src)
	if !supersedes(dst, completed, pass) {
		return nil
	}
	if err := os.MkdirAll(parent, 0o700); err != nil {
		return err
	}
	tmp := filepath.Join(parent, storeTmp+evalcore.RandHex(8))
	defer func() { _ = os.RemoveAll(tmp) }()
	if err := copyEvidence(src, tmp); err != nil {
		return err
	}
	if _, err := verifyEvidence(tmp); err != nil {
		return err
	}
	var lastErr error
	for range 3 {
		if lastErr = os.Rename(tmp, dst); lastErr == nil {
			return nil
		}
		if !supersedes(dst, completed, pass) {
			return nil // a concurrent publisher left an equal or better entry
		}
		old := filepath.Join(parent, storeOld+evalcore.RandHex(8))
		if err := os.Rename(dst, old); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return err
		}
		_ = os.RemoveAll(old)
	}
	return fmt.Errorf("%s: could not replace the store entry: %w", dst, lastErr)
}

// ingestSources publishes every verifiable, known-identity child plan (run
// or reused) of the reuse sources into the store, best effort.
func ingestSources(store string, sources []reuseSource) {
	if store == "" {
		return
	}
	for _, src := range sources {
		for _, e := range src.suite.Skills {
			d, ok := src.run.decision(e.Name)
			if !ok {
				continue
			}
			var dir string
			switch d.Decision {
			case DecisionRun:
				dir = filepath.Join(src.dir, suiteSkills, e.Name)
			case DecisionReused:
				dir = filepath.Join(src.dir, suiteReused, e.Name)
			default:
				continue
			}
			_ = publishEvidence(store, dir, e)
		}
	}
}

// publishRun publishes the evidence of every unit a suite run ran, passing
// or not, when the run identity is known; a failure is a progress warning,
// never a run error.
func publishRun(store string, id RunIdentity, units []*runUnit, entries map[string]SuiteSkillEntry, opts RunOptions) {
	if store == "" || !id.known() {
		return
	}
	for _, u := range units {
		if err := publishEvidence(store, u.dir, entries[u.name]); err != nil && opts.Progress != nil {
			_, _ = fmt.Fprintf(opts.Progress, "warning: evidence store: %s not published: %v\n", u.name, err)
		}
	}
}
