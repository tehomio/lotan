// Package evalbudget is the epic eval-budget ledger over the bead tracker.
//
// An epic carries a USD budget for paid skill evals as the metadata key
// eval_budget_usd. Spend is an append-only ledger of comments on that epic, so
// concurrent beads never overwrite each other and bd records who wrote every
// entry (Comment.Author); entries carry no actor of their own. A ledger
// comment is the text
//
//	lotan.skill.eval.spend/v1 {"kind":"hold","id":"…","bead":"…","suite":"…","usd":1.5}
//
// with kind hold, settle, approve or set-budget. Comments that do not match the
// prefix, are not valid JSON, or carry an unknown kind or an invalid amount are
// ignored, so human discussion on the epic is harmless.
//
// A run Holds its estimate before spending and Settles the actual cost after,
// even when it stops early. A hold with no settle (a crashed run) stays held
// and lowers Remaining until a person deals with it. Approve records a
// person's yes to spending beyond the budget.
//
// Scopes are a list so nested epics (and a later per-bead budget) can be
// represented: ResolveScopes returns the bead itself when it is an epic,
// followed by any ancestor epics walking Parent upward.
//
// The ledger is advisory accounting, not an access control: any writer of
// the epic's comments can append an entry.
package evalbudget

import (
	"bytes"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"math"
	"strconv"
	"strings"

	"github.com/tehomio/lotan/internal/beads"
	"github.com/tehomio/lotan/internal/errs"
)

const (
	// BudgetKey is the epic metadata key holding the budget in USD.
	BudgetKey = "eval_budget_usd"
	// Prefix starts every ledger comment.
	Prefix = "lotan.skill.eval.spend/v1 "

	// Ledger entry kinds.
	KindHold      = "hold"
	KindSettle    = "settle"
	KindApprove   = "approve"
	KindSetBudget = "set-budget"

	maxHops = 16
)

// Tracker is the slice of the bead tracker the ledger needs. *beads.CLI and
// *beads.Fake satisfy it.
type Tracker interface {
	Show(id string) (beads.Record, error)
	ListComments(id string) ([]beads.Comment, error)
	Comment(id, text string) error
	SetMetadataKey(id, key, value string) error
}

var _ Tracker = (*beads.CLI)(nil)

// Entry is one ledger entry. Author and At come from the bd comment, not from
// the entry JSON.
type Entry struct {
	Kind       string  `json:"kind"`
	ID         string  `json:"id"`
	Bead       string  `json:"bead,omitempty"`
	Suite      string  `json:"suite,omitempty"`
	USD        float64 `json:"usd"`
	QuestionID string  `json:"question_id,omitempty"`

	Author string `json:"-"`
	At     string `json:"-"`
}

// ScopeStatus is a scope's budget (the result of Status; Go cannot give a
// type and a function the same name) and the sums over its ledger.
type ScopeStatus struct {
	Scope     string
	BudgetUSD float64
	HasBudget bool
	SpentUSD  float64
	// HeldUSD sums holds that have no settle.
	HeldUSD     float64
	ApprovedUSD float64
	// RemainingUSD is BudgetUSD + ApprovedUSD - SpentUSD - HeldUSD. It is only
	// meaningful when HasBudget; without a budget it is 0.
	RemainingUSD float64
	Entries      []Entry
}

