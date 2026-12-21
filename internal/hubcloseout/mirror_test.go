package hubcloseout

import (
	"context"
	"encoding/base64"
	"errors"
	"net/http"
	"net/http/cgi"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/tehomio/lotan/internal/hubstore"
	"github.com/tehomio/lotan/internal/process"
)

func TestNormalizeMirrorRemoteURL(t *testing.T) {
	for name, tc := range map[string]struct {
		repo hubstore.Repo
		host string
		want string
	}{
		"absolute path":        {repo: hubstore.Repo{GitRemoteURL: "/srv/git/up.git"}, want: "/srv/git/up.git"},
		"relative path":        {repo: hubstore.Repo{GitRemoteURL: "../up.git"}, want: "../up.git"},
		"file url":             {repo: hubstore.Repo{GitRemoteURL: "file:///srv/up.git"}, want: "file:///srv/up.git"},
		"https kept":           {repo: hubstore.Repo{GitRemoteURL: "https://git.example.com/o/r.git"}, want: "https://git.example.com/o/r.git"},
		"loopback http kept":   {repo: hubstore.Repo{GitRemoteURL: "http://127.0.0.1:8080/o/r.git"}, want: "http://127.0.0.1:8080/o/r.git"},
		"localhost http kept":  {repo: hubstore.Repo{GitRemoteURL: "http://localhost:3000/o/r"}, want: "http://localhost:3000/o/r"},
		"scp ssh":              {repo: hubstore.Repo{GitRemoteURL: "git@github.com:acme/widget.git"}, want: "https://github.com/acme/widget.git"},
		"scp ssh without .git": {repo: hubstore.Repo{GitRemoteURL: "git@ghe.example.com:acme/widget"}, want: "https://ghe.example.com/acme/widget.git"},
		"scp without user":     {repo: hubstore.Repo{GitRemoteURL: "github.com:acme/widget.git"}, want: "https://github.com/acme/widget.git"},
		"ssh url":              {repo: hubstore.Repo{GitRemoteURL: "ssh://git@github.com/acme/widget.git"}, want: "https://github.com/acme/widget.git"},
		"ssh url with port":    {repo: hubstore.Repo{GitRemoteURL: "ssh://git@ghe.example.com:2222/acme/widget"}, want: "https://ghe.example.com/acme/widget.git"},
		"empty from name":      {repo: hubstore.Repo{HubRepoID: "hub-1", RepoName: "acme/widget"}, want: "https://github.com/acme/widget.git"},
		"empty from id":        {repo: hubstore.Repo{HubRepoID: "acme/widget"}, want: "https://github.com/acme/widget.git"},
		"empty name wins":      {repo: hubstore.Repo{HubRepoID: "x/y", RepoName: "acme/widget"}, want: "https://github.com/acme/widget.git"},
		"empty default host":   {repo: hubstore.Repo{HubRepoID: "acme/widget"}, host: "ghe.example.com", want: "https://ghe.example.com/acme/widget.git"},
		"empty strips .git":    {repo: hubstore.Repo{HubRepoID: "acme/widget.git"}, want: "https://github.com/acme/widget.git"},
	} {
		got, err := NormalizeMirrorRemoteURL(tc.repo, tc.host)
		if err != nil || got != tc.want {
			t.Errorf("%s: got %q, %v; want %q", name, got, err, tc.want)
		}
	}
}

