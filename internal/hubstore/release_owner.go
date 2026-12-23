package hubstore

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"
)

// Release owner hub_flow_state identity and JSON schema.
const (
	ReleaseOwnerFlowName = "release-owner"
	ReleaseOwnerSchema   = "lotan.release.owner/v1"
)

// ReleaseOwner is the JSON record stored in hub_flow_state under
// (ReleaseOwnerFlowName, hubRepoID) when an admin owns a repository's release.
// No record means the supervisor owns the release.
type ReleaseOwner struct {
	Schema       string    `json:"schema"`
	OwnerRole    string    `json:"ownerRole"`
	OwnerName    string    `json:"ownerName"`
	OwnerTokenID string    `json:"ownerTokenId,omitempty"`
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

	selectQ := `SELECT state_json FROM hub_flow_state WHERE flow_name = ? AND state_key = ?`
	if s.d.postgres {
		selectQ += ` FOR UPDATE`
	}
	var raw string
	err = tx.QueryRowContext(ctx, s.d.rebind(selectQ), ReleaseOwnerFlowName, u.HubRepoID).Scan(&raw)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		if u.ExpectedGeneration != nil && *u.ExpectedGeneration != 0 {
			return ReleaseOwner{}, ErrReleaseOwnerConflict
		}
		rec := ReleaseOwner{
			Schema:       ReleaseOwnerSchema,
			OwnerRole:    u.OwnerRole,
			OwnerName:    u.OwnerName,
			OwnerTokenID: u.OwnerTokenID,
			PRs:          normalizeOwnerPRs(u.PRs),
			Epics:        normalizeOwnerEpics(u.Epics),
			Note:         u.Note,
			TakenAt:      now,
			LastActiveAt: now,
			Generation:   1,
		}
		b, merr := json.Marshal(rec)
		if merr != nil {
			return ReleaseOwner{}, merr
		}
		_, ierr := tx.ExecContext(ctx, s.d.rebind(
			`INSERT INTO hub_flow_state (`+flowStateCols+`) VALUES (?, ?, 1, ?, ?)`),
			ReleaseOwnerFlowName, u.HubRepoID, string(b), formatTime(now))
		if ierr != nil {
			if s.d.isUnique(ierr) {
				return ReleaseOwner{}, ErrReleaseOwnerConflict
			}
			return ReleaseOwner{}, ierr
		}
		if cerr := tx.Commit(); cerr != nil {
			return ReleaseOwner{}, cerr
		}
		return rec, nil
	case err != nil:
		return ReleaseOwner{}, err
	}

	cur, derr := decodeReleaseOwner(u.HubRepoID, raw)
	var nextGen int64
	takenAt := now
	if derr != nil {
		if u.ExpectedGeneration != nil {
			return ReleaseOwner{}, derr
		}
		nextGen = 1
	} else {
		if u.ExpectedGeneration != nil && *u.ExpectedGeneration != cur.Generation {
			return ReleaseOwner{}, ErrReleaseOwnerConflict
		}
		nextGen = cur.Generation + 1
		if cur.OwnerRole == u.OwnerRole && cur.OwnerName == u.OwnerName && cur.OwnerTokenID == u.OwnerTokenID && !cur.TakenAt.IsZero() {
			takenAt = cur.TakenAt.UTC()
		}
	}
	rec := ReleaseOwner{
		Schema:       ReleaseOwnerSchema,
		OwnerRole:    u.OwnerRole,
		OwnerName:    u.OwnerName,
		OwnerTokenID: u.OwnerTokenID,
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
	res, uerr := tx.ExecContext(ctx, s.d.rebind(
		`UPDATE hub_flow_state SET state_json = ?, updated_at = ? WHERE flow_name = ? AND state_key = ? AND state_json = ?`),
		string(b), formatTime(now), ReleaseOwnerFlowName, u.HubRepoID, raw)
	if uerr != nil {
		return ReleaseOwner{}, uerr
	}
	if affected(res) == 0 {
		return ReleaseOwner{}, ErrReleaseOwnerConflict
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
	return s.DeleteFlowState(ctx, ReleaseOwnerFlowName, hubRepoID)
}
