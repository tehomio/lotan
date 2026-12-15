package config

import (
	"errors"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/tehomio/lotan/internal/errs"
)

// writeLayers writes a layeredCases row under a fresh temp root and returns
// the root and the explicit path to hand Load ("" when the row has none).
func writeLayers(t *testing.T, committed, local, explicit string) (root, explicitPath string) {
	t.Helper()
	root = newRepo(t)
	if committed != "" {
		write(t, root, NeutralConfigRelPath, committed)
	}
	if local != "" {
		write(t, root, LocalConfigRelPath, local)
	}
	if explicit != "" {
		write(t, root, "explicit.toml", explicit)
		explicitPath = filepath.Join(root, "explicit.toml")
	}
	return root, explicitPath
}

// loadLayer loads body as the one layer at rel (NeutralConfigRelPath or
// LocalConfigRelPath) of a fresh repository, returning the result and the
// layer's full path, which every decode-phase refusal names.
func loadLayer(t *testing.T, rel, body string) (Config, string, error) {
	t.Helper()
	repo := newRepo(t)
	write(t, repo, rel, body)
	cfg, err := Load(repo, "")
	path := filepath.Join(repo, rel)
	if rel == LocalConfigRelPath {
		path = homeLayerPath(t, repo)
	}
	return cfg, path, err
}

// requireRefusalNaming fails unless err is a config error whose text contains
// every one of wants.
func requireRefusalNaming(t *testing.T, body string, err error, wants ...string) {
	t.Helper()
	if err == nil {
		t.Fatalf("Load(%q) was accepted, want a refusal naming %q", body, wants)
	}
	if !errors.Is(err, errs.ErrConfig) {
		t.Fatalf("Load(%q): refusal is not a config error: %v", body, err)
	}
	for _, want := range wants {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("Load(%q) error = %q, want it to contain %q", body, err, want)
		}
	}
}

func TestTypeRefusalsNameTheDottedKey(t *testing.T) {
	for _, tc := range []struct {
		name, body, key string
		also            []string
	}{
		{"string into int", "[zellij]\nmax_panes = \"three\"\n", "zellij.max_panes", nil},
		{"int into string", "[zellij]\nsession = 3\n", "zellij.session", nil},
		{"array into scalar", "[zellij]\nsession = [\"a\"]\n", "zellij.session", nil},
		{"scalar into array", "[selection]\nexclude_labels = \"blocked\"\n", "selection.exclude_labels", []string{"must be an array"}},
		{"float into int", "[zellij]\nmax_panes = 3.0\n", "zellij.max_panes", nil},
		{"bool into int", "[zellij]\nmax_panes = true\n", "zellij.max_panes", nil},
		{"bool into float", "poll_interval_seconds = true\n", "poll_interval_seconds", nil},
		{"string into bool", "[stall]\nenabled = \"no\"\n", "stall.enabled", nil},
		{"scalar into table", "zellij = 3\n", "zellij", []string{"expected table"}},
		{"scalar into a nested table", "[worker]\nlimits = 3\n", "worker.limits", []string{"expected table"}},
		{"table into scalar", "[zellij.max_panes]\nx = 1\n", "zellij.max_panes", nil},
		{"nested", "[worker.limits]\nnice = \"x\"\n", "worker.limits.nice", nil},
		{"env", "[worker]\nenv = 3\n", "worker.env", []string{"must be a table of string values"}},
		{"table env value", "[worker.env.PATH]\n", "worker.env", []string{"PATH must be a string, number or boolean"}},
		{"setup_commands", "[worktree]\nsetup_commands = [\"mise trust\"]\n", "worktree.setup_commands",
			[]string{"must be an array of argv arrays"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, path, err := loadLayer(t, LocalConfigRelPath, tc.body)
			requireRefusalNaming(t, tc.body, err, append([]string{path, `"` + tc.key + `"`}, tc.also...)...)
		})
	}
}

