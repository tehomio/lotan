package supervisorflows

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/oidcclient"
)

// fakeAlertBeads is an in-memory bead store keyed by repo; it records every
// comment.
type fakeAlertBeads struct {
	open     map[string][]AlertBead
	comments []string // "repo|bead|text"
	listErr  error
}

func (f *fakeAlertBeads) OpenAlertBeads(_ context.Context, repo, _ string) ([]AlertBead, error) {
	return append([]AlertBead(nil), f.open[repo]...), f.listErr
}

func (f *fakeAlertBeads) CommentBead(_ context.Context, repo, id, text string) error {
	f.comments = append(f.comments, repo+"|"+id+"|"+text)
	return nil
}

// alertsHarness drives an AlertsFlow over a scripted feed with a private home.
type alertsHarness struct {
	t     *testing.T
	home  string
	flow  *AlertsFlow
	beads *fakeAlertBeads
	cfg   config.Supervisor
	feed  AlertsFeed
	err   error
	since []string
	now   time.Time
}

func newAlertsHarness(t *testing.T) *alertsHarness {
	t.Helper()
	home, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(home, 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", home)
	h := &alertsHarness{t: t, home: home, beads: &fakeAlertBeads{open: map[string][]AlertBead{}}, now: testNow}
	h.cfg.Alerts = config.DefaultSupervisorAlerts()
	h.cfg.Alerts.Enabled = true
	h.cfg.Alerts.Sources["prod"] = config.AlertSource{
		Enabled: true, Provider: "custom", Transport: "http", Endpoint: "http://feed.invalid",
		TargetRepo: "/repos/app",
	}
	h.flow = &AlertsFlow{Home: home, Beads: h.beads, Poll: func(_ context.Context, _ config.AlertSource, since string) (AlertsFeed, error) {
		h.since = append(h.since, since)
		return h.feed, h.err
	}}
	return h
}

func (h *alertsHarness) source(mut func(*config.AlertSource)) {
	src := h.cfg.Alerts.Sources["prod"]
	mut(&src)
	h.cfg.Alerts.Sources["prod"] = src
}

func (h *alertsHarness) tick() ([]WakeException, error) {
	h.t.Helper()
	return h.flow.Tick(context.Background(), Env{
		Config: h.cfg, Now: h.now, Trigger: TriggerPeriodic, RepoRoot: "/repos/self",
		Guardrails: config.DefaultGuardrails(),
	})
}

func (h *alertsHarness) mustTick() []WakeException {
	h.t.Helper()
	w, err := h.tick()
	if err != nil {
		h.t.Fatalf("Tick() = %v", err)
	}
	return w
}

func alertMsg(id, channel, state string) AlertsFeedMessage {
	return AlertsFeedMessage{
		ID: id, ChannelID: "id-" + channel, ChannelName: channel, Timestamp: testNow.Format(time.RFC3339),
		Severity: "critical", State: state, Title: "PostgreSQL replication lag", Body: "instance=pg-02 lag=45s",
		URL: "https://alerts.example/" + id,
	}
}

func TestAlertsKnownAlertGetsCommentsInGoWithoutWakes(t *testing.T) {
	h := newAlertsHarness(t)
	h.beads.open["/repos/app"] = []AlertBead{{ID: "app-1", Title: "PostgreSQL replication lag: pg-02"}}

	h.feed = AlertsFeed{Cursor: "c1", Messages: []AlertsFeedMessage{alertMsg("m1", "alerts-prod", "firing")}}
	if w := h.mustTick(); len(w) != 0 {
		t.Fatalf("known alert woke the LLM: %+v", w)
	}
	// The same message polled again (watermark not honoured) and a second
	// firing inside the rate limit add no comment.
	h.now = h.now.Add(time.Minute)
	h.feed = AlertsFeed{Cursor: "c2", Messages: []AlertsFeedMessage{alertMsg("m1", "alerts-prod", "firing"), alertMsg("m2", "alerts-prod", "firing")}}
	if w := h.mustTick(); len(w) != 0 {
		t.Fatalf("repeat woke the LLM: %+v", w)
	}
	if len(h.beads.comments) != 1 || !strings.HasPrefix(h.beads.comments[0], "/repos/app|app-1|") ||
		!strings.Contains(h.beads.comments[0], "Still firing") {
		t.Fatalf("comments = %q, want one occurrence comment on app-1", h.beads.comments)
	}

	h.now = h.now.Add(time.Minute)
	h.feed = AlertsFeed{Cursor: "c3", Messages: []AlertsFeedMessage{alertMsg("m3", "alerts-prod", "resolved")}}
	if w := h.mustTick(); len(w) != 0 {
		t.Fatalf("resolution woke the LLM: %+v", w)
	}
	if len(h.beads.comments) != 2 || !strings.Contains(h.beads.comments[1], "Resolved") {
		t.Fatalf("comments = %q, want a resolution comment second", h.beads.comments)
	}
}

func TestAlertsNewAlertWakesOnceAndResumesFromWatermark(t *testing.T) {
	h := newAlertsHarness(t)
	h.feed = AlertsFeed{Cursor: "c1", Messages: []AlertsFeedMessage{alertMsg("m1", "alerts-prod", "firing")}}

	w := h.mustTick()
	if len(w) != 1 || w[0].Kind != AlertsWakeNewAlert || w[0].Repo != "/repos/app" {
		t.Fatalf("wakes = %+v, want one new-alert for /repos/app", w)
	}
	label, _ := w[0].Facts["bead_label"].(string)
	if !strings.HasPrefix(label, "alert-fp:") {
		t.Fatalf("bead_label = %q, want an alert-fp: label", label)
	}

	h.feed = AlertsFeed{Cursor: "c2", Messages: []AlertsFeedMessage{alertMsg("m2", "alerts-prod", "firing")}}
	if w := h.mustTick(); len(w) != 0 {
		t.Fatalf("a second firing of the same alert woke again: %+v", w)
	}
	if len(h.since) != 2 || h.since[0] == "" || h.since[1] != "c1" {
		t.Fatalf("since = %q, want a lookback start then the stored cursor c1", h.since)
	}

	// Once the LLM files the bead, the alert is known; closing it makes a
	// recurrence new again.
	h.beads.open["/repos/app"] = []AlertBead{{ID: "app-2", Title: "x", Labels: []string{label}}}
	h.now = h.now.Add(time.Hour)
	h.feed = AlertsFeed{Cursor: "c3", Messages: []AlertsFeedMessage{alertMsg("m3", "alerts-prod", "firing")}}
	if w := h.mustTick(); len(w) != 0 || len(h.beads.comments) != 1 {
		t.Fatalf("labelled bead: wakes=%+v comments=%q, want no wake and one comment", w, h.beads.comments)
	}
	h.beads.open["/repos/app"] = nil
	h.feed = AlertsFeed{Cursor: "c4", Messages: []AlertsFeedMessage{alertMsg("m4", "alerts-prod", "firing")}}
	if w := h.mustTick(); len(w) != 1 {
		t.Fatalf("recurrence after the bead closed: wakes=%+v, want one", w)
	}
}

func TestAlertsFiltersChannelsAndRoutesRepos(t *testing.T) {
	h := newAlertsHarness(t)
	h.source(func(s *config.AlertSource) {
		s.ChannelPatterns = config.StringList{"alerts-*"}
		s.ExcludeChannels = config.StringList{"alerts-noisy*"}
		s.ChannelRepos = map[string]string{"alerts-db*": "/repos/db"}
	})
	h.feed = AlertsFeed{Cursor: "c1", Messages: []AlertsFeedMessage{
		alertMsg("m1", "general", "firing"),
		alertMsg("m2", "alerts-noisy-ci", "firing"),
		alertMsg("m3", "alerts-db-prod", "firing"),
		alertMsg("m4", "alerts-web", "firing"),
	}}
	h.feed.Messages[3].Title = "web 500s"

	w := h.mustTick()
	if len(w) != 2 {
		t.Fatalf("wakes = %+v, want two (general and noisy filtered)", w)
	}
	repos := map[string]string{}
	for _, e := range w {
		repos[e.Facts["channel"].(string)] = e.Repo
	}
	if repos["alerts-db-prod"] != "/repos/db" || repos["alerts-web"] != "/repos/app" {
		t.Fatalf("repos = %v, want channel_repos then target_repo", repos)
	}
}

func TestAlertsDrainPolicyIsDecidedInGo(t *testing.T) {
	cases := []struct {
		name  string
		mode  string
		title string
		want  string
	}{
		{name: "auto", mode: config.AlertDrainAuto, title: "disk full", want: "auto"},
		{name: "ask", mode: config.AlertDrainAsk, title: "disk full", want: "ask"},
		{name: "bead-only", mode: config.AlertDrainBeadOnly, title: "disk full", want: "bead-only"},
		{name: "never_unattended forces bead-only", mode: config.AlertDrainAuto, title: "Secrets rotation failing", want: "bead-only"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h := newAlertsHarness(t)
			p := 1
			h.source(func(s *config.AlertSource) { s.DrainMode = tc.mode; s.MaxDrainPriority = &p; s.ParentEpic = "app-epic" })
			m := alertMsg("m1", "alerts-prod", "firing")
			m.Title = tc.title
			h.feed = AlertsFeed{Cursor: "c1", Messages: []AlertsFeedMessage{m}}

			w := h.mustTick()
			if len(w) != 1 {
				t.Fatalf("wakes = %+v, want one", w)
			}
			if got := w[0].Facts["admit"]; got != tc.want {
				t.Errorf("admit = %v, want %s", got, tc.want)
			}
			if got := w[0].Facts["max_drain_priority"]; got != 1 {
				t.Errorf("max_drain_priority = %v, want 1", got)
			}
		})
	}
}