func TestNormalizeMirrorRemoteURLRefuses(t *testing.T) {
	for name, repo := range map[string]hubstore.Repo{
		"leading dash":          {GitRemoteURL: "--upload-pack=touch /tmp/x"},
		"leading dash url":      {GitRemoteURL: "-oProxyCommand=x@host:o/r"},
		"newline":               {GitRemoteURL: "https://example.com/o/r.git\nx"},
		"space":                 {GitRemoteURL: "https://example.com/o r.git"},
		"escape":                {GitRemoteURL: "https://example.com/o/r\x1b[2J"},
		"https userinfo":        {GitRemoteURL: "https://user:pw@example.com/o/r.git"},
		"https token userinfo":  {GitRemoteURL: "https://ghp_abc@example.com/o/r.git"},
		"loopback userinfo":     {GitRemoteURL: "http://u@127.0.0.1:1/o/r"},
		"ssh password":          {GitRemoteURL: "ssh://git:pw@example.com/o/r"},
		"remote http":           {GitRemoteURL: "http://example.com/o/r.git"},
		"ext transport":         {GitRemoteURL: "ext::sh -c touch% /tmp/x"},
		"ext transport no ws":   {GitRemoteURL: "ext::sh"},
		"git protocol":          {GitRemoteURL: "git://example.com/o/r.git"},
		"scp deep path":         {GitRemoteURL: "git@example.com:a/b/c.git"},
		"scp dotdot":            {GitRemoteURL: "git@example.com:../r.git"},
		"bare owner/repo":       {GitRemoteURL: "acme/widget"},
		"empty without name":    {HubRepoID: "hub-1"},
		"empty three segments":  {HubRepoID: "a/b/c"},
		"empty dotdot":          {HubRepoID: "../r"},
		"empty dash":            {HubRepoID: "-x/y", RepoName: "-x/y"},
		"empty ws in name":      {HubRepoID: "a b/c"},
		"empty name only slash": {HubRepoID: "/"},
	} {
		if got, err := NormalizeMirrorRemoteURL(repo, ""); err == nil {
			t.Errorf("%s: accepted, got %q", name, got)
		}
	}
	if _, err := NormalizeMirrorRemoteURL(hubstore.Repo{HubRepoID: "a/b"}, "evil.com/x"); err == nil {
		t.Error("a forge host with a path was accepted")
	}
}

// envRunner records the Options of every command and fails those fail names.
type envRunner struct {
	calls []process.Options
	argvs [][]string
	fail  func(argv []string) error
}

func (r *envRunner) Run(argv []string, opts process.Options) (process.CommandResult, error) {
	r.calls = append(r.calls, opts)
	r.argvs = append(r.argvs, argv)
	if r.fail != nil {
		if err := r.fail(argv); err != nil {
			return process.CommandResult{Argv: argv}, err
		}
	}
	return process.CommandResult{Argv: argv}, nil
}

func (r *envRunner) lastEnv(t *testing.T) map[string]string {
	t.Helper()
	if len(r.calls) == 0 {
		t.Fatal("no git command ran")
	}
	return r.calls[len(r.calls)-1].Env
}

func clearGitAmbient(t *testing.T) {
	t.Helper()
	for _, name := range []string{
		"GH_TOKEN", "GITHUB_TOKEN", "SSL_CERT_FILE", "SSL_CERT_DIR",
		"HTTP_PROXY", "HTTPS_PROXY", "NO_PROXY", "http_proxy", "https_proxy", "no_proxy",
	} {
		t.Setenv(name, "")
		_ = os.Unsetenv(name)
	}
}

