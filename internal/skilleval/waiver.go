package skilleval

import (
	"bytes"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"time"
	"unicode"

	"github.com/tehomio/lotan/internal/evalcore"
)

const (
	waiversDir           = "waivers"
	maxWaiverBytes       = 64 << 10
	maxWaiverReasonBytes = 1000
	maxWaiverActorBytes  = 128
)

// Waiver is waivers/<trial>.json: a human operator's recorded waiver for one
// provider-refused trial, bound to the exact frozen case and record digest.
type Waiver struct {
	Schema        string `json:"schema"`
	Trial         string `json:"trial"`
	Case          string `json:"case"`
	CaseDigest    string `json:"case_digest"`
	RecordSHA256  string `json:"record_sha256"`
	Status        string `json:"status"`
	RefusalReason string `json:"refusal_reason,omitempty"`
	Reason        string `json:"reason"`
	Actor         string `json:"actor"`
	WaivedAt      string `json:"waived_at"`
}

// TrialWaiver is the waiver metadata surfaced on a scored TrialResult.
type TrialWaiver struct {
	Reason       string `json:"reason"`
	Actor        string `json:"actor"`
	WaivedAt     string `json:"waived_at"`
	RecordSHA256 string `json:"record_sha256"`
}

// WaiveOptions configures Waive and WaiveSuite.
type WaiveOptions struct {
	Trial  string
	Case   string
	Skill  string
	Reason string
	Actor  string
	Now    func() time.Time
}

// WaiveResult is the result of Waive or WaiveSuite (schema
// lotan.skill.eval.waive/v1).
type WaiveResult struct {
	Schema  string   `json:"schema"`
	Plan    string   `json:"plan"`
	Skill   string   `json:"skill,omitempty"`
	Waivers []Waiver `json:"waivers"`
}

// Text renders the waiver result for a terminal.
func (r WaiveResult) Text() string {
	var b strings.Builder
	if r.Skill != "" {
		fmt.Fprintf(&b, "waived %d provider-refused trial(s) in %s (%s)\n", len(r.Waivers), r.Skill, r.Plan)
	} else {
		fmt.Fprintf(&b, "waived %d provider-refused trial(s) in %s\n", len(r.Waivers), r.Plan)
	}
	for _, w := range r.Waivers {
		fmt.Fprintf(&b, "  %s (case %s) by %s at %s: %s\n", w.Trial, w.Case, w.Actor, w.WaivedAt, w.Reason)
	}
	return b.String()
}