func TestAlertsMCPSourceWakesOnCadenceOnly(t *testing.T) {
	h := newAlertsHarness(t)
	h.source(func(s *config.AlertSource) {
		s.Transport, s.Provider, s.Server, s.Endpoint = "mcp", "discord", "discord-mcp", ""
		s.ChannelPatterns = config.StringList{"alerts-*"}
	})
	h.flow.Poll = func(context.Context, config.AlertSource, string) (AlertsFeed, error) {
		t.Fatal("an mcp source must not be polled in Go")
		return AlertsFeed{}, nil
	}

	first := h.mustTick()
	if len(first) != 1 || first[0].Kind != AlertsWakeMCPPoll || first[0].Target != "prod" {
		t.Fatalf("first tick = %+v, want one alerts-mcp-poll for prod", first)
	}
	h.now = h.now.Add(time.Minute)
	if w := h.mustTick(); len(w) != 0 {
		t.Fatalf("inside the cadence woke: %+v", w)
	}
	h.now = h.now.Add(10 * time.Minute)
	second := h.mustTick()
	if len(second) != 1 || second[0].DedupKey == first[0].DedupKey {
		t.Fatalf("second poll = %+v, want a wake with a fresh dedup key", second)
	}
}

func TestAlertsMCPPollPreservesSkillOwnedWatermarks(t *testing.T) {
	h := newAlertsHarness(t)
	h.source(func(s *config.AlertSource) {
		s.Transport, s.Provider, s.Server, s.Endpoint = "mcp", "discord", "discord-mcp", ""
	})
	dir := filepath.Join(h.home, ".lotan", "supervisor")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	statePath := filepath.Join(dir, "alerts-state.json")
	channels := `{"123":{"last_message_id":"999","last_polled_at":"2026-01-01T00:00:00Z","last_seen_at":"2026-01-01T00:00:00Z","name":"alerts-prod"}}`
	seed := `{"schema_version":1,"skill_note":"keep","sources":{"prod":{"channels":` + channels + `,"skill_flag":true}}}`
	if err := os.WriteFile(statePath, []byte(seed), 0o600); err != nil {
		t.Fatal(err)
	}

	if w := h.mustTick(); len(w) != 1 || w[0].Kind != AlertsWakeMCPPoll {
		t.Fatalf("tick = %+v, want one alerts-mcp-poll", w)
	}
	raw, err := os.ReadFile(statePath)
	if err != nil {
		t.Fatal(err)
	}
	var got struct {
		SkillNote string `json:"skill_note"`
		Sources   map[string]struct {
			Channels     json.RawMessage `json:"channels"`
			SkillFlag    bool            `json:"skill_flag"`
			LastPolledAt string          `json:"last_polled_at"`
		} `json:"sources"`
	}
	if err := json.Unmarshal(raw, &got); err != nil {
		t.Fatal(err)
	}
	prod := got.Sources["prod"]
	if prod.LastPolledAt == "" {
		t.Fatalf("Go did not record the poll: %s", raw)
	}
	var want, have any
	_ = json.Unmarshal([]byte(channels), &want)
	if err := json.Unmarshal(prod.Channels, &have); err != nil || !reflect.DeepEqual(want, have) {
		t.Fatalf("channels = %s, want %s", prod.Channels, channels)
	}
	if got.SkillNote != "keep" || !prod.SkillFlag {
		t.Fatalf("unknown keys were dropped: %s", raw)
	}
}

