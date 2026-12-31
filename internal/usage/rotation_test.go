package usage

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"syscall"
	"testing"
)

type stockPool struct {
	Name         string   `json:"name"`
	BaseProvider string   `json:"baseProvider"`
	Enabled      bool     `json:"enabled"`
	Strategy     *string  `json:"strategy"`
	Members      []string `json:"members"`
}

type stockObservation struct {
	Pools      []stockPool         `json:"pools"`
	PoolOf     map[string]*string  `json:"poolOf"`
	Successors map[string][]string `json:"successors"`
}

type rotationCase struct {
	Name    string           `json:"name"`
	Why     string           `json:"why"`
	Global  *string          `json:"global"`
	Project *string          `json:"project"`
	Want    map[string]any   `json:"want"`
	Stock   stockObservation `json:"stock"`
}

func loadRotationCases(t *testing.T) []rotationCase {
	t.Helper()
	raw, err := os.ReadFile("testdata/stock/rotation-vectors.json")
	if err != nil {
		t.Fatal(err)
	}
	var doc struct {
		Cases []rotationCase `json:"cases"`
	}
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatal(err)
	}
	return doc.Cases
}

// materialize writes a case's policy files and returns the agent directory and
// project root.
func (c rotationCase) materialize(t *testing.T) (agentDir, project string) {
	t.Helper()
	agentDir, project = t.TempDir(), t.TempDir()
	if c.Global != nil {
		if err := os.WriteFile(filepath.Join(agentDir, PolicyFileName), []byte(*c.Global), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if c.Project != nil {
		if err := os.MkdirAll(filepath.Join(project, ".pi"), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(project, ".pi", PolicyFileName), []byte(*c.Project), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return agentDir, project
}

var rotationErrors = map[string]error{
	"ambiguous":   ErrRotationAmbiguous,
	"unsupported": ErrRotationUnsupported,
	"unproven":    ErrRotationUnproven,
	"malformed":   ErrRotationMalformed,
	"over-limit":  ErrRotationOverLimit,
}

func ids(names ...string) []MemberID {
	out := make([]MemberID, 0, len(names))
	for _, n := range names {
		out = append(out, MemberID{AccountID: n, PiProvider: n})
	}
	return out
}

func toStrings(v any) []string {
	var out []string
	for _, x := range v.([]any) {
		out = append(out, x.(string))
	}
	return out
}

// @spec-ref: openspec/specs/lotan/throttling/usage-and-fallback/spec.md#Subscription accounts come from effective stock rotations
func TestResolveRotationsAgainstStockBehavior(t *testing.T) {
	for _, c := range loadRotationCases(t) {
		t.Run(c.Name, func(t *testing.T) {
			agent, project := c.materialize(t)
			got, err := ResolveRotations(context.Background(), project, NewStockPolicy(agent))
			if class, isErr := c.Want["error"]; isErr {
				want := rotationErrors[class.(string)]
				if want == nil || !errors.Is(err, want) || !errors.Is(err, ErrRotationUnresolved) {
					t.Fatalf("err = %v, want %v", err, want)
				}
				if !reflect.DeepEqual(got, Rotations{}) {
					t.Fatalf("an unresolved rotation returned data: %+v", got)
				}
				return
			}
			if err != nil {
				t.Fatalf("ResolveRotations: %v", err)
			}
			for i, fam := range []Provider{Anthropic, Codex} {
				want := ids(toStrings(c.Want[string(fam)])...)
				if got[i].Provider != fam || !reflect.DeepEqual(got[i].Members, want) {
					t.Errorf("%s = %+v, want %+v", fam, got[i], want)
				}
				c.checkAgainstStock(t, fam, got[i].Members)
			}
		})
	}
}

// checkAgainstStock compares a resolved rotation with what the stock
// extension's own loader and failover planner recorded for the same files.
func (c rotationCase) checkAgainstStock(t *testing.T, fam Provider, got []MemberID) {
	t.Helper()
	var pools []stockPool
	for _, p := range c.Stock.Pools {
		if p.Enabled && p.BaseProvider == string(fam) && len(p.Members) != 0 {
			pools = append(pools, p)
		}
	}
	if len(pools) == 0 {
		// Stock loaded no enabled pool with a member for the family, so its
		// rotation is the family's base login alone.
		if want := ids(string(fam)); !reflect.DeepEqual(got, want) {
			t.Errorf("%s: stock loaded no enabled pool, resolved %v, want the base login %v", fam, got, want)
		}
		return
	}
	if len(pools) != 1 {
		t.Fatalf("%s: resolved %v but stock loaded %d enabled pools for the family", fam, got, len(pools))
	}
	var names []string
	for _, m := range got {
		names = append(names, m.PiProvider)
		if owner := c.Stock.PoolOf[m.PiProvider]; owner == nil || *owner != pools[0].Name {
			t.Errorf("%s: stock maps %q to %v, not pool %q", fam, m.PiProvider, owner, pools[0].Name)
		}
	}
	if !reflect.DeepEqual(names, pools[0].Members) {
		t.Errorf("%s: resolved %v, stock pool members %v", fam, names, pools[0].Members)
	}
	// Stock's failover from member i tries the members after it, wrapping
	// around: the stored order is the effective order.
	for i, m := range names {
		want := append(append([]string{}, names[i+1:]...), names[:i]...)
		if got := c.Stock.Successors[m]; !reflect.DeepEqual(got, want) {
			t.Errorf("%s: stock failover after %q = %v, want %v", fam, m, got, want)
		}
	}
}

func TestResolveRotationsHonorsStockPrecedenceNotFileOrder(t *testing.T) {
	// The cases above carry the stock observations; this pins the two
	// precedence rules that made them differ: a project pools list replaces
	// the global list, and the allowlist filters without reordering.
	byName := map[string]rotationCase{}
	for _, c := range loadRotationCases(t) {
		byName[c.Name] = c
	}
	for _, name := range []string{"global-single-pool-per-family", "project-pools-override-global", "project-allowlist-excludes-stored-member"} {
		if _, ok := byName[name]; !ok {
			t.Fatalf("vector %q is missing", name)
		}
	}
	first := byName["global-single-pool-per-family"].Want["anthropic"]
	second := byName["project-pools-override-global"].Want["anthropic"]
	if reflect.DeepEqual(first, second) {
		t.Fatal("default and project orders must differ for the vectors to prove precedence")
	}
}

type recordingPolicy struct {
	files map[string]string
	reads []string
}

func (r *recordingPolicy) read(path string) ([]byte, bool, error) {
	r.reads = append(r.reads, path)
	if filepath.Base(path) != PolicyFileName {
		panic("credential trap: " + path)
	}
	body, ok := r.files[path]
	return []byte(body), ok, nil
}

func TestResolveRotationsOpensOnlyPolicyFilesAndReadsThemOnce(t *testing.T) {
	agent, project := "/agent", "/project"
	rec := &recordingPolicy{files: map[string]string{
		filepath.Join(agent, PolicyFileName):          `{"subscriptions":[{"provider":"anthropic","index":2}],"pools":[{"name":"c","baseProvider":"anthropic","enabled":true,"members":["anthropic","anthropic-2"]}]}`,
		filepath.Join(project, ".pi", PolicyFileName): `{"allowedSubs":["anthropic"]}`,
	}}
	src := &filePolicy{agentDir: agent, read: rec.read}
	got, err := ResolveRotations(context.Background(), project, src)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(got[0].Members, ids("anthropic")) || !reflect.DeepEqual(got[1].Members, ids("openai-codex")) {
		t.Fatalf("rotations = %+v", got)
	}
	wantReads := []string{filepath.Join(agent, PolicyFileName), filepath.Join(project, ".pi", PolicyFileName)}
	if !reflect.DeepEqual(rec.reads, wantReads) {
		t.Fatalf("reads = %v, want exactly %v (one view for both families, no credential store)", rec.reads, wantReads)
	}
}

func TestResolveRotationsNeverTouchesAnAuthStoreBesideThePolicy(t *testing.T) {
	agent, project := t.TempDir(), t.TempDir()
	// A FIFO as auth.json blocks any open without O_NONBLOCK and a read of it
	// would fail the test; the resolver must not look at it.
	if err := syscall.Mkfifo(filepath.Join(agent, "auth.json"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := ResolveRotations(context.Background(), project, NewStockPolicy(agent)); err != nil {
		t.Fatalf("absent policy is the empty config: %v", err)
	}
}

// @spec-ref: openspec/specs/lotan/throttling/usage-and-fallback/spec.md#Subscription accounts come from effective stock rotations
func TestResolveRotationsFamilyWithNoEnabledPoolIsItsBaseLogin(t *testing.T) {
	const (
		anthropicPool = `{"name":"c","baseProvider":"anthropic","enabled":true,"members":["anthropic","anthropic-2"]}`
		codexPool     = `{"name":"x","baseProvider":"openai-codex","enabled":true,"members":["openai-codex","openai-codex-2"]}`
		subs          = `"subscriptions":[{"provider":"anthropic","index":2},{"provider":"openai-codex","index":2}]`
	)
	base := [2][]MemberID{ids("anthropic"), ids("openai-codex")}
	cases := []struct {
		name            string
		global, project *string
		want            [2][]MemberID
	}{
		{"absent files", nil, nil, base},
		{"empty pools", ptr(`{"pools":[]}`), nil, base},
		{"subscriptions without a pool", ptr(`{` + subs + `,"pools":[]}`), nil, base},
		{"project pools override a global pool", ptr(`{` + subs + `,"pools":[` + anthropicPool + `,` + codexPool + `]}`), ptr(`{"pools":[]}`), base},
		{"disabled pools", ptr(`{` + subs + `,"pools":[{"name":"c","baseProvider":"anthropic","enabled":false,"members":["anthropic","anthropic-2"]},{"name":"x","baseProvider":"openai-codex","members":["openai-codex"]}]}`), nil, base},
		{"allowlist drops the family's pool", ptr(`{` + subs + `,"pools":[` + codexPool + `]}`), ptr(`{"allowedSubs":["anthropic"]}`), base},
		{"one family pooled, the other on its base login", ptr(`{` + subs + `,"pools":[` + anthropicPool + `]}`), nil,
			[2][]MemberID{ids("anthropic", "anthropic-2"), ids("openai-codex")}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			agent, project := rotationCase{Global: c.global, Project: c.project}.materialize(t)
			got, err := ResolveRotations(context.Background(), project, NewStockPolicy(agent))
			if err != nil {
				t.Fatal(err)
			}
			for i, fam := range []Provider{Anthropic, Codex} {
				if got[i].Provider != fam || !reflect.DeepEqual(got[i].Members, c.want[i]) {
					t.Errorf("%s = %+v, want %+v", fam, got[i], c.want[i])
				}
			}
		})
	}
}

func TestResolveRotationsRefusesABadPolicyForTheOtherFamilyWhenOneHasNoPool(t *testing.T) {
	// The family with no pool (Codex) falls back to its base login, but the
	// pool checks still cover the whole policy first.
	cases := []struct {
		name   string
		global string
		want   error
	}{
		{"ambiguous", `{"pools":[{"name":"a","baseProvider":"anthropic","enabled":true,"members":["anthropic"]},{"name":"b","baseProvider":"anthropic","enabled":true,"members":["anthropic"]}]}`, ErrRotationAmbiguous},
		{"unsupported", `{"pools":[{"name":"a","baseProvider":"anthropic","enabled":true,"strategy":"quota-first","members":["anthropic"]}]}`, ErrRotationUnsupported},
		{"unproven", `{"pools":[{"name":"a","baseProvider":"anthropic","enabled":true,"members":["anthropic","anthropic-9"]}]}`, ErrRotationUnproven},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			agent, project := rotationCase{Global: &c.global}.materialize(t)
			got, err := ResolveRotations(context.Background(), project, NewStockPolicy(agent))
			if !errors.Is(err, c.want) {
				t.Fatalf("err = %v, want %v", err, c.want)
			}
			if !reflect.DeepEqual(got, Rotations{}) {
				t.Fatalf("an unresolved rotation returned data: %+v", got)
			}
		})
	}
}

func ptr[T any](v T) *T { return &v }

type staticSource struct {
	by  map[Provider][]MemberID
	err map[Provider]error
}

func (s staticSource) EffectiveRotation(_ context.Context, _ string, p Provider) ([]MemberID, error) {
	return s.by[p], s.err[p]
}

func TestResolveRotationsValidatesWhateverASourceReturns(t *testing.T) {
	long := make([]MemberID, 0, 17)
	for i := range 17 {
		long = append(long, MemberID{fmt.Sprintf("m%d", i), fmt.Sprintf("m%d", i)})
	}
	cases := []struct {
		name string
		src  staticSource
		want error
	}{
		{"over the limit is refused, not truncated", staticSource{by: map[Provider][]MemberID{Anthropic: long}}, ErrRotationOverLimit},
		{"repeated account id", staticSource{by: map[Provider][]MemberID{Anthropic: {{"a", "x"}, {"a", "y"}}}}, ErrRotationAmbiguous},
		{"repeated selector", staticSource{by: map[Provider][]MemberID{Codex: {{"a", "x"}, {"b", "x"}}}}, ErrRotationAmbiguous},
		{"unsafe account id", staticSource{by: map[Provider][]MemberID{Anthropic: {{"a@b.example", "x"}}}}, ErrRotationMalformed},
		{"unsafe selector", staticSource{by: map[Provider][]MemberID{Anthropic: {{"a", "-x"}}}}, ErrRotationMalformed},
		{"empty id", staticSource{by: map[Provider][]MemberID{Anthropic: {{"", "x"}}}}, ErrRotationMalformed},
		{"one family failing makes both unknown", staticSource{
			by:  map[Provider][]MemberID{Anthropic: {{"a", "a"}}},
			err: map[Provider]error{Codex: errors.New("policy: /home/u/secret path")},
		}, ErrRotationUnresolved},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got, err := ResolveRotations(context.Background(), "/p", c.src)
			if !errors.Is(err, c.want) {
				t.Fatalf("err = %v, want %v", err, c.want)
			}
			if strings.Contains(fmt.Sprint(err), "/home") {
				t.Fatalf("error leaks the source's detail: %v", err)
			}
			if !reflect.DeepEqual(got, Rotations{}) {
				t.Fatalf("partial result %+v", got)
			}
		})
	}
}

// @spec-ref: openspec/specs/lotan/throttling/usage-and-fallback/spec.md#Subscription accounts come from effective stock rotations
func TestResolveRotationsKeepsEqualLabelsOfDifferentFamiliesApart(t *testing.T) {
	src := staticSource{by: map[Provider][]MemberID{
		Anthropic: {{"primary", "anthropic"}, {"spare", "anthropic-2"}},
		Codex:     {{"primary", "openai-codex"}},
	}}
	got, err := ResolveRotations(context.Background(), "/p", src)
	if err != nil {
		t.Fatal(err)
	}
	if got[0].Members[0].AccountID != "primary" || got[1].Members[0].AccountID != "primary" {
		t.Fatalf("rotations = %+v", got)
	}
}

func TestResolveRotationsAuthoritativeEmptyIsNotUnknown(t *testing.T) {
	src := staticSource{by: map[Provider][]MemberID{Anthropic: {}, Codex: {}}}
	got, err := ResolveRotations(context.Background(), "/p", src)
	if err != nil {
		t.Fatal(err)
	}
	if got[0].Members == nil || len(got[0].Members) != 0 || got[1].Provider != Codex {
		t.Fatalf("rotations = %+v", got)
	}
	if _, err := ResolveRotations(context.Background(), "/p", staticSource{}); err != nil {
		// nil slices from a source are an empty answer too, but only because the
		// source returned no error.
		t.Fatalf("a source answering nil without error is an empty rotation: %v", err)
	}
}

func TestResolveRotationsCanceledContext(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := ResolveRotations(ctx, "/p", staticSource{}); !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v", err)
	}
	if _, err := ResolveRotations(context.Background(), "/p", nil); !errors.Is(err, ErrRotationUnresolved) {
		t.Fatalf("nil source err = %v", err)
	}
}