// Waive records tamper-checked waivers under <planDir>/waivers/<trial>.json
// for one trial (--trial) or all provider-refused trials of one case (--case).
// It refuses (ErrRefused) invalid inputs, tampered plans/records/waivers,
// non-provider-refused trials, and duplicate waivers.
func Waive(planDir string, opts WaiveOptions) (WaiveResult, error) {
	if opts.Skill != "" {
		return WaiveResult{}, refusef("--skill is only valid for a suite plan")
	}
	reason, actor, err := validateWaiveOptions(opts)
	if err != nil {
		return WaiveResult{}, err
	}
	planDir, err = filepath.Abs(planDir)
	if err != nil {
		return WaiveResult{}, refusef("--plan: %v", err)
	}
	plan, err := loadPlan(planDir)
	if err != nil {
		return WaiveResult{}, err
	}
	manifest, err := readRunManifest(planDir, plan)
	if errors.Is(err, fs.ErrNotExist) {
		return WaiveResult{}, refusef("run manifest missing; run the plan before waiving")
	}
	if err != nil {
		return WaiveResult{}, err
	}
	existing, err := loadWaivers(planDir, plan)
	if err != nil {
		return WaiveResult{}, err
	}
	type target struct {
		trial  Trial
		rec    Record
		recSum string
	}
	var selected []target
	if opts.Trial != "" {
		var matched *Trial
		for i := range plan.Trials {
			if plan.Trials[i].ID == opts.Trial {
				matched = &plan.Trials[i]
				break
			}
		}
		if matched == nil {
			return WaiveResult{}, refusef("unknown trial %q", opts.Trial)
		}
		rec, recSum, err := readVerifiedRecord(planDir, plan, manifest, *matched)
		if err != nil {
			return WaiveResult{}, err
		}
		if rec.Status != StatusProviderRefused {
			return WaiveResult{}, refusef("trial %s has status %q; only %s trials may be waived", matched.ID, rec.Status, StatusProviderRefused)
		}
		selected = append(selected, target{trial: *matched, rec: rec, recSum: recSum})
	} else {
		if _, ok := plan.caseByID(opts.Case); !ok {
			return WaiveResult{}, refusef("unknown case %q", opts.Case)
		}
		for _, t := range plan.Trials {
			if t.Case != opts.Case {
				continue
			}
			rec, recSum, err := readVerifiedRecord(planDir, plan, manifest, t)
			if errors.Is(err, fs.ErrNotExist) {
				if manifest.Files["records/"+t.ID+".json"] != "" {
					return WaiveResult{}, refusef("record %s: missing from disk but present in run manifest", t.ID)
				}
				continue
			}
			if err != nil {
				return WaiveResult{}, err
			}
			if rec.Status == StatusProviderRefused {
				selected = append(selected, target{trial: t, rec: rec, recSum: recSum})
			}
		}
		if len(selected) == 0 {
			return WaiveResult{}, refusef("case %q has no %s trials to waive", opts.Case, StatusProviderRefused)
		}
	}
	for _, s := range selected {
		if _, ok := existing[s.trial.ID]; ok {
			return WaiveResult{}, refusef("trial %s is already waived", s.trial.ID)
		}
	}
	nowFn := opts.Now
	if nowFn == nil {
		nowFn = time.Now
	}
	waivedAt := nowFn().UTC().Format(time.RFC3339Nano)
	wdir := filepath.Join(planDir, waiversDir)
	if err := mkdirPrivate(wdir); err != nil && !errors.Is(err, fs.ErrExist) {
		return WaiveResult{}, fmt.Errorf("skill eval waive: %w", err)
	}
	written := make([]Waiver, 0, len(selected))
	for _, s := range selected {
		w := Waiver{
			Schema:        WaiverSchema,
			Trial:         s.trial.ID,
			Case:          s.trial.Case,
			CaseDigest:    plan.CaseDigests[s.trial.Case],
			RecordSHA256:  s.recSum,
			Status:        StatusProviderRefused,
			RefusalReason: s.rec.RefusalReason,
			Reason:        reason,
			Actor:         actor,
			WaivedAt:      waivedAt,
		}
		if err := writePrivateJSON(filepath.Join(wdir, s.trial.ID+".json"), w); err != nil {
			return WaiveResult{}, fmt.Errorf("skill eval waive: %w", err)
		}
		written = append(written, w)
	}
	return WaiveResult{Schema: WaiveSchema, Plan: planDir, Waivers: written}, nil
}

