package supervisorflows

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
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
// comment and close.
type fakeAlertBeads struct {
	open     map[string][]AlertBead
	comments []string // "repo|bead|text"
	closed   []string // "repo|bead|reason"
	listErr  error
	closeErr error
}

func (f *fakeAlertBeads) OpenAlertBeads(_ context.Context, repo, _ string) ([]AlertBead, error) {
	return append([]AlertBead(nil), f.open[repo]...), f.listErr
}

func (f *fakeAlertBeads) CommentBead(_ context.Context, repo, id, text string) error {
	f.comments = append(f.comments, repo+"|"+id+"|"+text)
	return nil
}

func (f *fakeAlertBeads) CloseBead(_ context.Context, repo, id, reason string) error {
	if f.closeErr != nil {
		return f.closeErr
	}
	f.closed = append(f.closed, repo+"|"+id+"|"+reason)
	f.open[repo] = slices.DeleteFunc(f.open[repo], func(b AlertBead) bool { return b.ID == id })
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

func TestAlertsRecurringNoiseThresholdCooldownResetAndDisabled(t *testing.T) {
	t.Run("threshold cooldown and reset on resolution", func(t *testing.T) {
		h := newAlertsHarness(t)
		h.cfg.Alerts.NoiseRewakeOccurrences = 3
		h.cfg.Alerts.NoiseRewakeCooldownMinutes = 60

		msg := func(id, state string) AlertsFeedMessage {
			m := alertMsg(id, "alerts-prod", state)
			m.Timestamp = h.now.Format(time.RFC3339)
			return m
		}

		// New firing emits new-alert and sets LastWakeAt = h.now.
		h.feed = AlertsFeed{Messages: []AlertsFeedMessage{msg("m1", "firing")}}
		w := h.mustTick()
		if len(w) != 1 || w[0].Kind != AlertsWakeNewAlert {
			t.Fatalf("first wake = %+v, want new-alert", w)
		}
		label, _ := w[0].Facts["bead_label"].(string)
		h.beads.open["/repos/app"] = []AlertBead{{ID: "app-42", Title: "PostgreSQL lag", Labels: []string{label}}}

		// Three firings inside cooldown: reaches threshold (3) but cooldown (60m) has not elapsed.
		for i, id := range []string{"m2", "m3", "m4"} {
			h.now = h.now.Add(10 * time.Minute)
			h.feed = AlertsFeed{Messages: []AlertsFeedMessage{msg(id, "firing")}}
			if w := h.mustTick(); len(w) != 0 {
				t.Fatalf("firing %d inside cooldown woke: %+v", i+1, w)
			}
		}

		// Advance past cooldown (total 70m since new-alert) and fire again -> alert-recurring-noise.
		h.now = h.now.Add(40 * time.Minute)
		h.feed = AlertsFeed{Messages: []AlertsFeedMessage{msg("m5", "firing")}}
		w = h.mustTick()
		if len(w) != 1 || w[0].Kind != AlertsWakeRecurringNoise || w[0].Severity != WakeEscalate ||
			w[0].Repo != "/repos/app" || w[0].Target != "app-42" {
			t.Fatalf("recurring wake = %+v, want alert-recurring-noise escalate for app-42", w)
		}
		firstDedup := w[0].DedupKey
		if got := w[0].Facts["occurrences_since_wake"]; got != 4 {
			t.Errorf("occurrences_since_wake = %v, want 4", got)
		}
		if got := w[0].Facts["total_occurrences"]; got != 5 {
			t.Errorf("total_occurrences = %v, want 5", got)
		}

		// Counter was reset: 2 firings after another full cooldown still stay below threshold 3.
		h.now = h.now.Add(2 * time.Hour)
		h.feed = AlertsFeed{Messages: []AlertsFeedMessage{msg("m6", "firing"), msg("m7", "firing")}}
		if w := h.mustTick(); len(w) != 0 {
			t.Fatalf("below threshold after reset woke: %+v", w)
		}

		// 3rd firing after reset triggers a second recurring-noise wake with a fresh DedupKey.
		h.now = h.now.Add(time.Minute)
		h.feed = AlertsFeed{Messages: []AlertsFeedMessage{msg("m8", "firing")}}
		w = h.mustTick()
		if len(w) != 1 || w[0].Kind != AlertsWakeRecurringNoise || w[0].DedupKey == firstDedup {
			t.Fatalf("second recurring wake = %+v, want fresh DedupKey != %q", w, firstDedup)
		}

		// Accumulate 2 firings after cooldown (counter=2, below threshold 3), then
		// resolve to clear episode counters. If resolution failed to reset, the 2
		// post-resolution firings below would carry over to 4 >= 3 and wake.
		h.now = h.now.Add(2 * time.Hour)
		h.feed = AlertsFeed{Messages: []AlertsFeedMessage{msg("m9", "firing"), msg("m10", "firing")}}
		if w := h.mustTick(); len(w) != 0 {
			t.Fatalf("pre-resolution firings below threshold woke: %+v", w)
		}

		// Resolution comments on and auto-closes the auto-filed bead and clears episode counters.
		h.now = h.now.Add(time.Minute)
		h.feed = AlertsFeed{Messages: []AlertsFeedMessage{msg("m11", "resolved")}}
		if w := h.mustTick(); len(w) != 0 {
			t.Fatalf("resolution woke: %+v", w)
		}

		// Re-open a bead for the next episode: after resolution and cooldown, 2 firings
		// on the open bead do not re-wake (counter was reset to 0 rather than carrying over from 2).
		h.beads.open["/repos/app"] = []AlertBead{{ID: "app-42", Title: "PostgreSQL lag", Labels: []string{label}}}
		h.now = h.now.Add(2 * time.Hour)
		h.feed = AlertsFeed{Messages: []AlertsFeedMessage{msg("m12", "firing"), msg("m13", "firing")}}
		if w := h.mustTick(); len(w) != 0 {
			t.Fatalf("post-resolution firings below threshold woke: %+v", w)
		}
	})

	t.Run("zero disables recurring noise", func(t *testing.T) {
		h := newAlertsHarness(t)
		h.cfg.Alerts.NoiseRewakeOccurrences = 0
		h.cfg.Alerts.NoiseRewakeCooldownMinutes = 1
		h.beads.open["/repos/app"] = []AlertBead{{ID: "app-99", Title: "PostgreSQL replication lag"}}

		for i, id := range []string{"m1", "m2", "m3", "m4", "m5", "m6"} {
			h.now = h.now.Add(2 * time.Hour)
			m := alertMsg(id, "alerts-prod", "firing")
			m.Timestamp = h.now.Format(time.RFC3339)
			h.feed = AlertsFeed{Messages: []AlertsFeedMessage{m}}
			if w := h.mustTick(); len(w) != 0 {
				t.Fatalf("disabled recurring noise woke on firing %d: %+v", i+1, w)
			}
		}
	})
}

func TestAlertsIngestMessagesParityWithTickAndStateStoreRoundTrip(t *testing.T) {
	store := &FakeAlertsStateStore{}
	beads := &fakeAlertBeads{open: map[string][]AlertBead{}}
	cfg := config.Supervisor{Alerts: config.DefaultSupervisorAlerts()}
	cfg.Alerts.Enabled = true
	cfg.Alerts.NoiseRewakeOccurrences = 2
	cfg.Alerts.NoiseRewakeCooldownMinutes = 30
	src := config.AlertSource{
		Enabled:         true,
		Provider:        "custom",
		Transport:       "http",
		TargetRepo:      "/repos/app",
		ChannelPatterns: config.StringList{"alerts-*"},
		ChannelRepos:    map[string]string{"alerts-db*": "/repos/db"},
	}

	now := testNow
	env := func() Env {
		return Env{Config: cfg, Now: now, Trigger: TriggerExplicit, Guardrails: config.DefaultGuardrails()}
	}
	flow := &AlertsFlow{StateStore: store, Beads: beads}

	// Batch 1: one filtered channel + one routed alert.
	mFiltered := alertMsg("wh-1", "general", "firing")
	mFiring := alertMsg("wh-2", "alerts-db-prod", "firing")
	mFiring.Timestamp = now.Format(time.RFC3339)
	res, err := flow.IngestMessages(context.Background(), env(), "grafana", "webhook:grafana", src, []AlertsFeedMessage{mFiltered, mFiring})
	if err != nil {
		t.Fatalf("IngestMessages() = %v", err)
	}
	if res.Received != 2 || res.Processed != 2 || len(res.Wakes) != 1 || res.Wakes[0].Kind != AlertsWakeNewAlert || res.Wakes[0].Repo != "/repos/db" {
		t.Fatalf("res = %+v, want Received=2 Processed=2 1 new-alert for /repos/db", res)
	}
	label, _ := res.Wakes[0].Facts["bead_label"].(string)

	// Fresh AlertsFlow instance sharing the same StateStore (simulating restart):
	// duplicate delivery is ignored (Processed=0), no duplicate wake.
	restarted := &AlertsFlow{StateStore: store, Beads: beads}
	res, err = restarted.IngestMessages(context.Background(), env(), "grafana", "webhook:grafana", src, []AlertsFeedMessage{mFiring})
	if err != nil {
		t.Fatalf("duplicate IngestMessages() = %v", err)
	}
	if res.Received != 1 || res.Processed != 0 || len(res.Wakes) != 0 {
		t.Fatalf("duplicate res = %+v, want Received=1 Processed=0 0 wakes", res)
	}

	// Open bead exists; two firings after cooldown emit alert-recurring-noise.
	beads.open["/repos/db"] = []AlertBead{{ID: "db-7", Title: "lag", Labels: []string{label}}}
	now = now.Add(time.Hour)
	mRepeat1 := alertMsg("wh-3", "alerts-db-prod", "firing")
	mRepeat1.Timestamp = now.Format(time.RFC3339)
	mRepeat2 := alertMsg("wh-4", "alerts-db-prod", "firing")
	mRepeat2.Timestamp = now.Format(time.RFC3339)
	res, err = restarted.IngestMessages(context.Background(), env(), "grafana", "webhook:grafana", src, []AlertsFeedMessage{mRepeat1, mRepeat2})
	if err != nil {
		t.Fatalf("recurring IngestMessages() = %v", err)
	}
	if res.Received != 2 || res.Processed != 2 || len(res.Wakes) != 1 || res.Wakes[0].Kind != AlertsWakeRecurringNoise || res.Wakes[0].Target != "db-7" {
		t.Fatalf("recurring res = %+v, want alert-recurring-noise for db-7", res)
	}
}

func TestAlertsTickPrunesOnlyDisabledPollKeysNotWebhook(t *testing.T) {
	store := &FakeAlertsStateStore{
		Data: map[string][]byte{
			"poll:active":     []byte(`{"cursor":"c1"}`),
			"poll:disabled":   []byte(`{"cursor":"c2"}`),
			"poll:removed":    []byte(`{"cursor":"c3"}`),
			"webhook:grafana": []byte(`{"last_polled_at":"2026-01-01T00:00:00Z"}`),
		},
	}
	cfg := config.Supervisor{Alerts: config.DefaultSupervisorAlerts()}
	cfg.Alerts.Enabled = true
	cfg.Alerts.Sources["active"] = config.AlertSource{
		Enabled: true, Provider: "custom", Transport: "http", Endpoint: "http://feed.invalid", TargetRepo: "/repos/app",
	}
	cfg.Alerts.Sources["disabled"] = config.AlertSource{
		Enabled: false, Provider: "custom", Transport: "http", Endpoint: "http://feed.invalid", TargetRepo: "/repos/app",
	}

	flow := &AlertsFlow{
		StateStore: store,
		Poll: func(context.Context, config.AlertSource, string) (AlertsFeed, error) {
			return AlertsFeed{Cursor: "c1-next"}, nil
		},
	}
	if _, err := flow.Tick(context.Background(), Env{Config: cfg, Now: testNow, Guardrails: config.DefaultGuardrails()}); err != nil {
		t.Fatalf("Tick() = %v", err)
	}
	keys, err := store.ListSources(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"poll:active", "webhook:grafana"}
	if !slices.Equal(keys, want) {
		t.Fatalf("remaining state keys = %v, want %v", keys, want)
	}
}

func TestAlertsGuardrailsForRepoAppliesAlongsideGlobal(t *testing.T) {
	h := newAlertsHarness(t)
	h.source(func(s *config.AlertSource) {
		s.DrainMode = config.AlertDrainAuto
		s.ChannelRepos = map[string]string{"alerts-billing": "/repos/billing"}
	})
	h.flow.GuardrailsForRepo = func(repo string) config.Guardrails {
		if repo == "/repos/billing" {
			return config.Guardrails{NeverUnattended: []string{"payments"}}
		}
		return config.Guardrails{}
	}

	mBillingRepoToken := alertMsg("m1", "alerts-billing", "firing")
	mBillingRepoToken.Title = "Payments ledger drift"
	mAppRepoToken := alertMsg("m2", "alerts-prod", "firing")
	mAppRepoToken.Title = "Payments latency spike"
	mBillingGlobalToken := alertMsg("m3", "alerts-billing", "firing")
	mBillingGlobalToken.Title = "Secrets sync failing"

	h.feed = AlertsFeed{Messages: []AlertsFeedMessage{mBillingRepoToken, mAppRepoToken, mBillingGlobalToken}}
	wakes := h.mustTick()
	if len(wakes) != 3 {
		t.Fatalf("wakes = %+v, want 3", wakes)
	}
	byTitle := map[string]WakeException{}
	for _, w := range wakes {
		byTitle[w.Facts["title"].(string)] = w
	}
	if w := byTitle["Payments ledger drift"]; w.Facts["admit"] != config.AlertDrainBeadOnly || w.Facts["never_unattended_hit"] != "payments" {
		t.Errorf("billing repo token wake = %+v, want bead-only hit payments", w.Facts)
	}
	if w := byTitle["Payments latency spike"]; w.Facts["admit"] != config.AlertDrainAuto {
		t.Errorf("app repo wake = %+v, want auto (payments is only on billing)", w.Facts)
	}
	if w := byTitle["Secrets sync failing"]; w.Facts["admit"] != config.AlertDrainBeadOnly || w.Facts["never_unattended_hit"] != "secrets" {
		t.Errorf("billing global token wake = %+v, want bead-only hit secrets", w.Facts)
	}
}

func TestAlertsMCPStaleWatermarkEscalatesAndRecovers(t *testing.T) {
	h := newAlertsHarness(t)
	h.source(func(s *config.AlertSource) {
		s.Transport, s.Provider, s.Server, s.Endpoint = "mcp", "discord", "zaphon", ""
		s.TargetRepo = "/repos/app"
	})
	reg, err := NewRegistry(h.flow)
	if err != nil {
		t.Fatal(err)
	}
	run := func() FlowReport {
		t.Helper()
		rep, err := reg.RunReport(context.Background(), AlertsFlowName, Env{
			Config: h.cfg, Now: h.now, Trigger: TriggerPeriodic, RepoRoot: "/repos/self",
			Guardrails: config.DefaultGuardrails(),
		})
		if err != nil {
			t.Fatalf("RunReport() = %v", err)
		}
		return rep
	}

	const wantKey = "alerts|alert-source-unavailable|prod|stale-watermark"
	// Initial wake plus 2 unacked intervals stay below the stale threshold (3).
	for i := range alertsSourceDownAfter {
		rep := run()
		if rep.Emitted[wantKey] {
			t.Fatalf("interval %d emitted stale-watermark prematurely: %+v", i, rep.Wakes)
		}
		if i == 0 && (len(rep.Wakes) != 1 || rep.Wakes[0].Facts["state_file"] != config.SupervisorAlertsStatePath(h.home)) {
			t.Fatalf("initial mcp wake facts = %+v, want state_file=%q", rep.Wakes, config.SupervisorAlertsStatePath(h.home))
		}
		h.now = h.now.Add(10 * time.Minute)
	}

	// 3rd unacked interval raises one alert-source-unavailable escalation.
	rep := run()
	if !rep.Emitted[wantKey] {
		t.Fatalf("after %d unacked intervals, Emitted = %v, want %q", alertsSourceDownAfter, rep.Emitted, wantKey)
	}
	var staleWake *WakeException
	for i := range rep.Wakes {
		if rep.Wakes[i].Kind == AlertsWakeSourceDown {
			staleWake = &rep.Wakes[i]
		}
	}
	if staleWake == nil || staleWake.Severity != WakeEscalate || staleWake.Target != "prod|stale-watermark" {
		t.Fatalf("stale wake = %+v, want alert-source-unavailable escalate for prod|stale-watermark", staleWake)
	}
	// Alerts that cannot be read hide every other incident: sev1.
	if sev, _, _ := Classify(AlertsFlowName, staleWake.Kind, staleWake.Severity, staleWake.Facts); sev != Sev1 {
		t.Fatalf("stale wake severity = %s, want sev1 (facts %v)", sev, staleWake.Facts)
	}

	// An intermediate tick inside the cadence keeps the level key emitted
	// without re-waking the LLM.
	h.now = h.now.Add(time.Minute)
	mid := run()
	if !mid.Emitted[wantKey] || len(mid.Wakes) != 0 {
		t.Fatalf("mid-interval tick: emitted=%v wakes=%+v, want level key kept and 0 new wakes", mid.Emitted, mid.Wakes)
	}

	// Supervisor advances the channel watermark in alerts-state.json: recovery
	// clears the level key on the very next tick so the escalation auto-resolves.
	statePath := config.SupervisorAlertsStatePath(h.home)
	raw, err := os.ReadFile(statePath)
	if err != nil {
		t.Fatal(err)
	}
	var doc map[string]any
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatal(err)
	}
	srcDoc := doc["sources"].(map[string]any)["prod"].(map[string]any)
	srcDoc["channels"] = map[string]any{
		"123": map[string]any{
			"last_message_id": "9999",
			"last_polled_at":  h.now.Format(time.RFC3339),
			"last_seen_at":    h.now.Format(time.RFC3339),
		},
	}
	updated, err := json.Marshal(doc)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(statePath, updated, 0o600); err != nil {
		t.Fatal(err)
	}

	h.now = h.now.Add(time.Minute)
	rec := run()
	if rec.Emitted[wantKey] {
		t.Fatalf("after watermark advance, Emitted still has %q: %v", wantKey, rec.Emitted)
	}
	// Next due poll starts fresh with 0 unacked polls.
	h.now = h.now.Add(10 * time.Minute)
	next := run()
	if next.Emitted[wantKey] {
		t.Fatalf("next due poll after recovery re-emitted %q", wantKey)
	}

	// Quiet healthy source: updating only last_acked_at (zero new messages) on
	// every poll keeps the unacked counter at 0 and never escalates.
	writeAck := func(at time.Time) {
		t.Helper()
		b, err := os.ReadFile(statePath)
		if err != nil {
			t.Fatal(err)
		}
		var d map[string]any
		if err := json.Unmarshal(b, &d); err != nil {
			t.Fatal(err)
		}
		d["sources"].(map[string]any)["prod"].(map[string]any)["last_acked_at"] = at.Format(time.RFC3339)
		out, err := json.Marshal(d)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(statePath, out, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	for i := range alertsSourceDownAfter + 2 {
		writeAck(h.now)
		h.now = h.now.Add(10 * time.Minute)
		q := run()
		if q.Emitted[wantKey] {
			t.Fatalf("quiet acked interval %d falsely emitted %q", i, wantKey)
		}
	}

	// Counter carryover: 2 unacked intervals followed by no-target-repo and
	// recovery must reset the unacked counter so stale-watermark takes a full
	// alertsSourceDownAfter new unacked intervals after recovery.
	for range alertsSourceDownAfter - 1 {
		h.now = h.now.Add(10 * time.Minute)
		if r := run(); r.Emitted[wantKey] {
			t.Fatalf("emitted %q before threshold", wantKey)
		}
	}
	h.source(func(s *config.AlertSource) { s.TargetRepo = "" })
	h.now = h.now.Add(10 * time.Minute)
	noRepo := func() FlowReport {
		t.Helper()
		r, err := reg.RunReport(context.Background(), AlertsFlowName, Env{
			Config: h.cfg, Now: h.now, Trigger: TriggerPeriodic, RepoRoot: "",
			Guardrails: config.DefaultGuardrails(),
		})
		if err != nil {
			t.Fatalf("RunReport() = %v", err)
		}
		return r
	}()
	if !noRepo.Emitted["alerts|alert-source-unavailable|prod|no-target-repo"] {
		t.Fatalf("expected no-target-repo escalation, got %v", noRepo.Emitted)
	}
	h.source(func(s *config.AlertSource) { s.TargetRepo = "/repos/app" })
	for i := range alertsSourceDownAfter {
		h.now = h.now.Add(10 * time.Minute)
		if r := run(); r.Emitted[wantKey] {
			t.Fatalf("post-recovery interval %d emitted %q prematurely (carryover)", i, wantKey)
		}
	}
	h.now = h.now.Add(10 * time.Minute)
	if r := run(); !r.Emitted[wantKey] {
		t.Fatalf("after %d fresh unacked intervals post-recovery, expected %q in %v", alertsSourceDownAfter, wantKey, r.Emitted)
	}

	// Under agy with the source's MCP server absent from runtime.mcp_servers
	// (the harness may provide it), the configuration proves nothing: a
	// watermark that stops advancing still raises stale-watermark.
	h.cfg.Runtime.Harness = config.SupervisorHarnessAgy
	h.cfg.Runtime.MCPServers = nil
	raised := false
	for range alertsSourceDownAfter + 1 {
		h.now = h.now.Add(10 * time.Minute)
		raised = raised || run().Emitted[wantKey]
	}
	if !raised {
		t.Fatalf("under agy with the server only in the harness config, an unacked watermark never raised %q", wantKey)
	}
}

func TestAlertsStoreModeMCPNeverStaleEscalates(t *testing.T) {
	store := &FakeAlertsStateStore{}
	flow := &AlertsFlow{StateStore: store}
	reg, err := NewRegistry(flow)
	if err != nil {
		t.Fatal(err)
	}
	cfg := config.DefaultSupervisor()
	cfg.Alerts.Enabled = true
	cfg.Alerts.PollIntervalSeconds = 60
	cfg.Alerts.Sources = map[string]config.AlertSource{
		"zaphon-alerts": {
			Enabled:    true,
			Provider:   "discord",
			Transport:  "mcp",
			Server:     "zaphon",
			TargetRepo: "tehomio/alpha",
		},
	}
	now := time.Date(2026, 4, 1, 12, 0, 0, 0, time.UTC)
	run := func() FlowReport {
		t.Helper()
		rep, err := reg.RunReport(context.Background(), AlertsFlowName, Env{
			Config: cfg, Now: now, Trigger: TriggerPeriodic,
			Guardrails: config.DefaultGuardrails(),
		})
		if err != nil {
			t.Fatalf("RunReport() = %v", err)
		}
		return rep
	}

	// Hub/StateStore mode has no supervisor-to-hub ack channel: 5 due intervals
	// must emit 5 alerts-mcp-poll wakes and zero stale-watermark escalations.
	for i := range 5 {
		rep := run()
		if len(rep.Wakes) != 1 || rep.Wakes[0].Kind != AlertsWakeMCPPoll {
			t.Fatalf("interval %d wakes = %+v, want single alerts-mcp-poll", i, rep.Wakes)
		}
		for k := range rep.Emitted {
			if strings.Contains(k, AlertsReasonStaleWatermark) {
				t.Fatalf("interval %d emitted false hub stale-watermark key %q", i, k)
			}
		}
		now = now.Add(61 * time.Second)
	}

	// Missing target_repo in hub/StateStore mode still escalates, using the
	// hub dedup prefix so hub PruneLevel scopes to hub-emitted escalations.
	src := cfg.Alerts.Sources["zaphon-alerts"]
	src.TargetRepo = ""
	cfg.Alerts.Sources["zaphon-alerts"] = src
	rep := run()
	const wantHubKey = AlertsHubDedupPrefix + "zaphon-alerts|" + AlertsReasonNoTargetRepo
	if !rep.Emitted[wantHubKey] {
		t.Fatalf("hub no-target-repo Emitted = %v, want %q", rep.Emitted, wantHubKey)
	}
}

func TestAlertsNoTargetRepoEscalatesOnceAndRecovers(t *testing.T) {
	h := newAlertsHarness(t)
	h.source(func(s *config.AlertSource) {
		s.Transport, s.Provider, s.Server, s.Endpoint = "mcp", "discord", "zaphon", ""
		s.TargetRepo = ""
		s.ChannelRepos = nil
	})
	reg, err := NewRegistry(h.flow)
	if err != nil {
		t.Fatal(err)
	}
	run := func() FlowReport {
		t.Helper()
		rep, err := reg.RunReport(context.Background(), AlertsFlowName, Env{
			Config: h.cfg, Now: h.now, Trigger: TriggerPeriodic, RepoRoot: "",
			Guardrails: config.DefaultGuardrails(),
		})
		if err != nil {
			t.Fatalf("RunReport() = %v", err)
		}
		return rep
	}

	const wantKey = "alerts|alert-source-unavailable|prod|no-target-repo"
	first := run()
	if len(first.Wakes) != 1 || first.Wakes[0].Kind != AlertsWakeSourceDown || first.Wakes[0].Target != "prod|no-target-repo" || !first.Emitted[wantKey] {
		t.Fatalf("first tick = %+v (emitted=%v), want single no-target-repo escalation and no alerts-mcp-poll", first.Wakes, first.Emitted)
	}

	// Second tick keeps the level key open without emitting a duplicate wake.
	h.now = h.now.Add(10 * time.Minute)
	second := run()
	if len(second.Wakes) != 0 || !second.Emitted[wantKey] {
		t.Fatalf("second tick = %+v (emitted=%v), want 0 new wakes and level key kept", second.Wakes, second.Emitted)
	}

	// Configuring target_repo clears the escalation key and resumes mcp polling.
	h.source(func(s *config.AlertSource) { s.TargetRepo = "tehomio/alpha" })
	h.now = h.now.Add(10 * time.Minute)
	recovered := run()
	if recovered.Emitted[wantKey] {
		t.Fatalf("recovered tick still emitted %q", wantKey)
	}
	if len(recovered.Wakes) != 1 || recovered.Wakes[0].Kind != AlertsWakeMCPPoll {
		t.Fatalf("recovered wakes = %+v, want alerts-mcp-poll", recovered.Wakes)
	}

	// Unroutable channel on a polled source with channel_repos (no target_repo):
	// marks the unroutable message processed and advances the cursor so routable
	// alerts in the same batch are processed once without stalling; keeps the
	// no-target-repo escalation open across empty polls and transient poll errors
	// (including multi-source ticks), handles >32-channel overflow, and resolves
	// once routing is fixed.
	t.Run("unroutable-channel", func(t *testing.T) {
		ch := newAlertsHarness(t)
		ch.source(func(s *config.AlertSource) {
			s.Transport = "http"
			s.TargetRepo = ""
			s.ChannelPatterns = nil
			s.ChannelRepos = map[string]string{"prod-*": "/repos/prod"}
		})
		// Add a second enabled source so a transient poll error on "prod" still
		// returns (wakes, nil) from Tick, exercising multi-source level pruning.
		ch.cfg.Alerts.Sources["other"] = config.AlertSource{
			Enabled:    true,
			Transport:  "http",
			TargetRepo: "/repos/other",
		}
		routableMsg := AlertsFeedMessage{
			ID:          "m-prod-1",
			ChannelID:   "c-prod",
			ChannelName: "prod-alerts",
			Title:       "ProdDown",
			Severity:    "critical",
			State:       "firing",
			Timestamp:   ch.now.Format(time.RFC3339),
		}
		unroutableMsg := AlertsFeedMessage{
			ID:          "m-staging-1",
			ChannelID:   "c-staging",
			ChannelName: "staging-alerts",
			Title:       "StagingDown",
			Severity:    "critical",
			State:       "firing",
			Timestamp:   ch.now.Format(time.RFC3339),
		}
		var sawSince []string
		prodFeed := AlertsFeed{Cursor: "cur-1", Messages: []AlertsFeedMessage{routableMsg, unroutableMsg}}
		var prodErr error
		var otherFeed AlertsFeed
		ch.flow.Poll = func(_ context.Context, src config.AlertSource, since string) (AlertsFeed, error) {
			if src.TargetRepo == "/repos/other" {
				return otherFeed, nil
			}
			sawSince = append(sawSince, since)
			if prodErr != nil {
				return AlertsFeed{}, prodErr
			}
			return prodFeed, nil
		}
		chReg, err := NewRegistry(ch.flow)
		if err != nil {
			t.Fatal(err)
		}
		runCh := func() FlowReport {
			t.Helper()
			rep, err := chReg.RunReport(context.Background(), AlertsFlowName, Env{
				Config: ch.cfg, Now: ch.now, Trigger: TriggerPeriodic, RepoRoot: "",
				Guardrails: config.DefaultGuardrails(),
			})
			if err != nil {
				t.Fatalf("RunReport() = %v", err)
			}
			return rep
		}

		// Tick 1: routable alert wakes once, unroutable alert is dropped with
		// a descriptive no-target-repo escalation, and the cursor advances.
		r1 := runCh()
		if !r1.Emitted[wantKey] {
			t.Fatalf("tick 1 emitted = %v, want %q", r1.Emitted, wantKey)
		}
		var newAlerts int
		var escWake *WakeException
		for i := range r1.Wakes {
			switch r1.Wakes[i].Kind {
			case AlertsWakeNewAlert:
				newAlerts++
				if r1.Wakes[i].Repo != "/repos/prod" {
					t.Fatalf("new-alert repo = %q, want /repos/prod", r1.Wakes[i].Repo)
				}
			case AlertsWakeSourceDown:
				escWake = &r1.Wakes[i]
			}
		}
		if newAlerts != 1 || escWake == nil || escWake.Target != "prod|no-target-repo" {
			t.Fatalf("tick 1 wakes = %+v, want 1 new-alert and 1 no-target-repo escalation", r1.Wakes)
		}
		if !strings.Contains(escWake.Summary, "staging-alerts") {
			t.Fatalf("tick 1 escalation summary = %q, want unroutable channel name staging-alerts", escWake.Summary)
		}

		// Tick 2 (empty feed): cursor advanced to cur-1; level key stays emitted
		// with 0 new wakes; routable alert is not replayed.
		prodFeed = AlertsFeed{Cursor: "cur-2"}
		ch.now = ch.now.Add(10 * time.Minute)
		r2 := runCh()
		if len(r2.Wakes) != 0 || !r2.Emitted[wantKey] {
			t.Fatalf("tick 2 = %+v (emitted=%v), want 0 new wakes and level key kept", r2.Wakes, r2.Emitted)
		}
		if len(sawSince) < 2 || sawSince[1] != "cur-1" {
			t.Fatalf("tick 2 since = %v, want cursor advanced to cur-1", sawSince)
		}

		// Tick 3 (transient poll error on prod while "other" emits a wake):
		// prod|no-target-repo must remain emitted so level pruning never closes it.
		prodErr = errors.New("temporary 503")
		otherFeed = AlertsFeed{Cursor: "o-1", Messages: []AlertsFeedMessage{{
			ID: "m-other-1", ChannelName: "other-ch", Title: "OtherDown", State: "firing",
			Timestamp: ch.now.Format(time.RFC3339),
		}}}
		ch.now = ch.now.Add(10 * time.Minute)
		r3 := runCh()
		if !r3.Emitted[wantKey] {
			t.Fatalf("tick 3 (transient poll error) dropped %q from Emitted=%v", wantKey, r3.Emitted)
		}
		prodErr = nil
		otherFeed = AlertsFeed{Cursor: "o-1"}

		// Recovery: adding staging-* routing resolves the no-target-repo key on
		// the next tick even with an empty feed.
		ch.source(func(s *config.AlertSource) {
			s.ChannelRepos = map[string]string{
				"prod-*":    "/repos/prod",
				"staging-*": "/repos/staging",
			}
		})
		prodFeed = AlertsFeed{Cursor: "cur-3"}
		ch.now = ch.now.Add(10 * time.Minute)
		r4 := runCh()
		if r4.Emitted[wantKey] {
			t.Fatalf("recovery tick still emitted %q", wantKey)
		}

		// Overflow beyond alertsMaxUnroutableChannels keeps the escalation open
		// and mentions overflow even after listed channels are routed, until a
		// catch-all target_repo resolves it.
		var overflowMsgs []AlertsFeedMessage
		for i := range alertsMaxUnroutableChannels + 2 {
			overflowMsgs = append(overflowMsgs, AlertsFeedMessage{
				ID:          fmt.Sprintf("m-ov-%d", i),
				ChannelName: fmt.Sprintf("unlisted-%02d", i),
				Title:       "OverflowAlert",
				State:       "firing",
				Timestamp:   ch.now.Format(time.RFC3339),
			})
		}
		prodFeed = AlertsFeed{Cursor: "cur-4", Messages: overflowMsgs}
		ch.now = ch.now.Add(10 * time.Minute)
		r5 := runCh()
		if !r5.Emitted[wantKey] || len(r5.Wakes) != 1 || !strings.Contains(r5.Wakes[0].Summary, "overflow") {
			t.Fatalf("overflow tick wakes=%+v emitted=%v, want overflow summary and %q", r5.Wakes, r5.Emitted, wantKey)
		}
		// Routing only unlisted-0* leaves channels 10-33 and overflow unresolved.
		ch.source(func(s *config.AlertSource) {
			s.ChannelRepos["unlisted-0*"] = "/repos/unlisted"
		})
		prodFeed = AlertsFeed{Cursor: "cur-5"}
		ch.now = ch.now.Add(10 * time.Minute)
		r6 := runCh()
		if !r6.Emitted[wantKey] {
			t.Fatalf("overflow tick after partial routing dropped %q", wantKey)
		}
		// Restricting channel_patterns to patterns that are all routed clears
		// overflow and resolves the key without requiring a catch-all target_repo.
		ch.source(func(s *config.AlertSource) {
			s.ChannelPatterns = []string{"prod-*", "staging-*", "unlisted-*"}
			s.ChannelRepos["unlisted-*"] = "/repos/unlisted"
		})
		ch.now = ch.now.Add(10 * time.Minute)
		r7 := runCh()
		if r7.Emitted[wantKey] {
			t.Fatalf("full pattern-routing recovery tick still emitted %q", wantKey)
		}
		// Re-trigger overflow with unrestricted channels, then verify catch-all
		// target_repo clears overflow and resolves the key.
		ch.source(func(s *config.AlertSource) {
			s.ChannelPatterns = nil
			delete(s.ChannelRepos, "unlisted-*")
			delete(s.ChannelRepos, "unlisted-0*")
		})
		var overflowMsgs2 []AlertsFeedMessage
		for i := range alertsMaxUnroutableChannels + 2 {
			overflowMsgs2 = append(overflowMsgs2, AlertsFeedMessage{
				ID:          fmt.Sprintf("m-ov2-%d", i),
				ChannelName: fmt.Sprintf("extra-%02d", i),
				Title:       "OverflowAlert2",
				State:       "firing",
				Timestamp:   ch.now.Format(time.RFC3339),
			})
		}
		prodFeed = AlertsFeed{Cursor: "cur-6", Messages: overflowMsgs2}
		ch.now = ch.now.Add(10 * time.Minute)
		if r8 := runCh(); !r8.Emitted[wantKey] {
			t.Fatalf("second overflow tick dropped %q", wantKey)
		}
		ch.source(func(s *config.AlertSource) {
			s.TargetRepo = "/repos/default"
		})
		prodFeed = AlertsFeed{Cursor: "cur-7"}
		ch.now = ch.now.Add(10 * time.Minute)
		r9 := runCh()
		if r9.Emitted[wantKey] {
			t.Fatalf("catch-all recovery tick still emitted %q", wantKey)
		}
	})
}

func TestAlertsMCPPollServerHostedTargetRepoOnly(t *testing.T) {
	store := &FakeAlertsStateStore{}
	cfg := config.Supervisor{Alerts: config.DefaultSupervisorAlerts()}
	cfg.Alerts.Enabled = true
	cfg.Alerts.Sources["discord-default-only"] = config.AlertSource{
		Enabled:         true,
		Provider:        "discord",
		Transport:       "mcp",
		Server:          "zaphon",
		ChannelPatterns: config.StringList{"alerts-*"},
		TargetRepo:      "tehomio/alpha",
	}

	flow := &AlertsFlow{StateStore: store}
	// Empty RepoRoot matches server-hosted hubsupervisor.Host ticks via tickStore.
	wakes, err := flow.Tick(context.Background(), Env{
		Config:     cfg,
		Now:        testNow,
		Trigger:    TriggerPeriodic,
		Guardrails: config.DefaultGuardrails(),
	})
	if err != nil {
		t.Fatalf("Tick() = %v", err)
	}
	if len(wakes) != 1 {
		t.Fatalf("wakes = %+v, want 1 alerts-mcp-poll wake", wakes)
	}

	def := wakes[0].Normalize(AlertsFlowName, testNow)
	if def.Kind != AlertsWakeMCPPoll || def.Repo != "tehomio/alpha" || def.Facts["target_repo"] != "tehomio/alpha" {
		t.Fatalf("discord-default-only wake = %+v, want alerts-mcp-poll with Repo and facts.target_repo = tehomio/alpha", def)
	}
	if _, ok := def.Facts["channel_repos"]; ok {
		t.Errorf("discord-default-only unexpectedly set channel_repos: %#v", def.Facts["channel_repos"])
	}
}

func webhookSource() config.AlertSource {
	return config.AlertSource{
		Enabled: true, Provider: "truenas", Transport: "http", TargetRepo: "/repos/app",
		ChannelPatterns: config.StringList{"alerts-*"},
	}
}

func TestAlertsWakesCarryCauseAndSeverityFacts(t *testing.T) {
	flow := &AlertsFlow{StateStore: &FakeAlertsStateStore{}}
	cfg := config.Supervisor{Alerts: config.DefaultSupervisorAlerts()}
	env := Env{Config: cfg, Now: testNow, Guardrails: config.DefaultGuardrails()}

	pool := alertMsg("tn-1", "alerts-truenas", "firing")
	pool.Title = "Pool leviathan state is DEGRADED: a disk (scsi2) failed"
	capacity := alertMsg("tn-2", "alerts-truenas", "firing")
	capacity.Title = "Pool tank usage above 90% of capacity"
	warn := alertMsg("tn-3", "alerts-truenas", "firing")
	warn.Severity, warn.Title = "warning", "Scrub took longer than usual"

	res, err := flow.IngestMessages(context.Background(), env, "truenas", "webhook:truenas", webhookSource(),
		[]AlertsFeedMessage{pool, capacity, warn})
	if err != nil || len(res.Wakes) != 3 {
		t.Fatalf("IngestMessages() = %+v, %v, want three wakes", res, err)
	}
	for _, w := range res.Wakes {
		key, _ := w.Facts[FactAlertKey].(string)
		if cause := Cause(w.Flow, w.Kind, w.Repo, w.Target, w.Facts); key == "" || cause != "alert:truenas|"+key {
			t.Errorf("%q: cause = %q, want alert:truenas|%s", w.Summary, cause, key)
		}
	}
	byTitle := map[string]WakeException{}
	for _, w := range res.Wakes {
		byTitle[w.Facts["title"].(string)] = w
	}
	for _, tc := range []struct {
		title   string
		sev     Severity
		atRisk  []string
		impacts bool
	}{
		{pool.Title, Sev1, []string{AtRiskData, AtRiskRedundancy}, true},
		{capacity.Title, Sev1, []string{AtRiskProduction}, false}, // critical but no integrity fault
		{warn.Title, Sev2, nil, false},
	} {
		w := byTitle[tc.title]
		sev, atRisk, impact := Classify(w.Flow, w.Kind, w.Severity, w.Facts)
		if sev != tc.sev || !slices.Equal(atRisk, tc.atRisk) || (impact != "") != tc.impacts {
			t.Errorf("%q: Classify = %s %v %q, want %s %v impact=%v", tc.title, sev, atRisk, impact, tc.sev, tc.atRisk, tc.impacts)
		}
	}
}

func TestAlertsResolvedMessageReportsCauseCleared(t *testing.T) {
	flow := &AlertsFlow{StateStore: &FakeAlertsStateStore{}}
	cfg := config.Supervisor{Alerts: config.DefaultSupervisorAlerts()}
	env := Env{Config: cfg, Now: testNow, Guardrails: config.DefaultGuardrails()}
	var outer []string
	env.Clear = func(c string) { outer = append(outer, c) }

	fire := alertMsg("r-1", "alerts-truenas", "firing")
	res, err := flow.IngestMessages(context.Background(), env, "truenas", "webhook:truenas", webhookSource(), []AlertsFeedMessage{fire})
	if err != nil || len(res.Wakes) != 1 || len(res.Cleared) != 0 {
		t.Fatalf("firing = %+v, %v, want one wake and nothing cleared", res, err)
	}
	cause, _ := res.Wakes[0].Facts[FactCause].(string)

	resolved := alertMsg("r-2", "alerts-truenas", "resolved")
	res, err = flow.IngestMessages(context.Background(), env, "truenas", "webhook:truenas", webhookSource(), []AlertsFeedMessage{resolved})
	if err != nil || !slices.Equal(res.Cleared, []string{cause}) || !slices.Equal(outer, []string{cause}) {
		t.Fatalf("resolved = %+v, %v (outer %v), want Cleared [%s]", res, err, outer, cause)
	}
}

// TestAlertsLateFiringIsNotClearedInTheRunThatRaisedIt: a warning delivered
// with a timestamp already past the quiet window still wakes, and the wake
// counts as activity so the same run does not clear it.
func TestAlertsLateFiringIsNotClearedInTheRunThatRaisedIt(t *testing.T) {
	flow := &AlertsFlow{StateStore: &FakeAlertsStateStore{}}
	cfg := config.Supervisor{Alerts: config.DefaultSupervisorAlerts()}
	cfg.Alerts.Enabled = true
	env := Env{Config: cfg, Now: testNow, Guardrails: config.DefaultGuardrails()}

	late := alertMsg("l-1", "alerts-truenas", "firing")
	late.Severity, late.Timestamp = "warning", testNow.Add(-7*time.Hour).Format(time.RFC3339)
	res, err := flow.IngestMessages(context.Background(), env, "truenas", "webhook:truenas", webhookSource(), []AlertsFeedMessage{late})
	if err != nil || len(res.Wakes) != 1 || len(res.Cleared) != 0 {
		t.Fatalf("IngestMessages() = %+v, %v, want one wake and nothing cleared", res, err)
	}
}

// TestAlertsQuietAlertWithoutSeverityIsNotCleared: an alert with no stored
// severity (legacy state, or a provider sending none) may be critical, so the
// quiet window never closes it.
func TestAlertsQuietAlertWithoutSeverityIsNotCleared(t *testing.T) {
	flow := &AlertsFlow{StateStore: &FakeAlertsStateStore{}}
	cfg := config.Supervisor{Alerts: config.DefaultSupervisorAlerts()}
	cfg.Alerts.Enabled = true
	cfg.Alerts.QuietClearMinutes = 60
	env := Env{Config: cfg, Now: testNow, Guardrails: config.DefaultGuardrails(), RepoRoot: "/repos/self"}

	bare := alertMsg("n-1", "alerts-truenas", "firing")
	bare.Severity = ""
	res, err := flow.IngestMessages(context.Background(), env, "truenas", "webhook:truenas", webhookSource(), []AlertsFeedMessage{bare})
	if err != nil || len(res.Wakes) != 1 {
		t.Fatalf("IngestMessages() = %+v, %v, want one wake", res, err)
	}
	var cleared []string
	e := env
	e.Now = testNow.Add(2 * time.Hour)
	e.Clear = func(c string) { cleared = append(cleared, c) }
	if _, err := flow.Tick(context.Background(), e); err != nil || len(cleared) != 0 {
		t.Fatalf("Tick past the quiet window = %v, cleared %v, want none", err, cleared)
	}
}

// TestAlertsQuietWebhookAlertClearsNonCriticalOnly covers webhook:* state in
// both the hub store and the local state file: Tick alone, with no unroutable
// channel, expires a quiet non-critical alert; a quiet critical one stays.
func TestAlertsQuietWebhookAlertClearsNonCriticalOnly(t *testing.T) {
	for _, mode := range []string{"store", "local"} {
		t.Run(mode, func(t *testing.T) {
			flow := &AlertsFlow{}
			if mode == "store" {
				flow.StateStore = &FakeAlertsStateStore{}
			} else {
				home, err := filepath.EvalSymlinks(t.TempDir())
				if err != nil {
					t.Fatal(err)
				}
				t.Setenv("HOME", home)
				if err := os.Chmod(home, 0o700); err != nil {
					t.Fatal(err)
				}
				flow.Home = home
			}
			cfg := config.Supervisor{Alerts: config.DefaultSupervisorAlerts()}
			cfg.Alerts.Enabled = true
			cfg.Alerts.QuietClearMinutes = 60
			env := Env{Config: cfg, Now: testNow, Guardrails: config.DefaultGuardrails(), RepoRoot: "/repos/self"}

			warn := alertMsg("q-1", "alerts-truenas", "firing")
			warn.Severity, warn.Title = "warning", "Scrub took longer than usual"
			crit := alertMsg("q-2", "alerts-truenas", "firing")
			res, err := flow.IngestMessages(context.Background(), env, "truenas", "webhook:truenas", webhookSource(), []AlertsFeedMessage{warn, crit})
			if err != nil || len(res.Wakes) != 2 {
				t.Fatalf("IngestMessages() = %+v, %v, want two wakes", res, err)
			}
			causeOf := map[string]string{}
			for _, w := range res.Wakes {
				causeOf[w.Facts["title"].(string)], _ = w.Facts[FactCause].(string)
			}

			tick := func(at time.Time) []string {
				var cleared []string
				e := env
				e.Now = at
				e.Clear = func(c string) { cleared = append(cleared, c) }
				if _, err := flow.Tick(context.Background(), e); err != nil {
					t.Fatalf("Tick(%s) = %v", at, err)
				}
				return cleared
			}
			if got := tick(testNow.Add(30 * time.Minute)); len(got) != 0 {
				t.Fatalf("inside the quiet window cleared %v, want none", got)
			}
			warnCause := causeOf[warn.Title]
			if got := tick(testNow.Add(2 * time.Hour)); !slices.Equal(got, []string{QuietCleared(warnCause)}) {
				t.Fatalf("past the quiet window cleared %v, want only the warning, marked quiet [%s]", got, QuietCleared(warnCause))
			}
			if got := tick(testNow.Add(3 * time.Hour)); len(got) != 0 {
				t.Fatalf("cleared %v again, want the cause reported once", got)
			}
		})
	}
}

// TestStorageAndBackupFaultsAreSev1WhateverTheirSeverityWord pins that a
// failing disk, an unhealthy pool or device, scrub errors and a stale, too
// old, missed, not run or failed backup are sev1 with redundancy and data at
// risk whatever severity word the alert carries (a warning, minor, p3, info,
// none, or one the hub does not know) and whatever capacity
// words come with it, on AlertsFlow and on the defects path (AlertSev1Wake),
// while a slow scrub or a capacity warning is not.
//
// @spec-ref: openspec/specs/lotan/supervisor-server-actions/defects-and-ops/spec.md#Severity-tiered supervisor escalations with self-closing causes and answer memory
// @spec-drift-reviewed: lotan-rshqo (owner-only decisions joining needs-you leave this storage/backup sev1 classification unchanged; new behavior pinned elsewhere)
func TestStorageAndBackupFaultsAreSev1WhateverTheirSeverityWord(t *testing.T) {
	flow := &AlertsFlow{StateStore: &FakeAlertsStateStore{}}
	env := Env{Config: config.Supervisor{Alerts: config.DefaultSupervisorAlerts()}, Now: testNow, Guardrails: config.DefaultGuardrails()}
	faults := map[string]string{ // title: body
		"ProxmoxSmartSectorErrors": "disk usage normal", "ProxmoxSmartMediaErrors": "", "ProxmoxSmartSelfTestFailed": "",
		"ProxmoxSMARTSelfTestFailed": "", "ProxmoxSmartWarning": "drive temperature threshold",
		"TruenasPoolUnhealthy": "", "TruenasScrubErrors": "(40 % done)", "TruenasCriticalAlerts": "1 critical alert active",
		"PbsBackupStale":   "Last backup of vm/101 is 30h old; datastore 81% full",
		"pbs_backup_stale": "", "PbsVerifyFailed": "quota ok",
		"SmartDeviceUnhealthy": "", "ZfsPoolUnhealthy": "pool tank 70% used", "BackupTooOld": "", "PbsBackupNotRun": "",
		"PbsBackupDidNotRun": "", "Nightly backup missed": "",
	}
	calm := []string{"Scrub took longer than usual", "PBS datastore usage above 90%", "API p99 latency high", "API error rate high"}
	var msgs []AlertsFeedMessage
	for _, word := range []string{"warning", "", "info", "none", "unusual", "p3", "minor"} {
		for i, title := range append(slices.Sorted(maps.Keys(faults)), calm...) {
			// The channel's name never makes a fault (N7 of the release review).
			m := alertMsg(fmt.Sprintf("%s-%d", word, i), "alerts-backup", "firing")
			m.Fingerprint, m.Severity, m.Title, m.Body = fmt.Sprintf("%s-%d", word, i), word, title, faults[title]
			msgs = append(msgs, m)
			_, fault := faults[title]
			if _, ok := AlertSev1Wake("grafana", m, "hub-1"); ok != fault {
				t.Errorf("%s (%q): AlertSev1Wake ok = %v, want a sev1 wake only for a fault", title, word, ok)
			}
			if gotSev := AlertIncidentSeverity(m); (gotSev == "sev1") != fault {
				t.Errorf("%s (%q): AlertIncidentSeverity = %q, want sev1=%v", title, word, gotSev, fault)
			}
		}
	}
	res, err := flow.IngestMessages(context.Background(), env, "grafana", "webhook:grafana", webhookSource(), msgs)
	if err != nil || len(res.Wakes) != len(msgs) {
		t.Fatalf("IngestMessages() = %d wakes, %v, want %d", len(res.Wakes), err, len(msgs))
	}
	for _, w := range res.Wakes {
		title, word := w.Facts["title"].(string), w.Facts["alert_severity"]
		sev, atRisk, impact := Classify(w.Flow, w.Kind, w.Severity, w.Facts)
		if _, fault := faults[title]; fault {
			if sev != Sev1 || !slices.Equal(atRisk, []string{AtRiskData, AtRiskRedundancy}) || impact == "" {
				t.Errorf("%s (%q): Classify = %s %v %q, want sev1 with data and redundancy at risk", title, word, sev, atRisk, impact)
			}
		} else if sev == Sev1 {
			t.Errorf("%s (%q): Classify = sev1, want no sev1 for a non-fault warning", title, word)
		}
	}
}

func TestAlertsResolvedReconcilesLinkedBead(t *testing.T) {
	t.Run("auto-closes auto-filed non-needs-human bead on resolved state", func(t *testing.T) {
		h := newAlertsHarness(t)
		msg := alertMsg("m1", "alerts-prod", "resolved")
		key := alertKey("prod", alertFingerprint("prod", msg, msg.ChannelName))
		h.beads.open["/repos/app"] = []AlertBead{{
			ID:     "app-auto",
			Title:  "PostgreSQL replication lag",
			Labels: []string{"alert", "source:prod", alertBeadLabelPrefix + key},
		}}
		h.feed = AlertsFeed{Cursor: "c1", Messages: []AlertsFeedMessage{msg}}
		if w := h.mustTick(); len(w) != 0 {
			t.Fatalf("auto-closed resolution woke the LLM: %+v", w)
		}
		if len(h.beads.comments) != 1 || !strings.Contains(h.beads.comments[0], "Resolved") {
			t.Fatalf("comments = %q, want resolution comment", h.beads.comments)
		}
		if len(h.beads.closed) != 1 || !strings.HasPrefix(h.beads.closed[0], "/repos/app|app-auto|") {
			t.Fatalf("closed = %q, want app-auto auto-closed", h.beads.closed)
		}
		if len(h.beads.open["/repos/app"]) != 0 {
			t.Fatalf("open beads = %+v, want empty", h.beads.open["/repos/app"])
		}
	})

	t.Run("needs-human bead stays open with resolution note and actionable recheck wake", func(t *testing.T) {
		h := newAlertsHarness(t)
		h.beads.open["/repos/app"] = []AlertBead{{
			ID:     "app-p0",
			Title:  "Pool leviathan DEGRADED: disk sdh SMART failed",
			Labels: []string{"alert", "source:prod", "needs-human"},
		}}
		resolved := AlertsFeedMessage{
			ID: "m-res", ChannelID: "id-storage", ChannelName: "alerts-storage",
			Timestamp: testNow.Format(time.RFC3339), Severity: "critical",
			State: "", // omitted state; [RESOLVED] prefix carries resolution
			Title: "[RESOLVED] Pool leviathan DEGRADED: disk sdh SMART failed",
			Body:  "pool leviathan is ONLINE",
		}
		h.feed = AlertsFeed{Cursor: "c2", Messages: []AlertsFeedMessage{resolved}}
		w := h.mustTick()
		if len(h.beads.closed) != 0 {
			t.Fatalf("needs-human bead was closed: %q", h.beads.closed)
		}
		if len(h.beads.comments) != 1 || !strings.Contains(h.beads.comments[0], "Resolved") {
			t.Fatalf("comments = %q, want resolution note on app-p0", h.beads.comments)
		}
		if len(w) != 1 || w[0].Kind != AlertsWakeResolvedRecheck || w[0].Severity != WakeActionable || w[0].Target != "app-p0" {
			t.Fatalf("wakes = %+v, want one actionable %s wake for app-p0", w, AlertsWakeResolvedRecheck)
		}
		if sev, _, _ := Classify(AlertsFlowName, w[0].Kind, w[0].Severity, w[0].Facts); sev == Sev1 {
			t.Fatalf("recheck wake classified as %s, want non-sev1 so it does not seed a new escalation", sev)
		}
	})

	t.Run("FIRING and RESOLVED title prefixes share fingerprint and clear cause", func(t *testing.T) {
		firing := AlertsFeedMessage{
			ID: "f-1", ChannelName: "alerts-truenas", Timestamp: testNow.Format(time.RFC3339),
			Severity: "critical", State: "firing", Title: "[FIRING:1] Disk sdh SMART failed",
		}
		key := alertKey("truenas", alertFingerprint("truenas", firing, firing.ChannelName))
		flow := &AlertsFlow{StateStore: &FakeAlertsStateStore{}, Beads: &fakeAlertBeads{open: map[string][]AlertBead{
			"hub-1": {{ID: "bd-1", Title: "Disk sdh SMART failed", Labels: []string{"alert", "source:truenas", alertBeadLabelPrefix + key}}},
		}}}
		cfg := config.Supervisor{Alerts: config.DefaultSupervisorAlerts()}
		env := Env{Config: cfg, Now: testNow, Guardrails: config.DefaultGuardrails()}
		src := webhookSource()
		src.TargetRepo = "hub-1"

		if _, err := flow.IngestMessages(context.Background(), env, "truenas", "webhook:truenas", src, []AlertsFeedMessage{firing}); err != nil {
			t.Fatalf("firing ingest: %v", err)
		}
		resolved := AlertsFeedMessage{
			ID: "r-1", ChannelName: "alerts-truenas", Timestamp: testNow.Add(time.Minute).Format(time.RFC3339),
			Severity: "critical", State: "", Title: "[RESOLVED] Disk sdh SMART failed",
		}
		res, err := flow.IngestMessages(context.Background(), env, "truenas", "webhook:truenas", src, []AlertsFeedMessage{resolved})
		if err != nil {
			t.Fatalf("resolved ingest: %v", err)
		}
		wantCause := AlertIncidentFingerprint("truenas", firing)
		if !slices.Equal(res.Cleared, []string{wantCause}) {
			t.Fatalf("Cleared = %v, want [%s]", res.Cleared, wantCause)
		}
		fb := flow.Beads.(*fakeAlertBeads)
		if len(fb.closed) != 1 || !strings.HasPrefix(fb.closed[0], "hub-1|bd-1|") {
			t.Fatalf("closed = %q, want bd-1 auto-closed", fb.closed)
		}
	})

	t.Run("exact alert-fp match beats unrelated substring mention and short stripped title does not match unrelated bead", func(t *testing.T) {
		for _, fp := range []string{"", "am-fp-diskfull"} {
			firing := AlertsFeedMessage{
				ID: "f-df", ChannelName: "alerts-truenas", Fingerprint: fp,
				Timestamp: testNow.Format(time.RFC3339), Severity: "critical",
				State: "firing", Title: "[FIRING:1] DiskFull",
			}
			resolved := AlertsFeedMessage{
				ID: "r-df", ChannelName: "alerts-truenas", Fingerprint: fp,
				Timestamp: testNow.Add(time.Minute).Format(time.RFC3339), Severity: "critical",
				State: "", Title: "[RESOLVED] DiskFull",
			}
			key := alertKey("truenas", alertFingerprint("truenas", firing, firing.ChannelName))
			other := AlertBead{
				ID:          "hub-other",
				Title:       "Pool tank usage above 90%",
				Description: "Linked: earlier DiskFull alerts on host2 were noise",
				Labels:      []string{"alert", "source:truenas", "alert-fp:aaaaaaaaaaaa"},
			}
			disk := AlertBead{
				ID:     "hub-disk",
				Title:  "DiskFull on pool",
				Labels: []string{"alert", "source:truenas", alertBeadLabelPrefix + key},
			}

			// Exact alert-fp:<key> bead later in open list must win over earlier unrelated description mention.
			fb := &fakeAlertBeads{open: map[string][]AlertBead{"hub-1": {other, disk}}}
			flow := &AlertsFlow{StateStore: &FakeAlertsStateStore{}, Beads: fb}
			env := Env{Config: config.Supervisor{Alerts: config.DefaultSupervisorAlerts()}, Now: testNow, Guardrails: config.DefaultGuardrails()}
			src := webhookSource()
			src.TargetRepo = "hub-1"

			if _, err := flow.IngestMessages(context.Background(), env, "truenas", "webhook:truenas", src, []AlertsFeedMessage{firing}); err != nil {
				t.Fatalf("fp=%q firing: %v", fp, err)
			}
			if _, err := flow.IngestMessages(context.Background(), env, "truenas", "webhook:truenas", src, []AlertsFeedMessage{resolved}); err != nil {
				t.Fatalf("fp=%q resolved: %v", fp, err)
			}
			if len(fb.closed) != 1 || !strings.HasPrefix(fb.closed[0], "hub-1|hub-disk|") {
				t.Fatalf("fp=%q closed = %q, want only hub-disk", fp, fb.closed)
			}

			// Without hub-disk (even if hub-other has no alert-fp label), stripped short title must not match unrelated description.
			otherNoFP := AlertBead{ID: "hub-other", Title: other.Title, Description: other.Description, Labels: []string{"alert", "source:truenas"}}
			if got := AlertBeadMatch([]AlertBead{otherNoFP}, "truenas", resolved); got != nil {
				t.Fatalf("fp=%q AlertBeadMatch = %+v, want nil for unrelated description mention", fp, got)
			}
		}
	})

	t.Run("non-leading RESOLVED is not resolved and human-filed source bead is never auto-closed", func(t *testing.T) {
		if AlertResolved(AlertsFeedMessage{State: "", Title: "Previous [RESOLVED] alert recurred on host2"}) {
			t.Fatalf("AlertResolved returned true for non-leading [RESOLVED] in title")
		}
		fb := &fakeAlertBeads{open: map[string][]AlertBead{
			"hub-1": {{
				ID:     "bd-human",
				Title:  "Track disk sdh replacement with vendor (ops)",
				Labels: []string{"source:truenas"},
			}},
		}}
		flow := &AlertsFlow{StateStore: &FakeAlertsStateStore{}, Beads: fb}
		env := Env{Config: config.Supervisor{Alerts: config.DefaultSupervisorAlerts()}, Now: testNow, Guardrails: config.DefaultGuardrails()}
		src := webhookSource()
		src.TargetRepo = "hub-1"

		resolved := AlertsFeedMessage{
			ID: "r-hum", ChannelName: "alerts-truenas", Timestamp: testNow.Format(time.RFC3339),
			Severity: "warning", State: "resolved", Title: "disk sdh",
		}
		if _, err := flow.IngestMessages(context.Background(), env, "truenas", "webhook:truenas", src, []AlertsFeedMessage{resolved}); err != nil {
			t.Fatalf("resolved ingest: %v", err)
		}
		if len(fb.closed) != 0 {
			t.Fatalf("human-filed bead was auto-closed: %q", fb.closed)
		}
		if len(fb.comments) != 1 || !strings.Contains(fb.comments[0], "Resolved") {
			t.Fatalf("comments = %q, want resolution note on bd-human", fb.comments)
		}
	})
}
