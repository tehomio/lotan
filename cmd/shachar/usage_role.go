package main

import (
	"path/filepath"

	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/usagewriter"
)

// The usage roles status reports.
const (
	usageRoleWriter   = "writer"
	usageRoleFollower = "follower"
)

// usageRoleReadRecord reads the usage-writer record of a private Shachar home;
// a package variable so a test can count the calls (API mode makes none).
var usageRoleReadRecord = usagewriter.ReadRecord

// usageRolePayload is the status JSON's usage_role object: the role this
// repository plays and the repository key the usage-writer record names, if any.
type usageRolePayload struct {
	Role       string `json:"role"`
	WriterRepo string `json:"writer_repo,omitempty"`
}

// usageRoleOf reads the usage role of the repository at repoRoot from the
// usage-writer record alone. It never takes the lease, opens the lock file,
// writes the record or creates the home, and never returns or prints an error
// or a path: an absent or invalid record is a follower with no writer record.
func usageRoleOf(repoRoot string) usageRolePayload {
	layout, err := config.ResolveLayout(repoRoot)
	if err != nil {
		return usageRolePayload{Role: usageRoleFollower}
	}
	key, err := usageRoleReadRecord(filepath.Dir(layout.UsageWriterPath))
	if err != nil || key == "" {
		return usageRolePayload{Role: usageRoleFollower}
	}
	if key == layout.RepoKey {
		return usageRolePayload{Role: usageRoleWriter, WriterRepo: key}
	}
	return usageRolePayload{Role: usageRoleFollower, WriterRepo: key}
}

// usageRoleLine is the one-line usage-role statement status prints.
func usageRoleLine(p usageRolePayload) string {
	switch {
	case p.Role == usageRoleWriter:
		return "usage: writer"
	case p.WriterRepo != "":
		return "usage: follower (writer repo " + p.WriterRepo + ")"
	default:
		return "usage: follower (no writer record)"
	}
}