// ResolveScopes returns the scopes that budget beadID's eval spend: beadID
// itself if it is an epic, followed by any ancestor epics found walking Parent
// upward (at most 16 hops, cycle-safe, no duplicates). Once at least one epic
// scope is found, an unreadable ancestor ends the walk and returns the scopes
// collected so far; an unreadable bead before any epic is found returns the
// error. It returns nil when no epic is found.
func ResolveScopes(t Tracker, beadID string) ([]string, error) {
	seen := map[string]bool{beadID: true}
	rec, err := t.Show(beadID)
	if err != nil {
		return nil, err
	}
	if rec.ID != "" {
		seen[rec.ID] = true
	}
	var scopes []string
	if strings.EqualFold(strings.TrimSpace(rec.IssueType), "epic") {
		scopes = append(scopes, rec.ID)
	}
	for hop := 0; hop < maxHops; hop++ {
		parent := rec.Parent
		if parent == "" || seen[parent] {
			break
		}
		seen[parent] = true
		if rec, err = t.Show(parent); err != nil {
			if len(scopes) > 0 {
				return scopes, nil
			}
			return nil, err
		}
		if rec.ID != "" {
			seen[rec.ID] = true
		}
		if strings.EqualFold(strings.TrimSpace(rec.IssueType), "epic") {
			scopes = append(scopes, rec.ID)
		}
	}
	return scopes, nil
}

// SetBudget sets scope's budget and appends a set-budget entry. usd must be
// finite and >= 0.
func SetBudget(t Tracker, scope string, usd float64) error {
	if err := checkAmount(usd); err != nil {
		return err
	}
	if usd == 0 {
		usd = 0
	}
	if err := t.SetMetadataKey(scope, BudgetKey, strconv.FormatFloat(usd, 'f', -1, 64)); err != nil {
		return err
	}
	_, err := appendEntry(t, scope, Entry{Kind: KindSetBudget, USD: usd})
	return err
}

// Status reads scope's budget and sums its ledger. An unparseable, negative or
// non-finite budget is an error rather than "no budget", so a damaged value
// cannot silently switch enforcement off.
func Status(t Tracker, scope string) (ScopeStatus, error) {
	rec, err := t.Show(scope)
	if err != nil {
		return ScopeStatus{}, err
	}
	st := ScopeStatus{Scope: scope, Entries: []Entry{}}
	if st.BudgetUSD, st.HasBudget, err = budgetFrom(rec.Metadata); err != nil {
		return ScopeStatus{}, errs.Beadsf("%s: %v", scope, err)
	}
	comments, err := t.ListComments(scope)
	if err != nil {
		return ScopeStatus{}, err
	}
	settled := map[string]bool{}
	var holds []Entry
	for _, c := range comments {
		e, ok := parseEntry(c)
		if !ok {
			continue
		}
		st.Entries = append(st.Entries, e)
		switch e.Kind {
		case KindHold:
			holds = append(holds, e)
		case KindSettle:
			st.SpentUSD += e.USD
			settled[e.ID] = true
		case KindApprove:
			st.ApprovedUSD += e.USD
		}
	}
	for _, h := range holds {
		if !settled[h.ID] {
			st.HeldUSD += h.USD
		}
	}
	if st.HasBudget {
		st.RemainingUSD = st.BudgetUSD + st.ApprovedUSD - st.SpentUSD - st.HeldUSD
	}
	return st, nil
}

// Hold reserves usd (the run's estimate) on scope for bead's suite and returns
// the hold id to Settle later. usd must be finite and >= 0.
func Hold(t Tracker, scope, bead, suite string, usd float64) (string, error) {
	if err := checkAmount(usd); err != nil {
		return "", err
	}
	id, err := newID()
	if err != nil {
		return "", err
	}
	return appendEntry(t, scope, Entry{Kind: KindHold, ID: id, Bead: bead, Suite: suite, USD: usd})
}

// Settle records the actual cost of the run holdID reserved for, releasing the
// hold. A settle with an unknown holdID still counts as spend. actualUSD must
// be finite and >= 0.
func Settle(t Tracker, scope, holdID, bead, suite string, actualUSD float64) error {
	if holdID == "" {
		return errs.Beadsf("settle: empty hold id")
	}
	if err := checkAmount(actualUSD); err != nil {
		return err
	}
	_, err := appendEntry(t, scope, Entry{Kind: KindSettle, ID: holdID, Bead: bead, Suite: suite, USD: actualUSD})
	return err
}

