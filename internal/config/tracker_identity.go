package config

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"

	"github.com/BurntSushi/toml"

	"github.com/tehomio/lotan/internal/errs"
)

const (
	// TrackerShapeLocal is the [tracker] shape that keeps tracker state in the repository's
	// own embedded database.
	TrackerShapeLocal = "local"
	// TrackerShapeServer is the [tracker] shape that keeps tracker state in a database server
	// named by server_host, server_port and server_database.
	TrackerShapeServer = "server"
)

// TrackerIdentity is the tracker identity the committed .agents/scheduler.toml declares.
type TrackerIdentity struct {
	// Shape is TrackerShapeLocal or TrackerShapeServer.
	Shape string
	// ServerHost, ServerPort and ServerDatabase are set only when Shape is TrackerShapeServer.
	ServerHost     string
	ServerPort     int
	ServerDatabase string
}

// trackerIdentityKeys is the four identity keys as one layer sets them; nil = not set.
type trackerIdentityKeys struct {
	Shape          *string `toml:"shape"`
	ServerHost     *string `toml:"server_host"`
	ServerPort     *int64  `toml:"server_port"`
	ServerDatabase *string `toml:"server_database"`
}

// trackerIdentityKeyNames is every identity key, in the order refusals check them.
var trackerIdentityKeyNames = []string{"shape", "server_host", "server_port", "server_database"}

// resolveTrackerIdentity judges the four identity keys as one grammar and returns the identity
// they name; ok is false when every key is unset (ABSENT, which is never an error). The checks
// run in a fixed order and the first failure wins. Messages carry no path; callers add it.
func resolveTrackerIdentity(keys trackerIdentityKeys) (TrackerIdentity, bool, error) {
	if keys.Shape == nil && keys.ServerHost == nil && keys.ServerPort == nil && keys.ServerDatabase == nil {
		return TrackerIdentity{}, false, nil
	}
	if keys.Shape == nil {
		return TrackerIdentity{}, false, errs.Configf("tracker.%s is set but tracker.shape is not", firstServerKey(keys))
	}
	switch *keys.Shape {
	case TrackerShapeLocal:
		if key := firstServerKey(keys); key != "" {
			return TrackerIdentity{}, false, errs.Configf("tracker.%s may not be set when tracker.shape is %q", key, TrackerShapeLocal)
		}
		return TrackerIdentity{Shape: TrackerShapeLocal}, true, nil
	case TrackerShapeServer:
		return resolveServerIdentity(keys)
	default:
		return TrackerIdentity{}, false, errs.Configf("tracker.shape must be %q or %q, got %q", TrackerShapeLocal, TrackerShapeServer, *keys.Shape)
	}
}

// firstServerKey names the first set key of server_host, server_port and server_database, or ""
// when none is set.
func firstServerKey(keys trackerIdentityKeys) string {
	switch {
	case keys.ServerHost != nil:
		return "server_host"
	case keys.ServerPort != nil:
		return "server_port"
	case keys.ServerDatabase != nil:
		return "server_database"
	}
	return ""
}

// resolveServerIdentity is the shape = "server" arm of resolveTrackerIdentity.
func resolveServerIdentity(keys trackerIdentityKeys) (TrackerIdentity, bool, error) {
	needs := func(key string) error {
		return errs.Configf("tracker.shape %q needs tracker.%s", TrackerShapeServer, key)
	}
	switch {
	case keys.ServerHost == nil:
		return TrackerIdentity{}, false, needs("server_host")
	case keys.ServerPort == nil:
		return TrackerIdentity{}, false, needs("server_port")
	case keys.ServerDatabase == nil:
		return TrackerIdentity{}, false, needs("server_database")
	}
	if *keys.ServerHost == "" {
		return TrackerIdentity{}, false, errs.Configf("tracker.server_host must be a non-empty string")
	}
	if port := *keys.ServerPort; port < 1 || port > 65535 {
		return TrackerIdentity{}, false, errs.Configf("tracker.server_port must be an integer from 1 to 65535, got %d", port)
	}
	if *keys.ServerDatabase == "" {
		return TrackerIdentity{}, false, errs.Configf("tracker.server_database must be a non-empty string")
	}
	return TrackerIdentity{
		Shape:          TrackerShapeServer,
		ServerHost:     *keys.ServerHost,
		ServerPort:     int(*keys.ServerPort),
		ServerDatabase: *keys.ServerDatabase,
	}, true, nil
}

// refuseUncommittedTrackerIdentity refuses any identity key a layer other than the committed
// policy file sets. md.IsDefined is spelling-independent: a [tracker] table, a dotted
// tracker.<key> and an inline table are all caught.
func refuseUncommittedTrackerIdentity(md toml.MetaData, path string) error {
	for _, key := range trackerIdentityKeyNames {
		if md.IsDefined("tracker", key) {
			return errs.Configf("%s: tracker.%s may only be set in the committed %s", path, key, NeutralConfigRelPath)
		}
	}
	return nil
}

// ReadCommittedTracker returns the tracker identity the repository's committed
// .agents/scheduler.toml declares, and false when it declares none (the file is missing or sets
// no identity key). It reads that one file and judges only its [tracker] table: no other layer,
// no environment variable, no other table. Keys are matched exactly, as Load matches them, so a
// case variant such as Shape is an error naming the key rather than being read as shape.
func ReadCommittedTracker(repoRoot string) (TrackerIdentity, bool, error) {
	path := filepath.Join(repoRoot, NeutralConfigRelPath)
	data, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return TrackerIdentity{}, false, nil
	}
	if err != nil {
		return TrackerIdentity{}, false, errs.Configf("%s: %v", path, err)
	}
	// Decode through a map of primitives, as Load does, so only the exact top-level key
	// "tracker" is read and a case variant of the section name is ignored.
	var top map[string]toml.Primitive
	md, err := toml.Decode(string(data), &top)
	if err != nil {
		return TrackerIdentity{}, false, decodeFailure(path, err)
	}
	var keys trackerIdentityKeys
	if raw, ok := top["tracker"]; ok {
		if err := md.PrimitiveDecode(raw, &keys); err != nil {
			return TrackerIdentity{}, false, decodeFailure(path, err)
		}
	}
	for _, unknown := range unknownKeys(md, path, nil) {
		if unknown.section == "tracker" {
			return TrackerIdentity{}, false, errs.Configf("%s: unknown key %q", path, unknown.key)
		}
	}
	id, ok, err := resolveTrackerIdentity(keys)
	if err != nil {
		return TrackerIdentity{}, false, errs.Configf("%s: %v", path, err)
	}
	return id, ok, nil
}

// identityKeys copies the four identity pointer fields.
func (t Tracker) identityKeys() trackerIdentityKeys {
	return trackerIdentityKeys{
		Shape:          t.Shape,
		ServerHost:     t.ServerHost,
		ServerPort:     t.ServerPort,
		ServerDatabase: t.ServerDatabase,
	}
}

// Identity returns the tracker identity Load resolved from the committed layer; ok is false
// when it is ABSENT or invalid (Load refuses an invalid one, so a loaded Config is never
// invalid).
func (t Tracker) Identity() (TrackerIdentity, bool) {
	id, ok, err := resolveTrackerIdentity(t.identityKeys())
	if err != nil {
		return TrackerIdentity{}, false
	}
	return id, ok
}