// WaiveSuite records tamper-checked waivers for a skill inside a suite plan.
// --case requires --skill; --trial locates the unique skill (or uses --skill).
// Reused suite skills are refused (waive in the producing suite instead).
func WaiveSuite(suiteDir string, opts WaiveOptions) (WaiveResult, error) {
	if _, _, err := validateWaiveOptions(opts); err != nil {
		return WaiveResult{}, err
	}
	if opts.Case != "" && opts.Skill == "" {
		return WaiveResult{}, refusef("--case requires --skill for a suite plan")
	}
	suiteDir, err := filepath.Abs(suiteDir)
	if err != nil {
		return WaiveResult{}, refusef("--plan: %v", err)
	}
	suite, err := loadSuite(suiteDir)
	if err != nil {
		return WaiveResult{}, err
	}
	run, err := readSuiteRun(suiteDir)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return WaiveResult{}, err
	}
	var entry *SuiteSkillEntry
	if opts.Skill != "" {
		for i := range suite.Skills {
			if suite.Skills[i].Name == opts.Skill {
				entry = &suite.Skills[i]
				break
			}
		}
		if entry == nil {
			return WaiveResult{}, refusef("unknown suite skill %q", opts.Skill)
		}
	} else {
		var matches []SuiteSkillEntry
		for _, e := range suite.Skills {
			plan, err := loadPlan(filepath.Join(suiteDir, filepath.FromSlash(e.Dir)))
			if err != nil {
				return WaiveResult{}, err
			}
			for _, t := range plan.Trials {
				if t.ID == opts.Trial {
					matches = append(matches, e)
					break
				}
			}
		}
		switch len(matches) {
		case 0:
			return WaiveResult{}, refusef("trial %q not found in suite", opts.Trial)
		case 1:
			entry = &matches[0]
		default:
			return WaiveResult{}, refusef("trial %q matches multiple suite skills; pass --skill", opts.Trial)
		}
	}
	if d, ok := run.decision(entry.Name); ok && d.Decision == DecisionReused {
		return WaiveResult{}, refusef("skill %s was reused from %s; waive in the source suite instead", entry.Name, d.SourceSuite)
	}
	childOpts := opts
	childOpts.Skill = ""
	res, err := Waive(filepath.Join(suiteDir, filepath.FromSlash(entry.Dir)), childOpts)
	if err != nil {
		return WaiveResult{}, err
	}
	res.Plan = suiteDir
	res.Skill = entry.Name
	return res, nil
}

func validateWaiveOptions(opts WaiveOptions) (reason, actor string, err error) {
	if (opts.Trial == "") == (opts.Case == "") {
		return "", "", refusef("pass exactly one of --trial or --case")
	}
	if hasControlChar(opts.Reason) {
		return "", "", refusef("--reason must not contain control characters")
	}
	reason = strings.TrimSpace(opts.Reason)
	if reason == "" {
		return "", "", refusef("--reason is required")
	}
	if len(reason) > maxWaiverReasonBytes {
		return "", "", refusef("--reason exceeds %d bytes", maxWaiverReasonBytes)
	}
	if hasControlChar(opts.Actor) {
		return "", "", refusef("--by actor must not contain control characters")
	}
	actor = strings.TrimSpace(opts.Actor)
	if actor == "" {
		return "", "", refusef("--by actor is required")
	}
	if len(actor) > maxWaiverActorBytes {
		return "", "", refusef("--by actor exceeds %d bytes", maxWaiverActorBytes)
	}
	return reason, actor, nil
}

func hasControlChar(s string) bool {
	return strings.IndexFunc(s, unicode.IsControl) >= 0
}

func readVerifiedRecord(planDir string, plan *Plan, manifest *RunManifest, t Trial) (Record, string, error) {
	rec, err := readRecord(planDir, t.ID)
	if errors.Is(err, fs.ErrNotExist) {
		return Record{}, "", fmt.Errorf("%w: record %s: %w", ErrRefused, t.ID, err)
	}
	if err != nil {
		return Record{}, "", refusef("record %s: %v", t.ID, err)
	}
	if rec.Trial != t.ID || rec.Case != t.Case || rec.CaseDigest != plan.CaseDigests[t.Case] {
		return Record{}, "", refusef("record %s does not match the frozen case %s", t.ID, t.Case)
	}
	recSum, err := verifyRecordAgainstManifest(planDir, manifest, t.ID)
	if err != nil {
		return Record{}, "", err
	}
	return rec, recSum, nil
}