func TestReadPolicyFileBounds(t *testing.T) {
	dir := t.TempDir()
	write := func(name string, size int) string {
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, []byte(strings.Repeat(" ", size)), 0o600); err != nil {
			t.Fatal(err)
		}
		return p
	}
	if _, found, err := readPolicyFile(filepath.Join(dir, "absent.json")); found || err != nil {
		t.Fatalf("missing file: found=%v err=%v", found, err)
	}
	if _, found, err := readPolicyFile(filepath.Join(dir, "absent", "x.json")); found || err != nil {
		t.Fatalf("missing parent: found=%v err=%v", found, err)
	}
	if _, found, err := readPolicyFile(write("edge.json", maxPolicyBytes)); !found || err != nil {
		t.Fatalf("file at the limit: found=%v err=%v", found, err)
	}
	if _, _, err := readPolicyFile(write("big.json", maxPolicyBytes+1)); !errors.Is(err, ErrRotationUnreadable) {
		t.Fatalf("oversize err = %v", err)
	}
	if _, _, err := readPolicyFile(dir); !errors.Is(err, ErrRotationUnreadable) {
		t.Fatalf("directory err = %v", err)
	}
	fifo := filepath.Join(dir, "pipe.json")
	if err := syscall.Mkfifo(fifo, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, _, err := readPolicyFile(fifo); !errors.Is(err, ErrRotationUnreadable) {
		t.Fatalf("fifo err = %v", err)
	}
}

