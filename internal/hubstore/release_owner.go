package hubstore

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"slices"
	"strings"
	"time"
)

// Release owner hub_flow_state identity and JSON schema.
const (
	ReleaseOwnerFlowName = "release-owner"
	ReleaseOwnerSchema   = "lotan.release.owner/v1"

	// releaseOwnerGenerationFlowName holds, per hubRepoID, the highest
	// generation ever issued, so generations stay monotonic across
	// DeleteReleaseOwner and repair of a corrupted record.
	releaseOwnerGenerationFlowName = "release-owner-generation"
)

// ReleaseOwner is the JSON record stored in hub_flow_state under
// (ReleaseOwnerFlowName, hubRepoID) when an admin owns a repository's release.
// No record means the supervisor owns the release.
type ReleaseOwner struct {
	Schema       string `json:"schema"`
	OwnerRole    string `json:"ownerRole"`
	OwnerName    string `json:"ownerName"`
	OwnerTokenID string `json:"ownerTokenId,omitempty"`
	// OwnerSubject is the identity provider subject of an admin who took
	// ownership through an OIDC session; empty for every token admin.
	OwnerSubject string    `json:"ownerSubject,omitempty"`
	PRs          []int     `json:"prs"`
	Epics        []string  `json:"epics"`
	Note         string    `json:"note,omitempty"`
	TakenAt      time.Time `json:"takenAt"`
	LastActiveAt time.Time `json:"lastActiveAt"`
	Generation   int64     `json:"generation"`
}

// ReleaseOwnerUpdate is the input to SetReleaseOwner.
type ReleaseOwnerUpdate struct {
	HubRepoID          string
	OwnerRole          string
	OwnerName          string
	OwnerTokenID       string
	OwnerSubject       string
	PRs                []int
	Epics              []string
	Note               string
	ExpectedGeneration *int64
	Now                time.Time
}

func normalizeOwnerPRs(in []int) []int {
	if len(in) == 0 {
		return []int{}
	}
	out := slices.Clone(in)
	slices.Sort(out)
	return slices.Compact(out)
}

func normalizeOwnerEpics(in []string) []string {
	if len(in) == 0 {
		return []string{}
	}
	out := make([]string, 0, len(in))
	seen := make(map[string]bool, len(in))
	for _, e := range in {
		e = strings.TrimSpace(e)
		if e == "" || seen[e] {
			continue
		}
		seen[e] = true
		out = append(out, e)
	}
	return out
}

func decodeReleaseOwner(hubRepoID, raw string) (ReleaseOwner, error) {
	var rec ReleaseOwner
	if err := json.Unmarshal([]byte(raw), &rec); err != nil {
		return ReleaseOwner{}, fmt.Errorf("hubstore: unreadable release owner for %s: %w", hubRepoID, err)
	}
	if rec.Schema != ReleaseOwnerSchema {
		return ReleaseOwner{}, fmt.Errorf("hubstore: unreadable release owner for %s: unexpected schema %q", hubRepoID, rec.Schema)
	}
	if rec.OwnerRole == "" || rec.OwnerName == "" {
		return ReleaseOwner{}, fmt.Errorf("hubstore: unreadable release owner for %s: missing owner role or name", hubRepoID)
	}
	if rec.PRs == nil {
		rec.PRs = []int{}
	}
	if rec.Epics == nil {
		rec.Epics = []string{}
	}
	return rec, nil
}

// salvageOwnerGeneration reads a non-negative numeric "generation" leniently
// from a raw record that failed strict decoding; it returns 0 when none is
// readable.
func salvageOwnerGeneration(raw string) int64 {
	var m map[string]any
	if err := json.Unmarshal([]byte(raw), &m); err != nil {
		return 0
	}
	g, ok := m["generation"].(float64)
	if !ok || g < 1 || g > math.MaxInt64/2 {
		return 0
	}
	return int64(g)
}

// lockOwnerRecord reads the owner record row, locking it on Postgres. It is
// always the first lock taken; lockOwnerHigh follows.
func (s *sqlStore) lockOwnerRecord(ctx context.Context, tx *sql.Tx, hubRepoID string) (string, error) {
	q := `SELECT state_json FROM hub_flow_state WHERE flow_name = ? AND state_key = ?`
	if s.d.postgres {
		q += ` FOR UPDATE`
	}
	var raw string
	err := tx.QueryRowContext(ctx, s.d.rebind(q), ReleaseOwnerFlowName, hubRepoID).Scan(&raw)
	return raw, err
}