func TestMirrorGitEnvIsolationAndTLSSettings(t *testing.T) {
	clearGitAmbient(t)
	t.Setenv("HOME", "")
	t.Setenv("HTTPS_PROXY", "http://proxy.internal:3128")
	t.Setenv("no_proxy", "localhost")
	t.Setenv("SSL_CERT_FILE", "/ambient/ca.pem")
	t.Setenv("SSL_CERT_DIR", "/ambient/certs")
	t.Setenv("GIT_CONFIG_GLOBAL", "/home/someone/.gitconfig")
	dir := filepath.Join(t.TempDir(), "mirrors")
	run := &envRunner{}
	m := &Mirrors{Dir: dir, Runner: run}
	repo := hubstore.Repo{HubRepoID: "acme/widget"}
	if err := m.WithContext(context.Background(), repo, func(string, process.Runner) error { return nil }); err != nil {
		t.Fatal(err)
	}
	if got := run.argvs[0]; got[len(got)-2] != "https://github.com/acme/widget.git" {
		t.Errorf("clone argv %v does not clone the synthesized https URL", got)
	}
	env := run.lastEnv(t)
	for name, want := range map[string]string{
		"GIT_CONFIG_NOSYSTEM": "1", "GIT_CONFIG_GLOBAL": "/dev/null", "HOME": dir,
		"GIT_TERMINAL_PROMPT": "0", "HTTPS_PROXY": "http://proxy.internal:3128", "no_proxy": "localhost",
		"SSL_CERT_FILE": "/ambient/ca.pem", "SSL_CERT_DIR": "/ambient/certs",
	} {
		if env[name] != want {
			t.Errorf("%s = %q, want %q", name, env[name], want)
		}
	}
	for _, name := range []string{"GIT_CONFIG_COUNT", "GIT_CONFIG_KEY_0", "GIT_SSL_CAINFO", "GIT_SSL_CAPATH"} {
		if v, ok := env[name]; ok {
			t.Errorf("%s = %q set without a token or CA", name, v)
		}
	}

	// A configured CA replaces the ambient bundle.
	run = &envRunner{}
	m = &Mirrors{Dir: dir, Runner: run, CACert: "/etc/hub/ca.pem", CAPath: "/etc/hub/certs"}
	if err := m.WithContext(context.Background(), repo, func(string, process.Runner) error { return nil }); err != nil {
		t.Fatal(err)
	}
	env = run.lastEnv(t)
	if env["GIT_SSL_CAINFO"] != "/etc/hub/ca.pem" || env["GIT_SSL_CAPATH"] != "/etc/hub/certs" {
		t.Errorf("CA env = %q %q", env["GIT_SSL_CAINFO"], env["GIT_SSL_CAPATH"])
	}
	if _, ok := env["SSL_CERT_FILE"]; ok {
		t.Error("ambient SSL_CERT_FILE forwarded next to CACert")
	}
	if _, ok := env["SSL_CERT_DIR"]; ok {
		t.Error("ambient SSL_CERT_DIR forwarded next to CAPath")
	}

	// HOME "/" is as unusable as an unset one; a real HOME is kept.
	t.Setenv("HOME", "/")
	run = &envRunner{}
	if err := (&Mirrors{Dir: dir, Runner: run}).WithContext(context.Background(), repo, func(string, process.Runner) error { return nil }); err != nil {
		t.Fatal(err)
	}
	if got := run.lastEnv(t)["HOME"]; got != dir {
		t.Errorf("HOME=/ became %q, want %q", got, dir)
	}
	t.Setenv("HOME", "/home/hub")
	run = &envRunner{}
	if err := (&Mirrors{Dir: dir, Runner: run}).WithContext(context.Background(), repo, func(string, process.Runner) error { return nil }); err != nil {
		t.Fatal(err)
	}
	if got := run.lastEnv(t)["HOME"]; got != "/home/hub" {
		t.Errorf("HOME = %q, want it kept", got)
	}
}

