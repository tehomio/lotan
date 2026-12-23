package config

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"github.com/BurntSushi/toml"

	"github.com/tehomio/lotan/internal/errs"
)

const (
	// TrackerShapeLocal is the [tracker] shape that keeps tracker state in the repository's
	// own embedded database. It is the built-in default.
	TrackerShapeLocal = "local"
	// TrackerShapeServer is the [tracker] shape that keeps tracker state in a database server
	// named by server_host and server_port, holding the database bd's .beads/metadata.json
	// names (dolt_database).
	TrackerShapeServer = "server"

	// TrackerMetadataRelPath is bd's metadata file, relative to a tracker directory. Its
	// dolt_database names the server-shape database; lotan only ever reads it.
	TrackerMetadataRelPath = ".beads/metadata.json"
	// UserTrackerConfigHint is how messages name the user layer that sets the tracker shape,
	// host and port (per repository: ~/.lotan/overlay/repos/<owner>/<repo>/config.toml).
	UserTrackerConfigHint = "~/.lotan/overlay/config.toml"

	// EnvTrackerIdentity is the tracker shape, host and port the worker launcher resolved from
	// the user layers, projected into the agent pane because a sandbox masks ~/.lotan (and so
	// every user layer, which may hold [worker.env] secrets and is never exposed). Its value is
	// the JSON object TrackerIdentityEnvValue renders: {"shape":"local"} or
	// {"shape":"server","server_host":"<host>","server_port":<port>}, nothing else. It is part
	// of the wire contract with agent panes; see launcherTrackerIdentity for when it is honoured.
	EnvTrackerIdentity = "LOTAN_TRACKER_IDENTITY"

	// envWorkerRun and envWorkerRepo are worker.EnvRun and worker.EnvRepo, the base keys the
	// worker launcher always exports to its pane (literals: config cannot import worker).
	envWorkerRun  = "LOTAN_RUN"
	envWorkerRepo = "LOTAN_REPO"
)

// TrackerIdentity is a repository's tracker identity: the shape, host and port the user
// configuration layers set and, for the server shape, the database bd's .beads/metadata.json
// names.
type TrackerIdentity struct {
	// Shape is TrackerShapeLocal or TrackerShapeServer.
	Shape string
	// ServerHost and ServerPort are set only when Shape is TrackerShapeServer.
	ServerHost string
	ServerPort int
	// ServerDatabase is dolt_database from .beads/metadata.json. Only ReadTrackerIdentity
	// fills it (server shape); the loaded-config view (Tracker.Identity) leaves it empty.
	ServerDatabase string
}

// trackerIdentityKeys is the identity keys as the user layers set them; nil = not set.
// The json tags are the EnvTrackerIdentity wire form.
type trackerIdentityKeys struct {
	Shape      *string `toml:"shape" json:"shape"`
	ServerHost *string `toml:"server_host" json:"server_host,omitempty"`
	ServerPort *int64  `toml:"server_port" json:"server_port,omitempty"`
}

// trackerIdentityKeyNames are the identity keys only a user layer may set, in warning order.
var trackerIdentityKeyNames = []string{"shape", "server_host", "server_port"}

// retiredTrackerDatabaseKey is the retired [tracker] key: the database comes from
// .beads/metadata.json, so every layer that sets it is warned about and ignored.
const retiredTrackerDatabaseKey = "server_database"

// overlay copies every key other sets over k: the last setter per key wins.
func (k *trackerIdentityKeys) overlay(other trackerIdentityKeys) {
	if other.Shape != nil {
		k.Shape = other.Shape
	}
	if other.ServerHost != nil {
		k.ServerHost = other.ServerHost
	}
	if other.ServerPort != nil {
		k.ServerPort = other.ServerPort
	}
}