// loadWaivers reads and validates every waiver file under <planDir>/waivers/.
// Returns an empty map when waivers/ is absent; refuses symlinks, non-regular
// files, unknown trials, or malformed/tampered waiver payloads.
func loadWaivers(planDir string, plan *Plan) (map[string]Waiver, error) {
	out := map[string]Waiver{}
	dir := filepath.Join(planDir, waiversDir)
	info, err := os.Lstat(dir)
	if errors.Is(err, fs.ErrNotExist) {
		return out, nil
	}
	if err != nil {
		return nil, refusef("waivers: %v", trimPathErr(err))
	}
	if info.Mode()&fs.ModeSymlink != 0 || !info.IsDir() {
		return nil, refusef("waivers: must be a directory")
	}
	trials := make(map[string]Trial, len(plan.Trials))
	for _, t := range plan.Trials {
		trials[t.ID] = t
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, refusef("waivers: %v", trimPathErr(err))
	}
	for _, e := range entries {
		name := e.Name()
		if !e.Type().IsRegular() {
			return nil, refusef("waivers/%s: must be a regular file", name)
		}
		id, ok := strings.CutSuffix(name, ".json")
		if !ok || !trialIDRE.MatchString(id) {
			return nil, refusef("waivers/%s: unexpected file", name)
		}
		t, ok := trials[id]
		if !ok {
			return nil, refusef("waiver %s: unknown trial", id)
		}
		var w Waiver
		if err := readJSON(filepath.Join(dir, name), maxWaiverBytes, &w); err != nil {
			return nil, refusef("waiver %s: %v", id, err)
		}
		if w.Schema != WaiverSchema {
			return nil, refusef("waiver %s: not a %s waiver", id, WaiverSchema)
		}
		if w.Trial != id || w.Case != t.Case || w.CaseDigest != plan.CaseDigests[t.Case] {
			return nil, refusef("waiver %s: does not match frozen trial/case", id)
		}
		if w.Status != StatusProviderRefused {
			return nil, refusef("waiver %s: status must be %s", id, StatusProviderRefused)
		}
		if w.RecordSHA256 == "" {
			return nil, refusef("waiver %s: missing record_sha256", id)
		}
		if strings.TrimSpace(w.Reason) == "" || len(w.Reason) > maxWaiverReasonBytes || hasControlChar(w.Reason) {
			return nil, refusef("waiver %s: invalid reason", id)
		}
		if strings.TrimSpace(w.Actor) == "" || len(w.Actor) > maxWaiverActorBytes || hasControlChar(w.Actor) {
			return nil, refusef("waiver %s: invalid actor", id)
		}
		if _, err := time.Parse(time.RFC3339Nano, w.WaivedAt); err != nil {
			return nil, refusef("waiver %s: invalid waived_at timestamp", id)
		}
		out[id] = w
	}
	return out, nil
}

// waiversDigest returns "" when <dir>/waivers/ is absent or empty, else a
// deterministic SHA-256 over sorted regular waiver filename and digest pairs.
func waiversDigest(dir string) (string, error) {
	wdir := filepath.Join(dir, waiversDir)
	info, err := os.Lstat(wdir)
	if errors.Is(err, fs.ErrNotExist) {
		return "", nil
	}
	if err != nil {
		return "", refusef("waivers: %v", trimPathErr(err))
	}
	if info.Mode()&fs.ModeSymlink != 0 || !info.IsDir() {
		return "", refusef("waivers: must be a directory")
	}
	entries, err := os.ReadDir(wdir)
	if err != nil {
		return "", refusef("waivers: %v", trimPathErr(err))
	}
	if len(entries) == 0 {
		return "", nil
	}
	var buf bytes.Buffer
	for _, e := range entries {
		if !e.Type().IsRegular() {
			return "", refusef("waivers/%s: must be a regular file", e.Name())
		}
		sum, err := fileDigest(filepath.Join(wdir, e.Name()), maxWaiverBytes)
		if err != nil {
			return "", err
		}
		buf.WriteString(e.Name())
		buf.WriteByte(0)
		buf.WriteString(sum)
		buf.WriteByte('\n')
	}
	return evalcore.DigestBytes(buf.Bytes()), nil
}