func TestMirrorTokenInjectionIsEnvOnlyAndSkipsAmbientTokens(t *testing.T) {
	clearGitAmbient(t)
	t.Setenv("GH_TOKEN", "ambient-gh")
	t.Setenv("GITHUB_TOKEN", "ambient-github")
	const tok = "tok-123"
	b64 := base64.StdEncoding.EncodeToString([]byte("x-access-token:" + tok))
	var calls int
	tokenFunc := func(context.Context) (string, error) { calls++; return tok, nil }

	run := &envRunner{}
	m := &Mirrors{Dir: t.TempDir(), Runner: run, TokenFunc: tokenFunc, CredentialHelper: "!true"}
	repo := hubstore.Repo{HubRepoID: "acme/widget", GitRemoteURL: "git@ghe.example.com:acme/widget.git"}
	if err := m.WithContext(context.Background(), repo, func(_ string, r process.Runner) error {
		_, err := r.Run([]string{"git", "fetch"}, process.Options{})
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if calls != 1 {
		t.Errorf("TokenFunc called %d times, want once per session", calls)
	}
	for i, opts := range run.calls {
		env := opts.Env
		if env["GIT_CONFIG_COUNT"] != "1" ||
			env["GIT_CONFIG_KEY_0"] != "http.https://ghe.example.com.extraHeader" ||
			env["GIT_CONFIG_VALUE_0"] != "Authorization: Basic "+b64 {
			t.Errorf("command %d: GIT_CONFIG_* = %q %q %q", i, env["GIT_CONFIG_COUNT"], env["GIT_CONFIG_KEY_0"], env["GIT_CONFIG_VALUE_0"])
		}
		if _, ok := env["GH_TOKEN"]; ok {
			t.Errorf("command %d forwarded ambient GH_TOKEN", i)
		}
		if _, ok := env["GITHUB_TOKEN"]; ok {
			t.Errorf("command %d forwarded ambient GITHUB_TOKEN", i)
		}
		for _, a := range run.argvs[i] {
			if strings.Contains(a, tok) || strings.Contains(a, b64) {
				t.Errorf("command %d carries the credential in argv %v", i, run.argvs[i])
			}
		}
	}

	// Without a TokenFunc the ambient tokens still reach the credential helper.
	run = &envRunner{}
	if err := (&Mirrors{Dir: t.TempDir(), Runner: run}).WithContext(context.Background(), repo, func(string, process.Runner) error { return nil }); err != nil {
		t.Fatal(err)
	}
	if env := run.lastEnv(t); env["GH_TOKEN"] != "ambient-gh" || env["GITHUB_TOKEN"] != "ambient-github" {
		t.Errorf("ambient tokens not forwarded without a TokenFunc: %v", env)
	}

	// A local upstream has no origin to scope a token to: no token is fetched or sent.
	calls = 0
	run = &envRunner{}
	local := hubstore.Repo{HubRepoID: "acme/widget", GitRemoteURL: "/srv/git/up.git"}
	if err := (&Mirrors{Dir: t.TempDir(), Runner: run, TokenFunc: tokenFunc}).WithContext(context.Background(), local, func(string, process.Runner) error { return nil }); err != nil {
		t.Fatal(err)
	}
	if _, ok := run.lastEnv(t)["GIT_CONFIG_COUNT"]; ok || calls != 0 {
		t.Errorf("token used for a local remote (calls=%d)", calls)
	}

	// A token error fails the session before any git runs.
	run = &envRunner{}
	boom := &Mirrors{Dir: t.TempDir(), Runner: run, TokenFunc: func(context.Context) (string, error) { return "", errors.New("mint failed") }}
	if err := boom.WithContext(context.Background(), repo, func(string, process.Runner) error { return nil }); err == nil || !strings.Contains(err.Error(), "mint failed") || len(run.calls) != 0 {
		t.Errorf("token error: err=%v, git commands=%d", err, len(run.calls))
	}
}

func TestMirrorErrorsAreScrubbedAndStayCommandFailed(t *testing.T) {
	clearGitAmbient(t)
	const tok = "s3cr3t-token-value"
	b64 := base64.StdEncoding.EncodeToString([]byte("x-access-token:" + tok))
	leak := "fatal: unable to access: " + tok + " and " + b64 + "\n" +
		"=> Send header: Authorization: Basic Zm9vOmJhcg==\n" +
		"saw ghp_abcdefghijklmnop1234 and github_pat_abcdefghijklmnop1234\n" +
		"clone https://user:pw@example.com/o/r.git failed \x1b]0;pwned\x07\x1b[31mred"
	failure := &process.CommandFailed{Result: process.CommandResult{
		Argv: []string{"git", "fetch"}, ReturnCode: 128, Stdout: "out " + tok, Stderr: leak,
	}}
	run := &envRunner{fail: func(argv []string) error {
		if argv[len(argv)-1] == "fetch" {
			return failure
		}
		return nil
	}}
	m := &Mirrors{Dir: t.TempDir(), Runner: run, TokenFunc: func(context.Context) (string, error) { return tok, nil }}
	repo := hubstore.Repo{HubRepoID: "acme/widget"}
	var res process.CommandResult
	var runErr error
	err := m.WithContext(context.Background(), repo, func(_ string, r process.Runner) error {
		res, runErr = r.Run([]string{"git", "fetch"}, process.Options{})
		return runErr
	})
	if err == nil {
		t.Fatal("expected the fetch failure")
	}
	var failed *process.CommandFailed
	if !errors.As(runErr, &failed) || !errors.As(err, &failed) {
		t.Fatalf("scrubbed error is no longer a *process.CommandFailed: %T %v", runErr, runErr)
	}
	if failed.Result.ReturnCode != 128 {
		t.Errorf("return code %d lost", failed.Result.ReturnCode)
	}
	for name, text := range map[string]string{
		"error": err.Error(), "stderr": failed.Result.Stderr, "stdout": failed.Result.Stdout,
		"result stderr": res.Stderr, "describe": failed.Result.Describe(),
	} {
		for _, secret := range []string{tok, b64, "Zm9vOmJhcg==", "ghp_abcdefghijklmnop1234", "github_pat_abcdefghijklmnop1234", "user:pw", "\x1b", "\x07"} {
			if strings.Contains(text, secret) {
				t.Errorf("%s leaks %q: %q", name, secret, text)
			}
		}
	}
	if !strings.Contains(failed.Result.Stderr, "fatal: unable to access") {
		t.Errorf("scrubbing dropped the diagnostic: %q", failed.Result.Stderr)
	}
	if failure.Result.Stderr != leak {
		t.Error("the original failure was mutated")
	}

	// A non-CommandFailed error is scrubbed too and keeps its identity.
	cause := context.DeadlineExceeded
	run = &envRunner{fail: func([]string) error { return errors.Join(cause, errors.New("token "+tok)) }}
	err = (&Mirrors{Dir: t.TempDir(), Runner: run, TokenFunc: func(context.Context) (string, error) { return tok, nil }}).
		WithContext(context.Background(), repo, func(string, process.Runner) error { return nil })
	if err == nil || strings.Contains(err.Error(), tok) || !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("non-CommandFailed error: %v", err)
	}
}

// authRecorder serves bare upstream root over smart HTTP (git http-backend),
// recording every request's Authorization header and, when want is set,
// refusing a request that does not carry it.
type authRecorder struct {
	mu   sync.Mutex
	auth []string
	want string
}

func (a *authRecorder) seen() []string {
	a.mu.Lock()
	defer a.mu.Unlock()
	return append([]string(nil), a.auth...)
}

func (a *authRecorder) wrap(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got := r.Header.Get("Authorization")
		a.mu.Lock()
		a.auth = append(a.auth, got)
		a.mu.Unlock()
		if a.want != "" && got != a.want {
			w.Header().Set("WWW-Authenticate", `Basic realm="git"`)
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		if next == nil {
			http.NotFound(w, r)
			return
		}
		next.ServeHTTP(w, r)
	})
}