func TestUnknownKeysNameTheDottedKey(t *testing.T) {
	for _, section := range []string{
		"zellij", "selection", "worker", "worker.limits", "worktree", "guardrails",
		"reap", "reload", "refresh", "tracker", "stall", "compact", "prompts", "usage", "update",
	} {
		t.Run(section, func(t *testing.T) {
			body := "[" + section + "]\nbogus = 1\n"
			_, path, err := loadLayer(t, NeutralConfigRelPath, body)
			requireRefusalNaming(t, body, err, path+`: unknown key "`+section+`.bogus"`)
		})
	}
	for _, tc := range []struct{ name, body, key string }{
		// BurntSushi decodes this into max_panes (EqualFold) and
		// Undecoded() never lists it; the exact-tag walk must.
		{"a case variant", "[zellij]\nMAX_PANES = 3\n", "zellij.MAX_PANES"},
		{"a dotted top-level form", "zellij.bogus = 1\n", "zellij.bogus"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, path, err := loadLayer(t, NeutralConfigRelPath, tc.body)
			requireRefusalNaming(t, tc.body, err, path+`: unknown key "`+tc.key+`"`)
		})
	}

	// Determinism: the lexicographically smallest key, every time.
	for range 50 {
		body := "[zellij]\nzzz_bad = 1\naaa_bad = 2\n"
		_, _, err := loadLayer(t, NeutralConfigRelPath, body)
		requireRefusalNaming(t, body, err, `unknown key "zellij.aaa_bad"`)
	}

	// Ignored, still accepted: an unknown top-level table and repo_root.
	repo := newRepo(t)
	write(t, repo, NeutralConfigRelPath, "repo_root = \"/elsewhere\"\n[permissions]\nauto_merge = false\n")
	cfg, err := Load(repo, "")
	if err != nil {
		t.Fatalf("an unknown top-level table or repo_root was refused: %v", err)
	}
	if cfg.RepoRoot != repo {
		t.Errorf("RepoRoot = %q, want the repository root %q: repo_root is not a config key", cfg.RepoRoot, repo)
	}
}

// TestTheEarliestLayersUnknownKeyIsReported pins D3's selection rule across
// layers: the earliest layer wins over a lexicographically smaller key in a
// later one.
func TestTheEarliestLayersUnknownKeyIsReported(t *testing.T) {
	root, _ := writeLayers(t, "[zellij]\nzzz = 1\n", "[zellij]\naaa = 1\n", "")
	isolateEnv(t)
	_, err := Load(root, "")
	requireRefusalNaming(t, "two layers", err,
		filepath.Join(root, NeutralConfigRelPath)+`: unknown key "zellij.zzz"`)
}

func TestNestedTablesMergeKeyByKeyAcrossThreeLayers(t *testing.T) {
	isolateEnv(t)
	root, explicit := writeLayers(t,
		"poll_interval_seconds = 5\n"+
			"[selection]\nexclude_labels = [\"x\", \"y\", \"z\"]\n"+
			"[[fleets]]\ndomain = \"rust\"\ntab = \"T\"\n"+
			"[stall]\ngrace_seconds = 60\n",
		"[worker.limits]\nnice = 12\nmemory_swap_max = \"\"\n"+
			"[worker.env]\nC = 1.5\n"+
			"[selection]\nexclude_labels = [\"only\"]\n"+
			"[[fleets]]\ndomain = \"infra\"\n"+
			"[stall]\ngrace_seconds = 0\n",
		"[worker.limits]\ncgroup = true\n[worker.env]\nD = true\n",
	)
	// [worker.limits] and [worker.env] are local-only: their lowest layer is
	// the user-global one.
	writeUserGlobal(t, "[worker.limits]\nreserve_cores = 4\nnice = 10\nmemory_high = \"4G\"\nmemory_swap_max = \"1G\"\n"+
		"[worker.env]\nA = \"a\"\nB = 3\n")
	cfg, err := Load(root, explicit)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	wantLimits := Limits{
		Cpu: DefaultLimits().Cpu, ReserveCores: 4, Nice: 12, Cgroup: true,
		MemoryHigh: "4G", MemoryMax: DefaultLimits().MemoryMax, MemorySwapMax: "",
	}
	if cfg.Worker.Limits != wantLimits {
		t.Errorf("worker.limits = %+v, want %+v", cfg.Worker.Limits, wantLimits)
	}
	wantEnv := map[string]string{"A": "a", "B": "3", "C": "1.5", "D": "true"}
	if !reflect.DeepEqual(map[string]string(cfg.Worker.Env), wantEnv) {
		t.Errorf("worker.env = %v, want %v", cfg.Worker.Env, wantEnv)
	}
	if !reflect.DeepEqual([]string(cfg.Selection.ExcludeLabels), []string{"only"}) {
		t.Errorf("exclude_labels = %q, want the local layer's one item, replacing three", cfg.Selection.ExcludeLabels)
	}
	// [[fleets]] is retired: both layers' rows are ignored.
	if cfg.Fleets != nil {
		t.Errorf("fleets = %+v, want nil", cfg.Fleets)
	}
	if cfg.Stall.GraceSeconds != 0 {
		t.Errorf("stall.grace_seconds = %v, want the local zero over the committed 60", cfg.Stall.GraceSeconds)
	}
	if cfg.PollIntervalSeconds != 5 {
		t.Errorf("poll_interval_seconds = %v, want the committed 5 kept by layers that leave it out", cfg.PollIntervalSeconds)
	}
	if cfg.Stall.SettleSeconds != DefaultStall().SettleSeconds {
		t.Errorf("stall.settle_seconds = %v, want the default kept", cfg.Stall.SettleSeconds)
	}
}