// lockOwnerHigh reads the highest generation issued for the repo, locking the
// row on Postgres. A missing or unreadable row counts as 0.
func (s *sqlStore) lockOwnerHigh(ctx context.Context, tx *sql.Tx, hubRepoID string) (int64, error) {
	q := `SELECT state_json FROM hub_flow_state WHERE flow_name = ? AND state_key = ?`
	if s.d.postgres {
		q += ` FOR UPDATE`
	}
	var raw string
	err := tx.QueryRowContext(ctx, s.d.rebind(q), releaseOwnerGenerationFlowName, hubRepoID).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	return salvageOwnerGeneration(raw), nil
}

func (s *sqlStore) storeOwnerHigh(ctx context.Context, tx *sql.Tx, hubRepoID string, gen int64, now time.Time) error {
	_, err := tx.ExecContext(ctx, s.d.rebind(
		`INSERT INTO hub_flow_state (`+flowStateCols+`) VALUES (?, ?, 1, ?, ?)
ON CONFLICT (flow_name, state_key) DO UPDATE SET
  state_json = excluded.state_json,
  updated_at = excluded.updated_at`),
		releaseOwnerGenerationFlowName, hubRepoID, fmt.Sprintf(`{"generation":%d}`, gen), formatTime(now))
	return err
}

func (s *sqlStore) GetReleaseOwner(ctx context.Context, hubRepoID string) (ReleaseOwner, error) {
	if hubRepoID == "" {
		return ReleaseOwner{}, errors.New("hubstore: hub_repo_id is required")
	}
	fs, err := s.GetFlowState(ctx, ReleaseOwnerFlowName, hubRepoID)
	if err != nil {
		return ReleaseOwner{}, err
	}
	return decodeReleaseOwner(hubRepoID, fs.StateJSON)
}

func (s *sqlStore) SetReleaseOwner(ctx context.Context, u ReleaseOwnerUpdate) (ReleaseOwner, error) {
	switch {
	case u.HubRepoID == "":
		return ReleaseOwner{}, errors.New("hubstore: hub_repo_id is required")
	case u.OwnerRole == "" || u.OwnerName == "":
		return ReleaseOwner{}, errors.New("hubstore: owner role and name are required")
	}
	now := u.Now.UTC()
	if now.IsZero() {
		now = time.Now().UTC()
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return ReleaseOwner{}, err
	}
	defer func() { _ = tx.Rollback() }()

	raw, err := s.lockOwnerRecord(ctx, tx, u.HubRepoID)
	missing := errors.Is(err, sql.ErrNoRows)
	if err != nil && !missing {
		return ReleaseOwner{}, err
	}
	high, err := s.lockOwnerHigh(ctx, tx, u.HubRepoID)
	if err != nil {
		return ReleaseOwner{}, err
	}

	var nextGen int64
	takenAt := now
	var cur ReleaseOwner
	switch {
	case missing:
		if u.ExpectedGeneration != nil && *u.ExpectedGeneration != 0 {
			return ReleaseOwner{}, ErrReleaseOwnerConflict
		}
		nextGen = high + 1
	default:
		var derr error
		cur, derr = decodeReleaseOwner(u.HubRepoID, raw)
		if derr != nil {
			if u.ExpectedGeneration != nil {
				return ReleaseOwner{}, derr
			}
			nextGen = max(high, salvageOwnerGeneration(raw)) + 1
			break
		}
		if u.ExpectedGeneration != nil && *u.ExpectedGeneration != cur.Generation {
			return ReleaseOwner{}, ErrReleaseOwnerConflict
		}
		nextGen = max(cur.Generation, high) + 1
		if cur.OwnerRole == u.OwnerRole && cur.OwnerName == u.OwnerName && cur.OwnerTokenID == u.OwnerTokenID &&
			cur.OwnerSubject == u.OwnerSubject && !cur.TakenAt.IsZero() {
			takenAt = cur.TakenAt.UTC()
		}
	}
	rec := ReleaseOwner{
		Schema:       ReleaseOwnerSchema,
		OwnerRole:    u.OwnerRole,
		OwnerName:    u.OwnerName,
		OwnerTokenID: u.OwnerTokenID,
		OwnerSubject: u.OwnerSubject,
		PRs:          normalizeOwnerPRs(u.PRs),
		Epics:        normalizeOwnerEpics(u.Epics),
		Note:         u.Note,
		TakenAt:      takenAt,
		LastActiveAt: now,
		Generation:   nextGen,
	}
	b, merr := json.Marshal(rec)
	if merr != nil {
		return ReleaseOwner{}, merr
	}
	if missing {
		_, ierr := tx.ExecContext(ctx, s.d.rebind(
			`INSERT INTO hub_flow_state (`+flowStateCols+`) VALUES (?, ?, 1, ?, ?)`),
			ReleaseOwnerFlowName, u.HubRepoID, string(b), formatTime(now))
		if ierr != nil {
			if s.d.isUnique(ierr) {
				return ReleaseOwner{}, ErrReleaseOwnerConflict
			}
			return ReleaseOwner{}, ierr
		}
	} else {
		res, uerr := tx.ExecContext(ctx, s.d.rebind(
			`UPDATE hub_flow_state SET state_json = ?, updated_at = ? WHERE flow_name = ? AND state_key = ? AND state_json = ?`),
			string(b), formatTime(now), ReleaseOwnerFlowName, u.HubRepoID, raw)
		if uerr != nil {
			return ReleaseOwner{}, uerr
		}
		if affected(res) == 0 {
			return ReleaseOwner{}, ErrReleaseOwnerConflict
		}
	}
	if err := s.storeOwnerHigh(ctx, tx, u.HubRepoID, nextGen, now); err != nil {
		if s.d.isUnique(err) {
			return ReleaseOwner{}, ErrReleaseOwnerConflict
		}
		return ReleaseOwner{}, err
	}
	if cerr := tx.Commit(); cerr != nil {
		return ReleaseOwner{}, cerr
	}
	return rec, nil
}

