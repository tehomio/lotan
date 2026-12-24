package config

import (
	"errors"
	"net"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/BurntSushi/toml"

	"github.com/tehomio/lotan/internal/errs"
	"github.com/tehomio/lotan/internal/fspath"
)

// DefaultServerAddress is the hub a loop connects to when no [server] address
// is configured: lotan-server's default port on the loopback interface.
const DefaultServerAddress = "127.0.0.1:7420"

// DefaultServerTokenFile is where the hub's bearer token lives when no
// [server] token_file is configured: server.token under the active private
// root, "~/.lotan/server.token". The leading "~" is
// expanded by the consumer, never here.
func DefaultServerTokenFile() string {
	return "~/" + fspath.AppDirName + "/server.token"
}

// Server is the [server] table: whether this user's loops report to a
// lotan-server hub, whether a missing hub is started on demand, where it
// listens and where its bearer token is read from. It is LOCAL-ONLY: the
// user-global config.toml, the per-repository home layer, the
// environment-named layer or --config may set it, a committed
// policy (.agents/lotan.toml) may not (refuseCommittedLocalOnly). Off by default,
// so a fresh workstation dials and spawns nothing.
type Server struct {
	// Enabled turns hub reporting on (default false).
	Enabled bool `toml:"enabled"`
	// AutoStart starts a local hub when none answers (default false).
	AutoStart bool `toml:"auto_start"`
	// Address is the hub's host:port (default DefaultServerAddress).
	Address string `toml:"address"`
	// TokenFile is the private bearer-token file (default
	// DefaultServerTokenFile).
	TokenFile string `toml:"token_file"`
	// AdminTokenFile is the optional file holding lotan-server's admin token,
	// read by supervisor and admin commands instead of TokenFile ("" = unset;
	// $LOTAN_HUB_ADMIN_TOKEN_FILE wins). Under strict worker auth TokenFile
	// holds a per-worker token the hub's admin APIs refuse. Worker loops
	// never read it.
	AdminTokenFile string `toml:"admin_token_file"`
	// SupervisorTokenFile is the optional file holding the supervisor's hub
	// token ("" = unset; $LOTAN_HUB_SUPERVISOR_TOKEN_FILE wins, see
	// SupervisorTokenFile). It follows the file rules of AdminTokenFile and is
	// local-only; a worker sandbox never reads it.
	SupervisorTokenFile string `toml:"supervisor_token_file"`
	// Mode is "standalone" (default: the loop selects its own beads) or
	// "worker" (the loop executes only hub-dispatched leases).
	Mode string `toml:"mode"`
	// WorkerTags are the lowercase tags this worker advertises to the hub
	// (each matching ServerTagPattern; default none).
	WorkerTags []string `toml:"worker_tags"`
	// LeaseRenewInterval overrides the hub-announced lease renewal period, as a
	// positive Go duration; empty uses the hub's value.
	LeaseRenewInterval string `toml:"lease_renew_interval"`
}

// SupervisorTokenFileEnv names the environment variable holding the path of
// the supervisor's hub token file. It holds a path, not a secret, so the
// harness environment keeps it.
const SupervisorTokenFileEnv = "LOTAN_HUB_SUPERVISOR_TOKEN_FILE"

// ResolvedSupervisorTokenFile is the supervisor's hub token file: the value of
// $SupervisorTokenFileEnv when set (trimmed, non-empty), else [server]
// supervisor_token_file, else "".
func (s Server) ResolvedSupervisorTokenFile() string {
	for _, path := range []string{os.Getenv(SupervisorTokenFileEnv), s.SupervisorTokenFile} {
		if path = strings.TrimSpace(path); path != "" {
			return path
		}
	}
	return ""
}

// Server modes accepted by [server] mode.
const (
	ServerModeStandalone = "standalone"
	ServerModeWorker     = "worker"
)

// tagPattern is the shape each [server] worker_tags entry must match.
var tagPattern = regexp.MustCompile(`^[a-z0-9._-]+$`)

// DefaultServer returns the built-in [server] defaults.
func DefaultServer() Server {
	return Server{Address: DefaultServerAddress, TokenFile: DefaultServerTokenFile(), Mode: ServerModeStandalone}
}

// ServerConfigPath is the user-global config file under home:
// config.toml under the private root (<home>/.lotan), the layer Load reads first
// after the built-in defaults.
func ServerConfigPath(home string) string {
	return filepath.Join(fspath.PrivateRootUnder(home), homeConfigName)
}