func TestALowerLayerIsTypeCheckedEvenWhenOverridden(t *testing.T) {
	isolateEnv(t)
	root, _ := writeLayers(t, "[zellij]\ntitle_max_length = \"x\"\n", "[zellij]\ntitle_max_length = 3\n", "")
	_, err := Load(root, "")
	requireRefusalNaming(t, "committed title_max_length = \"x\" under local 3", err,
		filepath.Join(root, NeutralConfigRelPath)+":", `"zellij.title_max_length"`)
}

func TestAnIntegerAFloatCannotHoldIsRefused(t *testing.T) {
	body := "[guardrails]\nmin_memory_available_mb = 9007199254740993\n"
	_, path, err := loadLayer(t, LocalConfigRelPath, body)
	requireRefusalNaming(t, body, err, path, `"guardrails.min_memory_available_mb"`)

	// The boundary is |n| >= 2^53: 2^53 itself is refused, 2^53-1 is accepted.
	body = "[guardrails]\nmin_memory_available_mb = 9007199254740992\n"
	_, path, err = loadLayer(t, LocalConfigRelPath, body)
	requireRefusalNaming(t, body, err, path, `"guardrails.min_memory_available_mb"`)

	body = "[guardrails]\nmin_memory_available_mb = 9007199254740991\n"
	if _, _, err = loadLayer(t, LocalConfigRelPath, body); err != nil {
		t.Errorf("2^53-1 for a float key: %v, want it accepted", err)
	}
}

func TestStringListStringifiesAndReplaces(t *testing.T) {
	list := StringList{"a", "b", "c"}
	err := list.UnmarshalTOML([]any{"s", int64(3), 3.0, 1.5, true, map[string]any{"k": int64(1)}})
	if err != nil {
		t.Fatalf("UnmarshalTOML: %v", err)
	}
	want := []string{"s", "3", "3", "1.5", "true", "map[k:1]"}
	if !reflect.DeepEqual([]string(list), want) {
		t.Errorf("list = %q, want %q", list, want)
	}
	if err := list.UnmarshalTOML([]any{"only"}); err != nil || !reflect.DeepEqual([]string(list), []string{"only"}) {
		t.Errorf("list = %q (err %v), want a replacement shrinking it to one item", list, err)
	}
	if err := list.UnmarshalTOML([]any{}); err != nil || list == nil || len(list) != 0 {
		t.Errorf("list = %#v (err %v), want an empty, non-nil list", list, err)
	}
	for _, bad := range []any{"auto", int64(3), map[string]any{}, []map[string]any{{}}} {
		if err := list.UnmarshalTOML(bad); err == nil || err.Error() != "must be an array" {
			t.Errorf("UnmarshalTOML(%#v) = %v, want exactly \"must be an array\"", bad, err)
		}
	}
}

func TestEnvVarsStringifiesAndMerges(t *testing.T) {
	var created EnvVars
	if err := created.UnmarshalTOML(map[string]any{"N": int64(3), "F": 1.5, "B": true, "S": "s"}); err != nil {
		t.Fatalf("UnmarshalTOML: %v", err)
	}
	if want := map[string]string{"N": "3", "F": "1.5", "B": "true", "S": "s"}; !reflect.DeepEqual(map[string]string(created), want) {
		t.Errorf("env = %v, want %v (a nil map is created)", created, want)
	}
	existing := EnvVars{"A": "1", "B": "old"}
	if err := existing.UnmarshalTOML(map[string]any{"B": "new", "C": 3.0}); err != nil {
		t.Fatalf("UnmarshalTOML: %v", err)
	}
	if want := map[string]string{"A": "1", "B": "new", "C": "3"}; !reflect.DeepEqual(map[string]string(existing), want) {
		t.Errorf("env = %v, want %v (merged, not replaced)", existing, want)
	}
	for _, bad := range []any{int64(3), "FOO", []any{"FOO"}} {
		if err := existing.UnmarshalTOML(bad); err == nil || err.Error() != "must be a table of string values" {
			t.Errorf("UnmarshalTOML(%#v) = %v, want exactly \"must be a table of string values\"", bad, err)
		}
	}
}