func (s *sqlStore) TouchReleaseOwner(ctx context.Context, hubRepoID string, now time.Time) error {
	if hubRepoID == "" {
		return errors.New("hubstore: hub_repo_id is required")
	}
	if now.IsZero() {
		now = time.Now().UTC()
	} else {
		now = now.UTC()
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()

	selectQ := `SELECT state_json FROM hub_flow_state WHERE flow_name = ? AND state_key = ?`
	if s.d.postgres {
		selectQ += ` FOR UPDATE`
	}
	var raw string
	err = tx.QueryRowContext(ctx, s.d.rebind(selectQ), ReleaseOwnerFlowName, hubRepoID).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	rec, err := decodeReleaseOwner(hubRepoID, raw)
	if err != nil {
		return err
	}
	rec.LastActiveAt = now
	b, err := json.Marshal(rec)
	if err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, s.d.rebind(
		`UPDATE hub_flow_state SET state_json = ?, updated_at = ? WHERE flow_name = ? AND state_key = ? AND state_json = ?`),
		string(b), formatTime(now), ReleaseOwnerFlowName, hubRepoID, raw)
	if err != nil {
		return err
	}
	return tx.Commit()
}

func (s *sqlStore) DeleteReleaseOwner(ctx context.Context, hubRepoID string) error {
	if hubRepoID == "" {
		return errors.New("hubstore: hub_repo_id is required")
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()

	raw, err := s.lockOwnerRecord(ctx, tx, hubRepoID)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	high, err := s.lockOwnerHigh(ctx, tx, hubRepoID)
	if err != nil {
		return err
	}
	gen := salvageOwnerGeneration(raw)
	if cur, derr := decodeReleaseOwner(hubRepoID, raw); derr == nil {
		gen = cur.Generation
	}
	if err := s.storeOwnerHigh(ctx, tx, hubRepoID, max(high, gen), time.Now().UTC()); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, s.d.rebind(
		`DELETE FROM hub_flow_state WHERE flow_name = ? AND state_key = ?`),
		ReleaseOwnerFlowName, hubRepoID); err != nil {
		return err
	}
	return tx.Commit()
}