// resolveTrackerIdentity judges the merged identity keys: an unset shape is the built-in
// TrackerShapeLocal, a local shape ignores any server_host or server_port (a per-repository
// shape = "local" opts out of a user-wide server default), and the server shape needs a
// non-empty server_host and a server_port from 1 to 65535. The database is not judged here.
// Messages carry no path; callers add it.
func resolveTrackerIdentity(keys trackerIdentityKeys) (TrackerIdentity, error) {
	shape := TrackerShapeLocal
	if keys.Shape != nil {
		shape = *keys.Shape
	}
	switch shape {
	case TrackerShapeLocal:
		return TrackerIdentity{Shape: TrackerShapeLocal}, nil
	case TrackerShapeServer:
	default:
		return TrackerIdentity{}, errs.Configf("tracker.shape must be %q or %q, got %q", TrackerShapeLocal, TrackerShapeServer, shape)
	}
	switch {
	case keys.ServerHost == nil:
		return TrackerIdentity{}, errs.Configf("tracker.shape %q needs tracker.server_host", TrackerShapeServer)
	case keys.ServerPort == nil:
		return TrackerIdentity{}, errs.Configf("tracker.shape %q needs tracker.server_port", TrackerShapeServer)
	case *keys.ServerHost == "":
		return TrackerIdentity{}, errs.Configf("tracker.server_host must be a non-empty string")
	}
	if port := *keys.ServerPort; port < 1 || port > 65535 {
		return TrackerIdentity{}, errs.Configf("tracker.server_port must be an integer from 1 to 65535, got %d", port)
	}
	return TrackerIdentity{Shape: TrackerShapeServer, ServerHost: *keys.ServerHost, ServerPort: int(*keys.ServerPort)}, nil
}

// isTrackerIdentityLayer reports whether a layer may set the tracker shape, host and port:
// only the four user layers (never the committed policy, an alias of it, $LOTAN_CONFIG or
// --config), so Load's view and ReadTrackerIdentity read the same layers.
func isTrackerIdentityLayer(kind layerKind, committed bool) bool {
	return (kind == layerUserGlobal || kind == layerHome) && !committed
}

// warnRetiredTrackerKeys writes one warning line when the layer at path sets a retired
// [tracker] key, naming the keys and never their values, and returns them, dotted, as
// consumed so the allowlist and unknown-key refusals skip them. server_database is retired in
// every layer; shape, server_host and server_port are retired outside the user layers
// (identityLayer false). The caller keeps their values out of the configuration.
func warnRetiredTrackerKeys(md toml.MetaData, path string, identityLayer bool) map[string]bool {
	consumed := map[string]bool{}
	var keys []string
	if !identityLayer {
		for _, key := range trackerIdentityKeyNames {
			if md.IsDefined("tracker", key) {
				keys = append(keys, "tracker."+key)
			}
		}
	}
	if md.IsDefined("tracker", retiredTrackerDatabaseKey) {
		keys = append(keys, "tracker."+retiredTrackerDatabaseKey)
	}
	if len(keys) == 0 {
		return consumed
	}
	for _, key := range keys {
		consumed[key] = true
	}
	// Diagnostics are best-effort; the load outcome is reported separately.
	_, _ = fmt.Fprintf(retiredKeyWarnings,
		"%s: warning: %s: %s retired here and ignored (the tracker shape, server_host and server_port are read only from the user layers, such as %s or ~/.lotan/overlay/repos/<owner>/<repo>/config.toml; the database is dolt_database in %s); remove them\n",
		Program, path, joinKeys(keys), UserTrackerConfigHint, TrackerMetadataRelPath)
	return consumed
}

// joinKeys is "a is", "a and b are", "a, b and c are".
func joinKeys(keys []string) string {
	if len(keys) == 1 {
		return keys[0] + " is"
	}
	return strings.Join(keys[:len(keys)-1], ", ") + " and " + keys[len(keys)-1] + " are"
}