func TestAlertsFlappingAlertWakesOnEachEpisode(t *testing.T) {
	h := newAlertsHarness(t)
	reg, err := NewRegistry(h.flow)
	if err != nil {
		t.Fatal(err)
	}
	run := func() []WakeException {
		t.Helper()
		wakes, err := reg.Run(context.Background(), AlertsFlowName, Env{
			Config: h.cfg, Now: h.now, Trigger: TriggerPeriodic, RepoRoot: "/repos/self",
			Guardrails: config.DefaultGuardrails(),
		})
		if err != nil {
			t.Fatalf("Run() = %v", err)
		}
		return wakes
	}
	msg := func(id, state string) AlertsFeedMessage {
		m := alertMsg(id, "alerts-prod", state)
		m.Timestamp = h.now.Format(time.RFC3339)
		return m
	}

	h.feed = AlertsFeed{Messages: []AlertsFeedMessage{msg("m1", "firing")}}
	if w := run(); len(w) != 1 || w[0].Kind != AlertsWakeNewAlert {
		t.Fatalf("first episode wakes = %+v, want one new-alert", w)
	}

	// The alert resolves and re-fires in the tick right after the first wake.
	h.now = h.now.Add(time.Minute)
	resolved := msg("m2", "resolved")
	h.now = h.now.Add(time.Minute)
	h.feed = AlertsFeed{Messages: []AlertsFeedMessage{resolved, msg("m3", "firing")}}
	if w := run(); len(w) != 1 || w[0].Kind != AlertsWakeNewAlert {
		t.Fatalf("second episode wakes = %+v, want exactly one new-alert", w)
	}
}

