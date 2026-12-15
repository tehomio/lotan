package config

import (
	"errors"
	"io"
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

// TrackerIdentity is the tracker identity the committed .agents/scheduler.toml declares or, when
// it declares none, the machine-private home-local layer does.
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

// refuseUncommittedTrackerIdentity refuses any identity key an environment-named or explicit
// layer sets (the home-local layer is judged by admitHomeTrackerIdentity instead). md.IsDefined is
// spelling-independent: a [tracker] table, a dotted tracker.<key> and an inline table are all
// caught.
func refuseUncommittedTrackerIdentity(md toml.MetaData, path string) error {
	for _, key := range trackerIdentityKeyNames {
		if md.IsDefined("tracker", key) {
			return errs.Configf("%s: tracker.%s may only be set in the committed %s, or in the home-local layer when that declares no tracker identity",
				path, key, NeutralConfigRelPath)
		}
	}
	return nil
}

// set reports whether any identity key is set.
func (k trackerIdentityKeys) set() bool {
	return k.Shape != nil || k.ServerHost != nil || k.ServerPort != nil || k.ServerDatabase != nil
}

// layerTrackerIdentityKeys decodes the identity keys of one decoded layer's [tracker] table, in
// whatever spelling TOML allows. Only the exact top-level key "tracker" is read.
func layerTrackerIdentityKeys(md toml.MetaData, top map[string]toml.Primitive, path string) (trackerIdentityKeys, error) {
	var keys trackerIdentityKeys
	if raw, ok := top["tracker"]; ok {
		if err := md.PrimitiveDecode(raw, &keys); err != nil {
			return trackerIdentityKeys{}, decodeFailure(path, err)
		}
	}
	return keys, nil
}

// judgeHomeTrackerIdentity judges the identity keys the home-local layer (homePath) sets against
// the committed identity. The home keys are judged alone, as one complete identity: they never
// combine with committed keys. With no committed identity the home one is the identity; with a
// committed one the committed one wins and a home identity is accepted only when it names the
// very same identity, so a contradicting home-local override is refused. ok is false when the
// home layer sets no identity key.
func judgeHomeTrackerIdentity(home trackerIdentityKeys, committed TrackerIdentity, committedPresent bool, homePath string) (TrackerIdentity, bool, error) {
	if !home.set() {
		return TrackerIdentity{}, false, nil
	}
	id, _, err := resolveTrackerIdentity(home)
	if err != nil {
		return TrackerIdentity{}, false, errs.Configf("%s: %v", homePath, err)
	}
	if committedPresent && id != committed {
		return TrackerIdentity{}, false, errs.Configf("%s: the home-local tracker identity contradicts the one committed in %s, which wins; remove tracker.shape, tracker.server_host, tracker.server_port and tracker.server_database from the home-local layer",
			homePath, NeutralConfigRelPath)
	}
	return id, true, nil
}

// admitHomeTrackerIdentity is Load's judgement of the home-local layer's identity keys. committed
// is what the layers before it (only the committed policy) set; an invalid committed identity is
// refused here, so a home identity can never paper over it.
func admitHomeTrackerIdentity(committed trackerIdentityKeys, md toml.MetaData, top map[string]toml.Primitive, path string) error {
	home, err := layerTrackerIdentityKeys(md, top, path)
	if err != nil || !home.set() {
		return err
	}
	committedID, present, err := resolveTrackerIdentity(committed)
	if err != nil {
		return errs.Configf("the committed %s declares an invalid tracker identity: %v", NeutralConfigRelPath, err)
	}
	_, _, err = judgeHomeTrackerIdentity(home, committedID, present, path)
	return err
}

// ReadCommittedTracker returns the tracker identity the repository's committed
// policy (ResolvePolicyPath: .agents/lotan.toml, or the legacy .agents/scheduler.toml) declares, and false when it declares none (the file is missing or sets
// no identity key). It reads that one file and judges only its [tracker] table: no other layer,
// no environment variable, no other table. Keys are matched exactly, as Load matches them, so a
// case variant such as Shape is an error naming the key rather than being read as shape.
func ReadCommittedTracker(repoRoot string) (TrackerIdentity, bool, error) {
	rel, _, err := ResolvePolicyPath(repoRoot)
	if err != nil {
		return TrackerIdentity{}, false, err
	}
	path := filepath.Join(repoRoot, rel)
	data, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return TrackerIdentity{}, false, nil
	}
	if err != nil {
		return TrackerIdentity{}, false, errs.Configf("%s: %v", path, err)
	}
	keys, err := trackerIdentityKeysOf(data, path)
	if err != nil {
		return TrackerIdentity{}, false, err
	}
	id, ok, err := resolveTrackerIdentity(keys)
	if err != nil {
		return TrackerIdentity{}, false, errs.Configf("%s: %v", path, err)
	}
	return id, ok, nil
}