// ReadTrackerIdentity returns the tracker identity of the repository at repoRoot.
//
//   - The shape, server_host and server_port come from the four user configuration layers
//     (<UserLayerDir>/config.toml, ~/.lotan/config.toml, <RepoLayerDir>/config.toml and the
//     machine-local <RepoDir>/config.toml), the last setter per key winning. An unset shape is
//     TrackerShapeLocal. The committed policy, $LOTAN_CONFIG and --config never contribute
//     [tracker] keys.
//   - Inside a worker pane the launcher's EnvTrackerIdentity replaces those layers, which the
//     sandbox masks; it is honoured only as launcherTrackerIdentity describes.
//   - The tracker directory is TrackerDir's. One under ~/.lotan (the externalized tracker
//     `lotan init` created) is always local.
//   - The server shape's database is dolt_database in <tracker dir>/.beads/metadata.json, else
//     in the primary checkout's (the parent of the Git common directory). Without either file,
//     or without the key, the identity is invalid and the error names the file.
//
// It judges only the [tracker] tables of those layers and starts no process other than the Git
// probe that resolves the repository's home layout.
func ReadTrackerIdentity(repoRoot string) (TrackerIdentity, error) {
	layout, err := ResolveLayout(repoRoot)
	if err != nil {
		return TrackerIdentity{}, err
	}
	keys, fromLauncher, err := launcherTrackerIdentity(layout)
	if err != nil {
		return TrackerIdentity{}, err
	}
	var layers []configLayer
	shapeFrom := EnvTrackerIdentity
	if !fromLauncher {
		// Outside a worker pane, read the user layers. Inside one the launcher already
		// did, and the sandbox may deny them here, so none is opened.
		shapeFrom = ""
		if layers, err = layout.layers(""); err != nil {
			return TrackerIdentity{}, err
		}
	}
	for _, layer := range layers {
		if !isTrackerIdentityLayer(layer.kind, false) {
			continue
		}
		read, ok, err := readLayerWith(layout, layer, false, false)
		if err != nil {
			return TrackerIdentity{}, err
		}
		if !ok {
			continue
		}
		if err := refuseByteOrderMark(read.data, layer.path); err != nil {
			return TrackerIdentity{}, err
		}
		layerKeys, err := trackerIdentityKeysOf(read.data, layer.path)
		if err != nil {
			return TrackerIdentity{}, err
		}
		if layerKeys.Shape != nil || layerKeys.ServerHost != nil || layerKeys.ServerPort != nil {
			shapeFrom = layer.path
		}
		keys.overlay(layerKeys)
	}
	trackerDir := TrackerDir(layout)
	if pathWithin(trackerDir, layout.PrivateRoot) {
		return TrackerIdentity{Shape: TrackerShapeLocal}, nil
	}
	id, err := resolveTrackerIdentity(keys)
	if err != nil {
		return TrackerIdentity{}, errs.Configf("%s: %v", shapeFrom, err)
	}
	if id.Shape != TrackerShapeServer {
		return id, nil
	}
	candidates := []string{filepath.Join(trackerDir, TrackerMetadataRelPath)}
	if layout.GitCommonDir != "" {
		if primary := filepath.Join(filepath.Dir(layout.GitCommonDir), TrackerMetadataRelPath); primary != candidates[0] {
			candidates = append(candidates, primary)
		}
	}
	if id.ServerDatabase, err = readTrackerDatabase(candidates); err != nil {
		return TrackerIdentity{}, err
	}
	return id, nil
}

// TrackerIdentityEnvValue renders id's shape, host and port as the EnvTrackerIdentity value the
// worker launcher exports: {"shape":"local"} for the local shape, else
// {"shape":"server","server_host":...,"server_port":...}. The database is never included (the
// pane reads it from .beads/metadata.json), and neither is anything else from the user layers.
func TrackerIdentityEnvValue(id TrackerIdentity) string {
	value := trackerIdentityKeys{Shape: &id.Shape}
	if id.Shape == TrackerShapeServer {
		port := int64(id.ServerPort)
		value.ServerHost, value.ServerPort = &id.ServerHost, &port
	}
	data, err := json.Marshal(value)
	if err != nil {
		return ""
	}
	return string(data)
}

// launcherTrackerIdentity returns the identity keys of EnvTrackerIdentity when the worker
// launcher set it for this repository, and ok false (read the user layers) otherwise. It is
// honoured only inside a worker pane (envWorkerRun set) whose launcher repository
// (envWorkerRepo) is the same repository as layout's, so an operator's shell export, a
// pane-inherited value or a command aimed at another repository never overrides the user
// layers. The launcher always overwrites the key, so in its pane the value is its own. A
// honoured value that is not exactly one valid identity is a configuration error, never a
// partial identity.
func launcherTrackerIdentity(layout Layout) (keys trackerIdentityKeys, ok bool, err error) {
	value := os.Getenv(EnvTrackerIdentity)
	launcherRepo := os.Getenv(envWorkerRepo)
	if value == "" || os.Getenv(envWorkerRun) == "" || launcherRepo == "" {
		return trackerIdentityKeys{}, false, nil
	}
	if launcherRepo != layout.RepoRoot {
		launcher, err := ResolveLayout(launcherRepo)
		if err != nil || launcher.RepoKey != layout.RepoKey {
			return trackerIdentityKeys{}, false, nil
		}
	}
	keys, err = parseTrackerIdentityEnv(value)
	if err != nil {
		return trackerIdentityKeys{}, false, errs.Configf("%s (set by the worker launcher): %v", EnvTrackerIdentity, err)
	}
	return keys, true, nil
}