func TestStockPolicyRefusesWronglyTypedFields(t *testing.T) {
	good := `{"provider":"anthropic","index":2}`
	pool := `{"name":"c","baseProvider":"anthropic","enabled":true,"members":["anthropic"]}`
	cases := map[string]string{
		"subscriptions object":         `{"subscriptions":{},"pools":[]}`,
		"subscription without name":    `{"subscriptions":[{"index":2}]}`,
		"negative index":               `{"subscriptions":[{"provider":"anthropic","index":-1}]}`,
		"fractional index":             `{"subscriptions":[{"provider":"anthropic","index":2.5}]}`,
		"pool without members":         `{"pools":[{"name":"c","baseProvider":"anthropic","enabled":true}]}`,
		"pool without name":            `{"pools":[{"baseProvider":"anthropic","enabled":true,"members":[]}]}`,
		"member not a string":          `{"pools":[{"name":"c","baseProvider":"anthropic","enabled":true,"members":[1]}]}`,
		"enabled not a bool":           `{"pools":[{"name":"c","baseProvider":"anthropic","enabled":"yes","members":[]}]}`,
		"strategy not a string":        `{"pools":[{"name":"c","baseProvider":"anthropic","enabled":true,"strategy":3,"members":[]}]}`,
		"top level array":              `[]`,
		"top level null":               `null`,
		"pools null":                   `{"pools":null}`,
		"valid subscription, pool bad": `{"subscriptions":[` + good + `],"pools":[{"name":1}]}`,
	}
	for name, body := range cases {
		t.Run(name, func(t *testing.T) {
			agent := t.TempDir()
			if err := os.WriteFile(filepath.Join(agent, PolicyFileName), []byte(body), 0o600); err != nil {
				t.Fatal(err)
			}
			if _, err := ResolveRotations(context.Background(), t.TempDir(), NewStockPolicy(agent)); !errors.Is(err, ErrRotationMalformed) {
				t.Fatalf("err = %v, want malformed", err)
			}
		})
	}
	// The project file is held to the same standard, including allowedSubs.
	agent, project := t.TempDir(), t.TempDir()
	if err := os.MkdirAll(filepath.Join(project, ".pi"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(agent, PolicyFileName), []byte(`{"pools":[`+pool+`]}`), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, body := range []string{`{"allowedSubs":"anthropic"}`, `{"allowedSubs":[1]}`, `{"pools":{}}`} {
		if err := os.WriteFile(filepath.Join(project, ".pi", PolicyFileName), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := ResolveRotations(context.Background(), project, NewStockPolicy(agent)); !errors.Is(err, ErrRotationMalformed) {
			t.Fatalf("project %s: err = %v", body, err)
		}
	}
}

func TestStockPolicyAllowlistNormalizationMatchesStock(t *testing.T) {
	agent, project := t.TempDir(), t.TempDir()
	global := `{"subscriptions":[{"provider":"anthropic","index":2}],"pools":[{"name":"c","baseProvider":"anthropic","enabled":true,"members":["anthropic","anthropic-2"]}]}`
	if err := os.WriteFile(filepath.Join(agent, PolicyFileName), []byte(global), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(project, ".pi"), 0o700); err != nil {
		t.Fatal(err)
	}
	cases := []struct {
		allowed string
		want    []MemberID
	}{
		{`[" anthropic-2 ", "", "  "]`, ids("anthropic-2")},
		{`[]`, ids("anthropic", "anthropic-2")},
		{`["", " "]`, ids("anthropic", "anthropic-2")},
		{`["anthropic", "anthropic", "anthropic-2"]`, ids("anthropic", "anthropic-2")},
	}
	for _, c := range cases {
		body := `{"allowedSubs":` + c.allowed + `}`
		if err := os.WriteFile(filepath.Join(project, ".pi", PolicyFileName), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		got, err := ResolveRotations(context.Background(), project, NewStockPolicy(agent))
		if err != nil {
			t.Fatal(err)
		}
		if !reflect.DeepEqual(got[0].Members, c.want) {
			t.Errorf("allowedSubs %s: %v, want %v", c.allowed, got[0].Members, c.want)
		}
	}
}

func TestNormalizeSubsNumbersFromTwoSkippingUsedIndexes(t *testing.T) {
	got := normalizeSubs([]subEntry{
		{"anthropic", 0}, {"anthropic", 2}, {"anthropic", 0}, {"openai-codex", 0}, {"anthropic", 0},
	})
	var names []string
	for _, s := range got {
		names = append(names, s.name())
	}
	want := []string{"anthropic-3", "anthropic-2", "anthropic-4", "openai-codex-2", "anthropic-5"}
	if !reflect.DeepEqual(names, want) {
		t.Fatalf("names = %v, want %v", names, want)
	}
}