func TestAlertsFailureLeavesWatermarkAndNeverDuplicates(t *testing.T) {
	h := newAlertsHarness(t)
	h.feed = AlertsFeed{Cursor: "c1", Messages: []AlertsFeedMessage{alertMsg("m1", "alerts-prod", "firing")}}
	h.beads.listErr = errors.New("bd down")
	if _, err := h.tick(); err == nil {
		t.Fatal("Tick() = nil, want the bead listing failure")
	}
	h.beads.listErr = nil
	if w := h.mustTick(); len(w) != 1 {
		t.Fatalf("retry wakes = %+v, want the alert once", w)
	}
	if h.since[1] == "c1" {
		t.Fatalf("since = %q: the watermark advanced past an unhandled message", h.since)
	}

	h.err = errors.New("feed down")
	for range 2 {
		if _, err := h.tick(); err == nil {
			t.Fatal("Tick() = nil, want the poll failure")
		}
	}
	h.feed.Messages = nil
	h.err = nil
	h.mustTick()
	h.err = errors.New("feed down")
	var down []WakeException
	for range 3 {
		w, _ := h.tick()
		down = append(down, w...)
	}
	if len(down) != 1 || down[0].Kind != AlertsWakeSourceDown {
		t.Fatalf("source-down wakes = %+v, want one after three straight failures", down)
	}
}