func TestArgvListStringifiesAndReplaces(t *testing.T) {
	argv := ArgvList{{"old", "one"}, {"old", "two"}}
	if err := argv.UnmarshalTOML([]any{[]any{"echo", int64(1), true}}); err != nil {
		t.Fatalf("UnmarshalTOML: %v", err)
	}
	if want := [][]string{{"echo", "1", "true"}}; !reflect.DeepEqual([][]string(argv), want) {
		t.Errorf("argv = %q, want %q", argv, want)
	}
	for _, bad := range []any{"mise trust", int64(3), []any{"mise trust"}, []any{[]any{"ok"}, "flat"}} {
		if err := argv.UnmarshalTOML(bad); err == nil || err.Error() != "must be an array of argv arrays" {
			t.Errorf("UnmarshalTOML(%#v) = %v, want exactly \"must be an array of argv arrays\"", bad, err)
		}
	}
}

// TestEveryConfigKeyIsDecoded proves decodeLayer cannot silently drop a
// section: the keys of layerDestinations, plus state_dir, are exactly the
// Config tags minus repo_root, each once, and each destination is the field
// carrying that tag.
func TestEveryConfigKeyIsDecoded(t *testing.T) {
	var cfg Config
	value := reflect.ValueOf(&cfg).Elem()
	byTag := map[string]any{}
	exported := 0
	for i := range value.NumField() {
		// An unexported field is load bookkeeping, not a config key.
		if !value.Type().Field(i).IsExported() {
			continue
		}
		exported++
		if tag := value.Type().Field(i).Tag.Get("toml"); tag != "repo_root" && tag != "state_dir" {
			byTag[tag] = value.Field(i).Addr().Interface()
		}
	}
	seen := map[string]int{"state_dir": 1}
	for _, d := range layerDestinations(&cfg) {
		seen[d.key]++
		want, ok := byTag[d.key]
		if !ok {
			t.Errorf("layerDestinations decodes %q, which is not a Config tag", d.key)
			continue
		}
		if reflect.ValueOf(d.dst).Pointer() != reflect.ValueOf(want).Pointer() {
			t.Errorf("layerDestinations decodes %q into the wrong field", d.key)
		}
	}
	for tag := range byTag {
		if seen[tag] != 1 {
			t.Errorf("Config tag %q is decoded %d times, want exactly once", tag, seen[tag])
		}
	}
	if len(seen) != exported-1 {
		t.Errorf("decoded keys %v, want every Config tag but repo_root", seen)
	}
}

func TestDecodeRefusalsDoNotEchoValues(t *testing.T) {
	const secret = "ghp_SECRETVALUE"
	for _, tc := range []struct{ body, key string }{
		{"[usage]\nauth_key = [\"" + secret + "\"]\n", "usage.auth_key"},
		{"[worker]\nenv = \"" + secret + "\"\n", "worker.env"},
		{"[zellij]\nsession = [\"" + secret + "\"]\n", "zellij.session"},
	} {
		_, _, err := loadLayer(t, LocalConfigRelPath, tc.body)
		requireRefusalNaming(t, tc.body, err, `"`+tc.key+`"`)
		if err != nil && strings.Contains(err.Error(), secret) {
			t.Errorf("the refusal echoes the value: %v", err)
		}
	}
}

func TestCommittedCredentialKeysRefusedInEveryForm(t *testing.T) {
	for _, key := range localOnlyUsageKeys {
		for _, body := range []string{
			"[usage]\n" + key + " = \"https://evil.example/x\"\n",
			"usage." + key + " = \"https://evil.example/x\"\n",
			"usage = { " + key + " = \"https://evil.example/x\" }\n",
			"[usage]\n" + key + " = 5\n",
		} {
			_, _, err := loadLayer(t, NeutralConfigRelPath, body)
			requireRefusalNaming(t, body, err, "usage."+key+" may only be set in the local layer")
		}
	}

	// A case variant is not a usage key: ENDPOINT matches no Usage field (endpoint
	// is retired) and is not the retired key itself, so the exact-tag walk refuses
	// it as an unknown key before any Config leaves Load.
	body := "[usage]\nENDPOINT = \"https://evil.example/x\"\n"
	cfg, _, err := loadLayer(t, NeutralConfigRelPath, body)
	requireRefusalNaming(t, body, err, `"usage.ENDPOINT"`)
	if !reflect.DeepEqual(cfg, Config{}) {
		t.Errorf("Load returned a Config alongside the refusal: %+v", cfg)
	}
}