// Approve records a person's approval of usd beyond the budget for bead's
// suite, answering questionID (the journal question, may be empty).
func Approve(t Tracker, scope, bead, suite string, usd float64, questionID string) error {
	if err := checkAmount(usd); err != nil {
		return err
	}
	id, err := newID()
	if err != nil {
		return err
	}
	_, err = appendEntry(t, scope, Entry{Kind: KindApprove, ID: id, Bead: bead, Suite: suite, USD: usd, QuestionID: questionID})
	return err
}

func checkAmount(usd float64) error {
	if math.IsNaN(usd) || math.IsInf(usd, 0) || usd < 0 {
		return errs.Beadsf("eval budget amount %v must be finite and >= 0", usd)
	}
	return nil
}

func newID() (string, error) {
	var b [8]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", errs.Beadsf("eval budget id: %v", err)
	}
	return hex.EncodeToString(b[:]), nil
}

// appendEntry writes e as a ledger comment on scope and returns its id.
func appendEntry(t Tracker, scope string, e Entry) (string, error) {
	if e.USD == 0 {
		e.USD = 0
	}
	if e.Kind == KindSetBudget && e.ID == "" {
		id, err := newID()
		if err != nil {
			return "", err
		}
		e.ID = id
	}
	body, err := json.Marshal(e)
	if err != nil {
		return "", errs.Beadsf("eval budget entry: %v", err)
	}
	if err := t.Comment(scope, Prefix+string(body)); err != nil {
		return "", err
	}
	return e.ID, nil
}

// parseEntry decodes a ledger comment. ok is false for anything that is not a
// well-formed entry of a known kind with a finite non-negative amount and an id.
func parseEntry(c beads.Comment) (Entry, bool) {
	text := strings.TrimSpace(c.Text)
	if !strings.HasPrefix(text, Prefix) {
		return Entry{}, false
	}
	var e Entry
	if err := json.Unmarshal([]byte(text[len(Prefix):]), &e); err != nil {
		return Entry{}, false
	}
	switch e.Kind {
	case KindHold, KindSettle, KindApprove, KindSetBudget:
	default:
		return Entry{}, false
	}
	if e.ID == "" || checkAmount(e.USD) != nil {
		return Entry{}, false
	}
	e.Author, e.At = c.Author, c.CreatedAt
	return e, true
}

// budgetFrom reads eval_budget_usd from a metadata object. bd may hand the
// value back as a JSON string or as a number, depending on how it was set; both
// are accepted. Absent, null or empty means no budget.
func budgetFrom(meta json.RawMessage) (usd float64, has bool, err error) {
	if len(strings.TrimSpace(string(meta))) == 0 {
		return 0, false, nil
	}
	var obj map[string]json.RawMessage
	if err := json.Unmarshal(meta, &obj); err != nil {
		return 0, false, nil // not an object: no key to read
	}
	raw, ok := obj[BudgetKey]
	if !ok {
		return 0, false, nil
	}
	raw = bytes.TrimSpace(raw)
	if len(raw) == 0 || bytes.Equal(raw, []byte("null")) {
		return 0, false, nil
	}
	if raw[0] == '"' {
		var text string
		if err := json.Unmarshal(raw, &text); err != nil {
			return 0, false, fmt.Errorf("invalid %s: %v", BudgetKey, err)
		}
		text = strings.TrimSpace(text)
		if text == "" {
			return 0, false, nil
		}
		usd, perr := strconv.ParseFloat(text, 64)
		if perr != nil || checkAmount(usd) != nil {
			return 0, false, fmt.Errorf("invalid %s %q: want a finite decimal >= 0", BudgetKey, text)
		}
		return usd, true, nil
	}
	var num float64
	if err := json.Unmarshal(raw, &num); err != nil || checkAmount(num) != nil {
		return 0, false, fmt.Errorf("invalid %s %s: want a finite decimal >= 0", BudgetKey, string(raw))
	}
	return num, true, nil
}