// ReadTrackerIdentity returns the repository's tracker identity: the committed one
// (ReadCommittedTracker) when .agents/scheduler.toml declares one, otherwise the one the
// machine-private home-local layer (~/.shachar/repos/<repo key>/config.toml, shared by every
// worktree of the repository) declares, and false when neither does. A home-local identity that
// contradicts a committed one is an error, as it is for Load. It reads only those two files and
// judges only their [tracker] tables: no environment-named or explicit layer, no environment
// variable, no other table.
//
// Under explicit stealth (a trusted local layer sets [repo] mode = "stealth")
// the committed file is never read: only the home-local identity counts.
func ReadTrackerIdentity(repoRoot string) (TrackerIdentity, bool, error) {
	layout, err := ResolveLayout(repoRoot)
	if err != nil {
		return TrackerIdentity{}, false, err
	}
	layers, err := layout.layers("")
	if err != nil {
		return TrackerIdentity{}, false, err
	}
	mode, err := localRepoMode(layout, layers)
	if err != nil {
		return TrackerIdentity{}, false, err
	}
	var committed TrackerIdentity
	present := false
	if mode != RepoModeStealth {
		if committed, present, err = ReadCommittedTracker(repoRoot); err != nil {
			return TrackerIdentity{}, false, err
		}
	}
	f, err := openHomeLayer(layout, false)
	if err != nil || f == nil {
		return committed, present, err
	}
	defer func() { _ = f.Close() }()
	path := layout.LocalConfigPath
	data, err := io.ReadAll(f)
	if err != nil {
		return TrackerIdentity{}, false, errs.Configf("%s: %v", path, err)
	}
	if err := refuseByteOrderMark(data, path); err != nil {
		return TrackerIdentity{}, false, err
	}
	keys, err := trackerIdentityKeysOf(data, path)
	if err != nil {
		return TrackerIdentity{}, false, err
	}
	home, ok, err := judgeHomeTrackerIdentity(keys, committed, present, path)
	if err != nil || !ok {
		return committed, present, err
	}
	return home, true, nil
}

// trackerIdentityKeysOf decodes one file's bytes and returns its [tracker] identity keys, refusing
// an unknown key in [tracker].
func trackerIdentityKeysOf(data []byte, path string) (trackerIdentityKeys, error) {
	// Decode through a map of primitives, as Load does, so only the exact top-level key
	// "tracker" is read and a case variant of the section name is ignored.
	var top map[string]toml.Primitive
	md, err := toml.Decode(string(data), &top)
	if err != nil {
		return trackerIdentityKeys{}, decodeFailure(path, err)
	}
	keys, err := layerTrackerIdentityKeys(md, top, path)
	if err != nil {
		return trackerIdentityKeys{}, err
	}
	for _, unknown := range unknownKeys(md, path, nil) {
		if unknown.section == "tracker" {
			return trackerIdentityKeys{}, errs.Configf("%s: unknown key %q", path, unknown.key)
		}
	}
	return keys, nil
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

// Identity returns the tracker identity Load resolved from the committed layer (or, when that
// declares none, the home-local layer); ok is false
// when it is ABSENT or invalid (Load refuses an invalid one, so a loaded Config is never
// invalid).
func (t Tracker) Identity() (TrackerIdentity, bool) {
	id, ok, err := resolveTrackerIdentity(t.identityKeys())
	if err != nil {
		return TrackerIdentity{}, false
	}
	return id, ok
}