func TestAlertsHTTPFeedAuthAndPrivateState(t *testing.T) {
	const token = "s3cr3t-token-value"
	var gotAuth, gotSince string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth, gotSince = r.Header.Get("Authorization"), r.URL.Query().Get("since")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"schema": AlertsFeedSchema, "cursor": "cur-9",
			"messages": []AlertsFeedMessage{alertMsg("m1", "alerts-prod", "firing")},
		})
	}))
	defer srv.Close()
	t.Setenv("ALERTS_TOKEN", token)

	h := newAlertsHarness(t)
	h.flow.Poll = nil // the real feed client
	h.source(func(s *config.AlertSource) { s.Endpoint, s.CredentialEnv = srv.URL, "ALERTS_TOKEN" })

	if w := h.mustTick(); len(w) != 1 {
		t.Fatalf("wakes = %+v, want one", w)
	}
	if gotAuth != "Bearer "+token || gotSince == "" {
		t.Fatalf("Authorization=%q since=%q, want the bearer token and a lookback start", gotAuth, gotSince)
	}
	p := config.SupervisorAlertsStatePath(h.home)
	info, err := os.Stat(p)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Errorf("state mode = %v, want 0600", info.Mode().Perm())
	}
	raw, _ := os.ReadFile(p)
	if strings.Contains(string(raw), token) || !strings.Contains(string(raw), "cur-9") {
		t.Errorf("state = %s, want the cursor and no token", raw)
	}
}

func TestAlertsPollsOIDCSourceThroughDefaultFeedClient(t *testing.T) {
	srv, seen := bearerFeedServer(t, "tok-1")
	fake := &oidcclient.FakeTokenProvider{Current: "tok-1"}
	client, built := fakeProviderClient(fake)

	h := newAlertsHarness(t)
	h.flow.Poll = nil // no manual override: the flow polls through FeedClient
	h.flow.FeedClient = client
	h.source(func(s *config.AlertSource) {
		*s = oidcSource(srv.URL)
		s.Enabled, s.TargetRepo = true, "/repos/app"
	})

	wakes := h.mustTick()
	if len(wakes) != 1 || wakes[0].Kind != AlertsWakeNewAlert {
		t.Fatalf("wakes = %+v, want one new-alert from the OIDC feed", wakes)
	}
	h.now = h.now.Add(time.Minute)
	h.mustTick()
	if got := seen(); !slices.Equal(got, []string{"Bearer tok-1", "Bearer tok-1"}) {
		t.Errorf("Authorization headers = %q, want the OIDC token on every poll", got)
	}
	if *built != 1 {
		t.Errorf("providers built = %d, want 1 cached per source across ticks", *built)
	}
}

func TestAlertsDefaultsFeedClientWhenPollIsNil(t *testing.T) {
	srv, _ := bearerFeedServer(t, "")
	h := newAlertsHarness(t)
	h.flow.Poll = nil
	h.source(func(s *config.AlertSource) { s.Endpoint = srv.URL })
	if w := h.mustTick(); len(w) != 1 {
		t.Fatalf("wakes = %+v, want one new-alert polled over HTTP", w)
	}
	if h.flow.FeedClient == nil || h.flow.FeedClient.Home != h.home {
		t.Fatalf("FeedClient = %+v, want a default client rooted at the flow's home", h.flow.FeedClient)
	}
}
