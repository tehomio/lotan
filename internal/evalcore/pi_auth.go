package evalcore

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"time"
)

const (
	// maxAuthStoreBytes caps a Pi auth store read; a real store holds a few
	// hundred bytes per login.
	maxAuthStoreBytes = 64 << 10
	// minSecretBytes is the shortest stored string that is masked.
	minSecretBytes = 8
	// hostRefreshTimeout bounds one host-side token refresh.
	hostRefreshTimeout = 30 * time.Second
	// hostRefreshMargin is how much longer than the trial timeout a refreshed
	// access token must stay valid.
	hostRefreshMargin = 10 * time.Minute
	authFileName      = "auth.json"
)

// secretKeyWords mark a key whose string values are secrets, matched
// case-insensitively anywhere in the key.
var secretKeyWords = []string{"access", "refresh", "token", "key", "secret", "password"}

// HostPiAgentDir is the operator's Pi agent directory: the PI_CODING_AGENT_DIR
// value when it is a non-empty absolute path, else <home>/.pi/agent, or ""
// when home is "" too.
func HostPiAgentDir(getenv func(string) string, home string) string {
	if d := getenv("PI_CODING_AGENT_DIR"); d != "" && filepath.IsAbs(d) {
		return d
	}
	if home == "" {
		return ""
	}
	return filepath.Join(home, ".pi", "agent")
}

// HostPiLogin reports whether <dir>/auth.json exists and holds at least one
// login a trial would be seeded with. A missing file (or an empty dir) is
// (false, nil); an unusable one is a refusal that names the path and a fixed
// reason, never the file's content.
func HostPiLogin(dir string) (bool, error) {
	if dir == "" {
		return false, nil
	}
	store, present, err := readHostStore(dir)
	if err != nil || !present {
		return false, err
	}
	return seedCopy(store, "") != nil, nil
}

// readHostStore reads <dir>/auth.json. It opens with O_NONBLOCK (a FIFO
// cannot block the open), follows symlinks, requires a regular file of at
// most 64 KiB, strips a UTF-8 BOM and decodes a JSON object. A missing file
// is not present and not an error.
func readHostStore(dir string) (map[string]json.RawMessage, bool, error) {
	path := filepath.Join(dir, authFileName)
	refuse := func(reason string) error { return Refusef("pi auth store %s: %s", path, reason) }
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, refuse("cannot be opened")
	}
	defer func() { _ = f.Close() }()
	info, err := f.Stat()
	if err != nil {
		return nil, false, refuse("cannot be read")
	}
	if !info.Mode().IsRegular() {
		return nil, false, refuse("not a regular file of at most 64 KiB")
	}
	raw, err := io.ReadAll(io.LimitReader(f, maxAuthStoreBytes+1))
	if err != nil {
		return nil, false, refuse("cannot be read")
	}
	if len(raw) > maxAuthStoreBytes {
		return nil, false, refuse("not a regular file of at most 64 KiB")
	}
	var store map[string]json.RawMessage
	if err := json.Unmarshal(bytes.TrimPrefix(raw, []byte("\xef\xbb\xbf")), &store); err != nil {
		return nil, false, refuse("not a JSON object")
	}
	return store, true, nil
}

// narrowProvider is the provider a "<provider>/<model>" model names when the
// store has an entry for it.
func narrowProvider(store map[string]json.RawMessage, model string) (string, bool) {
	p, rest, ok := strings.Cut(model, "/")
	if !ok || p == "" || rest == "" {
		return "", false
	}
	_, found := store[p]
	return p, found
}

// entryObject decodes a provider entry that is a JSON object.
func entryObject(raw json.RawMessage) (map[string]json.RawMessage, bool) {
	if !bytes.HasPrefix(bytes.TrimSpace(raw), []byte("{")) {
		return nil, false
	}
	var obj map[string]json.RawMessage
	return obj, json.Unmarshal(raw, &obj) == nil
}

func entryType(raw json.RawMessage) string {
	obj, ok := entryObject(raw)
	if !ok {
		return ""
	}
	var t string
	_ = json.Unmarshal(obj["type"], &t)
	return t
}

// seedCopy is the access-only copy of the store, or nil when nothing is left
// to seed. only, when non-empty, keeps just that provider. An entry that is
// not an object is dropped; an OAuth entry's refresh token is blanked; an
// api_key entry whose key is a "!command" is dropped (the command's output is
// a secret nothing here could mask); the rest is verbatim.
func seedCopy(store map[string]json.RawMessage, only string) []byte {
	out := map[string]json.RawMessage{}
	for id, raw := range store {
		if only != "" && id != only {
			continue
		}
		obj, ok := entryObject(raw)
		if !ok {
			continue
		}
		var typ, key string
		_ = json.Unmarshal(obj["type"], &typ)
		switch typ {
		case "oauth":
			obj["refresh"] = json.RawMessage(`""`)
		case "api_key":
			if json.Unmarshal(obj["key"], &key) == nil && strings.HasPrefix(key, "!") {
				continue
			}
		}
		b, err := json.Marshal(obj)
		if err != nil {
			continue
		}
		out[id] = b
	}
	if len(out) == 0 {
		return nil
	}
	data, err := json.Marshal(out)
	if err != nil {
		return nil
	}
	return data
}