// parseTrackerIdentityEnv decodes an EnvTrackerIdentity value: one JSON object with a shape
// and, for the server shape alone, server_host and server_port, judged by
// resolveTrackerIdentity. An unknown key, trailing data, a missing shape or server keys on the
// local shape are refused. Messages never echo the value; resolveTrackerIdentity's messages name at
// most the shape or port it refuses.
func parseTrackerIdentityEnv(value string) (trackerIdentityKeys, error) {
	dec := json.NewDecoder(bytes.NewReader([]byte(value)))
	dec.DisallowUnknownFields()
	var keys trackerIdentityKeys
	if err := dec.Decode(&keys); err != nil {
		return trackerIdentityKeys{}, fmt.Errorf("not a JSON object of shape, server_host and server_port")
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return trackerIdentityKeys{}, fmt.Errorf("trailing data after the JSON object")
	}
	switch {
	case keys.Shape == nil:
		return trackerIdentityKeys{}, fmt.Errorf("no shape")
	case *keys.Shape == TrackerShapeLocal && (keys.ServerHost != nil || keys.ServerPort != nil):
		return trackerIdentityKeys{}, fmt.Errorf("server_host or server_port with shape %q", TrackerShapeLocal)
	}
	if _, err := resolveTrackerIdentity(keys); err != nil {
		return trackerIdentityKeys{}, err
	}
	return keys, nil
}

// readTrackerDatabase is dolt_database from the first of paths that exists. A file that is
// unreadable, is not a JSON object or carries no non-empty string dolt_database is an error
// naming it; so is finding none of them.
func readTrackerDatabase(paths []string) (string, error) {
	for _, path := range paths {
		data, err := os.ReadFile(path)
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return "", errs.Configf("%s: %v", path, err)
		}
		var meta map[string]any
		if err := json.Unmarshal(data, &meta); err != nil || meta == nil {
			return "", errs.Configf("%s: tracker.shape %q needs the database from bd's metadata, but the file is not a JSON object", path, TrackerShapeServer)
		}
		db, _ := meta["dolt_database"].(string)
		if db == "" {
			return "", errs.Configf("%s: tracker.shape %q needs a non-empty string dolt_database here (bd's tracker database)", path, TrackerShapeServer)
		}
		return db, nil
	}
	return "", errs.Configf("tracker.shape %q needs dolt_database from bd's %s, but none was found (looked at %s)",
		TrackerShapeServer, TrackerMetadataRelPath, strings.Join(paths, " and "))
}

// trackerIdentityKeysOf decodes one user layer's bytes and returns its [tracker] identity keys,
// refusing an unknown key in [tracker]. The retired server_database is ignored.
func trackerIdentityKeysOf(data []byte, path string) (trackerIdentityKeys, error) {
	// Decode through a map of primitives, as Load does, so only the exact top-level key
	// "tracker" is read and a case variant of the section name is ignored.
	var top map[string]toml.Primitive
	md, err := toml.Decode(string(data), &top)
	if err != nil {
		// Position only: a parse error quotes a bare token of the value, and a user layer's
		// [worker.env] may hold a secret (see tomlFailure).
		return trackerIdentityKeys{}, errs.Configf("%s: %s", path, tomlFailure(err))
	}
	var keys trackerIdentityKeys
	if raw, ok := top["tracker"]; ok {
		if err := md.PrimitiveDecode(raw, &keys); err != nil {
			return trackerIdentityKeys{}, decodeFailure(path, err)
		}
	}
	for _, unknown := range unknownKeys(md, path, map[string]bool{"tracker." + retiredTrackerDatabaseKey: true}) {
		if unknown.section == "tracker" {
			return trackerIdentityKeys{}, errs.Configf("%s: unknown key %q", path, unknown.key)
		}
	}
	return keys, nil
}

// identityKeys copies the identity pointer fields.
func (t Tracker) identityKeys() trackerIdentityKeys {
	return trackerIdentityKeys{Shape: t.Shape, ServerHost: t.ServerHost, ServerPort: t.ServerPort}
}

// Identity returns the shape, host and port Load resolved from the user layers (the
// loaded-config view: ServerDatabase is always empty, and an externalized tracker is not
// forced local here; ReadTrackerIdentity is the full reader). An unset shape is local. ok is
// false only for an invalid identity, which Load refuses, so a loaded Config always has one.
func (t Tracker) Identity() (TrackerIdentity, bool) {
	id, err := resolveTrackerIdentity(t.identityKeys())
	if err != nil {
		return TrackerIdentity{}, false
	}
	return id, true
}
