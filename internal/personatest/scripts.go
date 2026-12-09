package personatest

import (
	"bytes"
	"context"
	"errors"
	"io/fs"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"strings"
	"time"
)

// Script statuses.
const (
	StatusPassed  = "passed"
	StatusFailed  = "failed"
	StatusTimeout = "timeout"
	// StatusSkipped marks a discovered script that was not executed.
	StatusSkipped = "skipped"
	// StatusRefused marks a script that is, or sits below, a symlink; it is
	// never executed and fails the run.
	StatusRefused = "refused"
)

// maxOutput caps the output kept per script.
const maxOutput = 8 << 10

// scriptDirs are the evals subdirectories searched for test_* scripts.
var scriptDirs = []string{"scripts", "tests"}

// candidate is a discovered script: its result so far, and how to run it.
type candidate struct {
	result ScriptResult
	dir    string // absolute evals directory, the working directory
	argv   []string
}

// discover lists the test scripts of persona p: regular files named test_*
// directly inside evals/scripts/ or evals/tests/, that are .sh, .py or
// executable. All
// access goes through root, so nothing outside the target is read; a symlink
// (to anywhere) is refused rather than followed.
func discover(root *os.Root, rootDir string, p pkg) []candidate {
	var out []candidate
	evalsRel := p.evalsDir()
	if info, err := root.Lstat(evalsRel); err != nil || !info.IsDir() {
		if err == nil && info.Mode()&fs.ModeSymlink != 0 {
			out = append(out, refused(evalsRel, "directory is a symlink"))
		}
		return out
	}
	for _, d := range scriptDirs {
		dirRel := path.Join(evalsRel, d)
		info, err := root.Lstat(dirRel)
		if err != nil {
			continue
		}
		if info.Mode()&fs.ModeSymlink != 0 {
			out = append(out, refused(dirRel, "directory is a symlink"))
			continue
		}
		if !info.IsDir() {
			continue
		}
		entries, err := fs.ReadDir(root.FS(), dirRel)
		if err != nil {
			continue
		}
		for _, e := range entries {
			if !strings.HasPrefix(e.Name(), "test_") {
				continue
			}
			rel := path.Join(dirRel, e.Name())
			fi, err := root.Lstat(rel)
			if err != nil {
				continue
			}
			if fi.Mode()&fs.ModeSymlink != 0 {
				out = append(out, refused(rel, "script is a symlink"))
				continue
			}
			if !fi.Mode().IsRegular() {
				continue
			}
			argv, ok := command(filepath.Join(rootDir, filepath.FromSlash(rel)), fi.Mode())
			if !ok {
				continue
			}
			out = append(out, candidate{
				result: ScriptResult{Path: rel},
				dir:    filepath.Join(rootDir, filepath.FromSlash(evalsRel)),
				argv:   argv,
			})
		}
	}
	return out
}

func refused(rel, reason string) candidate {
	return candidate{result: ScriptResult{Path: rel, Status: StatusRefused, ExitCode: -1, Reason: reason}}
}

// command picks how to run a script: an executable file runs directly, else
// .sh runs under sh and .py under python3. A file that is none of these is
// not a test script.
func command(abs string, mode fs.FileMode) ([]string, bool) {
	switch {
	case mode&0o111 != 0:
		return []string{abs}, true
	case strings.HasSuffix(abs, ".sh"):
		return []string{"sh", abs}, true
	case strings.HasSuffix(abs, ".py"):
		return []string{"python3", abs}, true
	}
	return nil, false
}

// execute runs one script in its evals directory with a scrubbed
// environment (PATH, LANG and a fresh scratch HOME and TMPDIR), killing its
// whole process group on timeout and once it exits.
func execute(c candidate, timeout time.Duration) ScriptResult {
	res := c.result
	scratch, err := os.MkdirTemp("", "personatest-")
	if err != nil {
		res.Status, res.ExitCode, res.Reason = StatusFailed, -1, "cannot create scratch dir: "+err.Error()
		return res
	}
	defer func() { _ = os.RemoveAll(scratch) }()
	tmp := filepath.Join(scratch, "tmp")
	if err := os.Mkdir(tmp, 0o700); err != nil {
		res.Status, res.ExitCode, res.Reason = StatusFailed, -1, "cannot create scratch dir: "+err.Error()
		return res
	}

	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, c.argv[0], c.argv[1:]...)
	cmd.Dir = c.dir
	cmd.Env = scrubbedEnv(scratch, tmp)
	out := &capped{}
	cmd.Stdout, cmd.Stderr = out, out
	cmd.WaitDelay = 2 * time.Second
	isolate(cmd)

	if err := cmd.Start(); err != nil {
		res.Status, res.ExitCode, res.Reason = StatusFailed, -1, "cannot start: "+err.Error()
		return res
	}
	err = cmd.Wait()
	teardown(cmd.Process.Pid) // stragglers the script left behind
	res.Output = out.String()
	var exit *exec.ExitError
	switch {
	case err == nil:
		res.Status = StatusPassed
	case ctx.Err() != nil:
		res.Status, res.ExitCode, res.Reason = StatusTimeout, -1, "exceeded "+timeout.String()
	case errors.As(err, &exit):
		res.Status, res.ExitCode = StatusFailed, exit.ExitCode()
	default:
		res.Status, res.ExitCode, res.Reason = StatusFailed, -1, err.Error()
	}
	return res
}

// scrubbedEnv is the whole environment a script sees.
func scrubbedEnv(home, tmp string) []string {
	p := os.Getenv("PATH")
	if p == "" {
		p = "/usr/local/bin:/usr/bin:/bin"
	}
	lang := os.Getenv("LANG")
	if lang == "" {
		lang = "C"
	}
	return []string{"PATH=" + p, "LANG=" + lang, "HOME=" + home, "TMPDIR=" + tmp}
}

// capped keeps the first maxOutput bytes written and discards the rest. Write
// always reports the full length consumed, so the copying goroutine never sees
// a short write and the script's pipe keeps draining.
type capped struct {
	buf       bytes.Buffer
	truncated bool
}

func (c *capped) Write(p []byte) (int, error) {
	n := len(p)
	if room := maxOutput - c.buf.Len(); room < n {
		c.truncated = true
		p = p[:max(room, 0)]
	}
	c.buf.Write(p)
	return n, nil
}

func (c *capped) String() string {
	s := strings.TrimSpace(strings.ToValidUTF8(c.buf.String(), "\uFFFD"))
	if c.truncated {
		s += "\n[output truncated]"
	}
	return s
}

// slashJoin joins root-relative slash paths; "." is the root itself.
func slashJoin(a, b string) string {
	if a == "." {
		return b
	}
	return path.Join(a, b)
}