// LoadServer resolves the [server] table from the user-global config file
// under home, for callers without a repository root. home must be the
// user's home: the file is opened through the same private-file rule Load
// applies to the user-global layer (owner-owned, 0600, regular, single-link,
// no symlink). A missing file, or one without [server], yields DefaultServer.
// Other tables are left to Load; an unknown key inside [server], or an
// address that is not host:port, is an error naming the key and the file but
// never echoing the value.
func LoadServer(home string) (Server, error) {
	path := ServerConfigPath(home)
	data, ok, err := readUserGlobalLayer(path)
	if err != nil || !ok {
		return DefaultServer(), err
	}
	var top map[string]toml.Primitive
	md, err := toml.Decode(string(data), &top)
	if err != nil {
		return DefaultServer(), errs.Configf("%s: %s", path, tomlFailure(err))
	}
	server := DefaultServer()
	if p, ok := top["server"]; ok {
		if err := md.PrimitiveDecode(p, &server); err != nil {
			return DefaultServer(), decodeFailure(path, err)
		}
	}
	for _, u := range unknownKeys(md, path, nil) {
		if u.section == "server" {
			return DefaultServer(), errs.Configf("%s: unknown key %q", path, u.key)
		}
	}
	if server, err = validateServer(server); err != nil {
		return DefaultServer(), errs.Configf("%s: %v", path, err)
	}
	return server, nil
}

// validateServer refuses an unusable address, an empty token file, a blank
// admin token file, an unknown mode, a malformed worker tag or an unparsable
// or non-positive lease renewal interval. An empty mode means standalone.
func validateServer(section Server) (Server, error) {
	if err := validateServerAddress(section.Address); err != nil {
		return Server{}, err
	}
	if strings.TrimSpace(section.TokenFile) == "" || strings.ContainsFunc(section.TokenFile, unicode.IsControl) {
		return Server{}, errors.New("server.token_file must be a non-empty path without control characters")
	}
	if section.AdminTokenFile != "" && (strings.TrimSpace(section.AdminTokenFile) == "" || strings.ContainsFunc(section.AdminTokenFile, unicode.IsControl)) {
		return Server{}, errors.New("server.admin_token_file must be a non-empty path without control characters")
	}
	if section.SupervisorTokenFile != "" && (strings.TrimSpace(section.SupervisorTokenFile) == "" || strings.ContainsFunc(section.SupervisorTokenFile, unicode.IsControl)) {
		return Server{}, errors.New("server.supervisor_token_file must be a non-empty path without control characters")
	}
	switch section.Mode {
	case "":
		section.Mode = ServerModeStandalone
	case ServerModeStandalone, ServerModeWorker:
	default:
		return Server{}, errors.New(`server.mode must be "standalone" or "worker"`)
	}
	for _, tag := range section.WorkerTags {
		if !tagPattern.MatchString(tag) {
			return Server{}, errors.New("server.worker_tags entries must match [a-z0-9._-]+")
		}
	}
	if section.LeaseRenewInterval != "" {
		d, err := time.ParseDuration(section.LeaseRenewInterval)
		if err != nil || d <= 0 {
			return Server{}, errors.New("server.lease_renew_interval must be a positive duration")
		}
	}
	return section, nil
}

// validateServerAddress refuses an address that is not host:port with a
// non-empty host and a digits-only port from 1 to 65535, or that carries a
// control character.
func validateServerAddress(address string) error {
	if strings.ContainsFunc(address, unicode.IsControl) {
		return errors.New("server.address must not contain control characters")
	}
	host, port, err := net.SplitHostPort(address)
	if err != nil || host == "" {
		return errors.New("server.address must be host:port")
	}
	n, err := strconv.Atoi(port)
	if err != nil || strings.TrimLeft(port, "0123456789") != "" || n < 1 || n > 65535 {
		return errors.New("server.address must carry a numeric port from 1 to 65535")
	}
	return nil
}

// IsLoopbackAddress reports whether address's host is localhost (any case) or
// a loopback IP. It does no DNS lookup.
func IsLoopbackAddress(address string) bool {
	host, _, err := net.SplitHostPort(address)
	if err != nil {
		return false
	}
	if strings.EqualFold(host, "localhost") {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}