// probeAuthCopy builds a secret-free auth.json for offline default-model
// probing: it keeps the same provider IDs and auth types that seedCopy would
// seed, replacing credentials with placeholder values so no host secret enters
// the probe.
func probeAuthCopy(store map[string]json.RawMessage) []byte {
	out := map[string]any{}
	for id, raw := range store {
		obj, ok := entryObject(raw)
		if !ok {
			continue
		}
		var typ, key string
		_ = json.Unmarshal(obj["type"], &typ)
		switch typ {
		case "oauth":
			out[id] = map[string]any{"type": "oauth", "access": "probe", "refresh": "", "expires": int64(9999999999999)}
		case "api_key":
			if json.Unmarshal(obj["key"], &key) == nil && strings.HasPrefix(key, "!") {
				continue
			}
			out[id] = map[string]any{"type": "api_key", "key": "probe"}
		}
	}
	if len(out) == 0 {
		return nil
	}
	data, err := json.Marshal(out)
	if err != nil {
		return nil
	}
	return data
}

// storeSecrets are the string values in the store that a trial must never
// reveal: every string of at least 8 bytes whose own key, or an enclosing key
// inside its provider entry, names a secret. Array elements inherit; the
// provider id itself does not count as a key.
func storeSecrets(store map[string]json.RawMessage) []string {
	var out []string
	var walk func(v any, secret bool)
	walk = func(v any, secret bool) {
		switch x := v.(type) {
		case string:
			if secret && len(x) >= minSecretBytes {
				out = append(out, x)
			}
		case []any:
			for _, e := range x {
				walk(e, secret)
			}
		case map[string]any:
			for k, e := range x {
				walk(e, secret || secretKey(k))
			}
		}
	}
	for _, raw := range store {
		var v any
		if json.Unmarshal(raw, &v) == nil {
			walk(v, false)
		}
	}
	return out
}

func secretKey(k string) bool {
	k = strings.ToLower(k)
	return slices.ContainsFunc(secretKeyWords, func(w string) bool { return strings.Contains(k, w) })
}

// seededLogin is what Run seeded into one trial.
type seededLogin struct {
	path    string   // the scratch auth.json, "" when none was written
	secrets []string // host secrets to mask, from the raw host store
}

// seedHostLogin copies the host's Pi login into the trial's agent dir as an
// access-only auth.json. With HostAgentDir unset, or no store, it does
// nothing; an unusable store is a refusal. When the model names a provider
// whose login is OAuth, the host's own pi first refreshes it (under Pi's
// store lock) so the access token outlives the trial.
func (r *PiRunner) seedHostLogin(ctx context.Context, s scratch, spec TrialSpec) (seededLogin, error) {
	var out seededLogin
	if r.HostAgentDir == "" {
		return out, nil
	}
	store, present, err := readHostStore(r.HostAgentDir)
	if err != nil || !present {
		return out, err
	}
	out.secrets = storeSecrets(store)
	only, narrowed := narrowProvider(store, spec.Model)
	if !narrowed {
		only = ""
	} else if entryType(store[only]) == "oauth" {
		r.hostRefresh(ctx, s.root, only, spec.Timeout)
		if store, present, err = readHostStore(r.HostAgentDir); err != nil || !present {
			return out, err
		}
		out.secrets = append(out.secrets, storeSecrets(store)...)
	}
	data := seedCopy(store, only)
	if data == nil {
		return out, nil
	}
	path := filepath.Join(s.root, "agent", authFileName)
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return out, err
	}
	_, werr := f.Write(data)
	if err := errors.Join(werr, f.Close()); err != nil {
		return out, err
	}
	out.path = path
	return out, nil
}

// hostRefresh has the host's pi refresh one provider's login if less than
// timeout+10 minutes remain. Its output (a bearer token) is never read and
// its exit status is ignored; the caller re-reads the store.
func (r *PiRunner) hostRefresh(ctx context.Context, dir, provider string, timeout time.Duration) {
	if timeout <= 0 {
		timeout = DefaultTimeout
	}
	secs := int64((timeout + hostRefreshMargin) / time.Second)
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), hostRefreshTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, r.Pi, "auth", "print-bearer-token", "--provider", provider,
		"--min-expiry", fmt.Sprintf("%ds", secs))
	cmd.Dir = dir
	for _, kv := range os.Environ() {
		if !strings.HasPrefix(kv, "PI_CODING_AGENT_DIR=") {
			cmd.Env = append(cmd.Env, kv)
		}
	}
	cmd.Env = append(cmd.Env, "PI_CODING_AGENT_DIR="+r.HostAgentDir)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error { return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) }
	cmd.WaitDelay = time.Second
	_ = cmd.Run()
}

// masker replaces secrets with ***: literally and in their JSON-escaped forms
// (one and two levels, as a secret appears inside a JSON event or a JSON
// string within one).
type masker struct {
	r      *strings.Replacer
	maxLen int
}

func newMasker(secrets ...[]string) masker {
	seen := map[string]bool{"": true}
	var all []string
	add := func(s string) {
		if !seen[s] {
			seen[s] = true
			all = append(all, s)
		}
	}
	for _, group := range secrets {
		for _, s := range group {
			e1 := jsonEscape(s)
			add(s)
			add(e1)
			add(jsonEscape(e1))
		}
	}
	slices.SortFunc(all, func(a, b string) int { return len(b) - len(a) })
	maxLen := 0
	if len(all) > 0 {
		maxLen = len(all[0])
	}
	pairs := make([]string, 0, 2*len(all))
	for _, s := range all {
		pairs = append(pairs, s, "***")
	}
	return masker{r: strings.NewReplacer(pairs...), maxLen: maxLen}
}

// jsonEscape is s as the inside of a JSON string literal.
func jsonEscape(s string) string {
	var b bytes.Buffer
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false)
	if enc.Encode(s) != nil {
		return s
	}
	return strings.TrimSuffix(strings.TrimPrefix(strings.TrimSuffix(b.String(), "\n"), `"`), `"`)
}

func (m masker) String(s string) string { return m.r.Replace(s) }