func gitBackendHandler(t *testing.T, root string) http.Handler {
	t.Helper()
	execPath, err := exec.Command("git", "--exec-path").Output()
	if err != nil {
		t.Fatal(err)
	}
	return &cgi.Handler{
		Path:       filepath.Join(strings.TrimSpace(string(execPath)), "git-http-backend"),
		Env:        []string{"GIT_PROJECT_ROOT=" + root, "GIT_HTTP_EXPORT_ALL=1"},
		InheritEnv: []string{"PATH"},
	}
}

func TestMirrorAuthenticatesOverHTTPOnlyToItsOrigin(t *testing.T) {
	clearGitAmbient(t)
	t.Setenv("GH_TOKEN", "ambient-must-not-be-used")
	upstream, _, repo := archiveUpstream(t)
	const tok = "tok-http-123"
	b64 := base64.StdEncoding.EncodeToString([]byte("x-access-token:" + tok))
	auth := &authRecorder{want: "Basic " + b64}
	srv := httptest.NewServer(auth.wrap(gitBackendHandler(t, filepath.Dir(upstream))))
	t.Cleanup(srv.Close)
	other := &authRecorder{}
	otherSrv := httptest.NewServer(other.wrap(nil))
	t.Cleanup(otherSrv.Close)
	repo.GitRemoteURL = srv.URL + "/" + filepath.Base(upstream)

	// Without the token the forge refuses: no prompt, no hang, and a clean error.
	bare := &Mirrors{Dir: filepath.Join(t.TempDir(), "mirrors")}
	if err := bare.With(repo, func(string, process.Runner) error { return nil }); err == nil {
		t.Fatal("the mirror authenticated with no token")
	}

	mirrors := &Mirrors{
		Dir:       filepath.Join(t.TempDir(), "mirrors"),
		TokenFunc: func(context.Context) (string, error) { return tok, nil },
	}
	var path string
	if err := mirrors.WithContext(context.Background(), repo, func(p string, runner process.Runner) error {
		path = p
		if r, err := runner.Run([]string{"git", "-C", p, "rev-parse", "--verify", "refs/remotes/origin/" + branch}, process.Options{}); err != nil || strings.TrimSpace(r.Stdout) == "" {
			t.Errorf("the epic branch was not mirrored: %v", err)
		}
		// The same runner sends the header to its origin only.
		_, err := runner.Run([]string{"git", "ls-remote", otherSrv.URL + "/x.git"}, process.Options{})
		if err == nil {
			t.Error("ls-remote of the foreign origin unexpectedly succeeded")
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if seen := auth.seen(); len(seen) == 0 || seen[len(seen)-1] != "Basic "+b64 {
		t.Errorf("origin saw Authorization %q", seen)
	}
	foreign := other.seen()
	if len(foreign) == 0 {
		t.Fatal("the foreign origin was never contacted")
	}
	for _, h := range foreign {
		if h != "" {
			t.Errorf("the foreign origin received Authorization %q", h)
		}
	}
	// A refresh reuses the mirror and authenticates again.
	if err := mirrors.WithContext(context.Background(), repo, func(string, process.Runner) error { return nil }); err != nil {
		t.Fatalf("refresh: %v", err)
	}

	// Nothing credential-shaped was persisted in the mirror.
	filepath.WalkDir(path, func(p string, d os.DirEntry, err error) error { //nolint:errcheck // best-effort walk; read errors surface below
		if err != nil || d.IsDir() {
			return nil
		}
		data, rerr := os.ReadFile(p) //nolint:gosec // a file of the test's own mirror
		if rerr != nil {
			return nil
		}
		for _, secret := range []string{tok, b64, "extraHeader", "Authorization", "ambient-must-not-be-used"} {
			if strings.Contains(string(data), secret) {
				t.Errorf("%s contains %q", p, secret)
			}
		}
		return nil
	})
}

// TestMirrorIgnoresAmbientGlobalGitConfig proves a mirror's real git never
// reads the ambient user's global config: a hostile ~/.gitconfig redirects the
// upstream (url.insteadOf) to a missing path, which would fail the clone and
// fetch if it were honoured.
func TestMirrorIgnoresAmbientGlobalGitConfig(t *testing.T) {
	clearGitAmbient(t)
	upstream, _, repo := archiveUpstream(t)
	home := t.TempDir()
	hostile := "[url \"" + filepath.Join(home, "no-such-remote") + "\"]\n\tinsteadOf = " + upstream + "\n"
	if err := os.WriteFile(filepath.Join(home, ".gitconfig"), []byte(hostile), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", home)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, "xdg"))
	mirrors := &Mirrors{Dir: filepath.Join(t.TempDir(), "mirrors")}
	for _, round := range []string{"clone", "fetch"} {
		var got string
		if err := mirrors.With(repo, func(p string, runner process.Runner) error {
			r, err := runner.Run([]string{"git", "-C", p, "rev-parse", "--verify", "refs/remotes/origin/main"}, process.Options{})
			got = strings.TrimSpace(r.Stdout)
			return err
		}); err != nil {
			t.Fatalf("%s: ambient global git config was honoured: %v", round, err)
		}
		if got == "" {
			t.Errorf("%s: origin/main not mirrored", round)
		}
	}
}

// acquireTimeout bounds every wait in the AcquireWorktree tests: a lock that
// is never released fails the test instead of hanging the run.
const acquireTimeout = 10 * time.Second

// remoteRewriter stands in for the forge: it swaps the https remote URL for
// the local upstream in every git argv, so the mirror syncs offline while the
// session still sees an https origin and calls TokenFunc.
type remoteRewriter struct {
	inner    process.Runner
	from, to string
	// ran, when set, gets a non-blocking signal for every git command: git
	// only runs once a session holds the repo lock.
	ran chan<- struct{}
}

func (r remoteRewriter) Run(argv []string, opts process.Options) (process.CommandResult, error) {
	if r.ran != nil {
		select {
		case r.ran <- struct{}{}:
		default:
		}
	}
	out := make([]string, len(argv))
	for i, a := range argv {
		if a == r.from {
			a = r.to
		}
		out[i] = a
	}
	return r.inner.Run(out, opts)
}

func TestAcquireWorktreeHoldsTheRepoLockUntilClose(t *testing.T) {
	upstream, _, repo := archiveUpstream(t)
	const remote = "https://forge.example.com/acme/widget.git"
	repo.GitRemoteURL = remote
	// reached is signalled by TokenFunc, which runs right before the repo
	// lock is taken in every session; ran is signalled by every git command.
	reached := make(chan struct{}, 8)
	ran := make(chan struct{}, 64)
	mirrors := &Mirrors{
		Dir:       filepath.Join(t.TempDir(), "mirrors"),
		Runner:    remoteRewriter{inner: process.Default, from: remote, to: upstream, ran: ran},
		TokenFunc: func(context.Context) (string, error) { reached <- struct{}{}; return "tok", nil },
		// No credential helper: the rewritten remote is local, nothing to authenticate.
		CredentialHelper: "!true",
	}
	first, err := mirrors.AcquireWorktree(context.Background(), repo, "origin/"+branch)
	if err != nil {
		t.Fatal(err)
	}
	<-reached // first's own TokenFunc call
	for drained := false; !drained; {
		select {
		case <-ran: // first's own git commands
		default:
			drained = true
		}
	}

	acquired := make(chan *ManagedWorktree, 1)
	failed := make(chan error, 1)
	go func() {
		w, err := mirrors.AcquireWorktree(context.Background(), repo, "origin/"+branch)
		if err != nil {
			failed <- err
			return
		}
		acquired <- w
	}()
	select {
	case <-reached: // the second acquire is at the lock attempt
	case err := <-failed:
		t.Fatalf("second AcquireWorktree failed while first is open: %v", err)
	case <-time.After(acquireTimeout):
		t.Fatal("second AcquireWorktree never reached the lock")
	}
	// A second acquire that got past the lock would run git right away; it
	// must not, and must not complete, while first is open. The bounded wait
	// only detects a violation: a correct lock never signals here.
	select {
	case <-ran:
		t.Fatal("second AcquireWorktree ran git while the first still holds the repo lock")
	case w := <-acquired:
		_ = w.Close()
		t.Fatal("second AcquireWorktree got the mirror before the first Close")
	case err := <-failed:
		t.Fatalf("second AcquireWorktree failed while first is open: %v", err)
	case <-time.After(2 * time.Second):
	}

	if err := first.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	select {
	case w := <-acquired:
		if err := w.Close(); err != nil {
			t.Fatalf("second Close: %v", err)
		}
	case err := <-failed:
		t.Fatalf("second AcquireWorktree failed after the first Close: %v", err)
	case <-time.After(acquireTimeout):
		t.Fatal("second AcquireWorktree never acquired after the first Close")
	}
}

func TestAcquireWorktreeCloseIsIdempotentAndRemovesTheTree(t *testing.T) {
	_, _, repo := archiveUpstream(t)
	mirrors := &Mirrors{Dir: filepath.Join(t.TempDir(), "mirrors")}
	w, err := mirrors.AcquireWorktree(context.Background(), repo, "origin/"+branch)
	if err != nil {
		t.Fatal(err)
	}
	dir := w.Dir()
	if _, err := os.Stat(filepath.Join(dir, "feature.txt")); err != nil {
		t.Fatalf("worktree not checked out: %v", err)
	}
	if head, err := w.Head(); err != nil || head == "" {
		t.Fatalf("Head = %q, %v", head, err)
	}
	if err := w.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if err := w.Close(); err != nil {
		t.Fatalf("second Close: %v", err)
	}
	if _, err := os.Stat(dir); !os.IsNotExist(err) {
		t.Errorf("worktree %s still exists after Close", dir)
	}
	// The mutex was released exactly once: a new acquire succeeds at once.
	done := make(chan error, 1)
	go func() {
		w2, err := mirrors.AcquireWorktree(context.Background(), repo, "origin/"+branch)
		if err == nil {
			err = w2.Close()
		}
		done <- err
	}()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("re-acquire after Close: %v", err)
		}
	case <-time.After(acquireTimeout):
		t.Fatal("mutex still held after Close")
	}
}

func TestAcquireWorktreeFailureReleasesTheLockAndLeavesNothingOnDisk(t *testing.T) {
	_, _, repo := archiveUpstream(t)
	dir := filepath.Join(t.TempDir(), "mirrors")
	mirrors := &Mirrors{Dir: dir}
	if _, err := mirrors.AcquireWorktree(context.Background(), repo, "origin/no-such-branch"); err == nil {
		t.Fatal("a worktree of a missing ref was opened")
	}
	if _, err := mirrors.AcquireWorktree(context.Background(), repo, "-bad"); err == nil {
		t.Fatal("an option-like ref was accepted")
	}
	leftovers, _ := filepath.Glob(filepath.Join(dir, "worktree-*"))
	if len(leftovers) != 0 {
		t.Errorf("worktree directories left behind: %v", leftovers)
	}
	done := make(chan error, 1)
	go func() { done <- mirrors.With(repo, func(string, process.Runner) error { return nil }) }()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("mirror unusable after a failed acquire: %v", err)
		}
	case <-time.After(acquireTimeout):
		t.Fatal("the repo mutex leaked from a failed AcquireWorktree")
	}
}
