package config

import (
	"errors"
	"net"
	"path/filepath"
	"strconv"
	"strings"
	"unicode"

	"github.com/BurntSushi/toml"

	"github.com/tehomio/lotan/internal/errs"
	"github.com/tehomio/lotan/internal/fspath"
)

// DefaultServerAddress is the hub a loop connects to when no [server] address
// is configured: shachar-server's default port on the loopback interface.
const DefaultServerAddress = "127.0.0.1:7420"

// DefaultServerTokenFile is where the hub's bearer token lives when no
// [server] token_file is configured: server.token under the active private
// root, "~/.lotan/server.token" or, while only the legacy home exists,
// "~/.shachar/server.token" (fspath.ActivePrivateRoot). The leading "~" is
// expanded by the consumer, never here.
func DefaultServerTokenFile() string {
	dir := fspath.AppDirName
	if _, legacy, err := fspath.ActivePrivateRoot(); err == nil && legacy {
		dir = fspath.LegacyAppDirName
	}
	return "~/" + dir + "/server.token"
}

// Server is the [server] table: whether this user's loops report to a
// shachar-server hub, whether a missing hub is started on demand, where it
// listens and where its bearer token is read from. It is LOCAL-ONLY: the
// user-global config.toml, the per-repository home layer, the
// environment-named layer or --config may set it, a committed
// policy (.agents/lotan.toml or .agents/scheduler.toml) may not (refuseCommittedLocalOnly). Off by default,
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
}

// DefaultServer returns the built-in [server] defaults.
func DefaultServer() Server {
	return Server{Address: DefaultServerAddress, TokenFile: DefaultServerTokenFile()}
}

// ServerConfigPath is the user-global config file under home:
// config.toml under the private root fspath.PrivateRootUnder selects
// (<home>/.lotan, or the legacy <home>/.shachar), the layer Load reads first
// after the built-in defaults.
func ServerConfigPath(home string) string {
	root, _ := fspath.PrivateRootUnder(home)
	return filepath.Join(root, homeConfigName)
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

// validateServer refuses an unusable address or an empty token file.
func validateServer(section Server) (Server, error) {
	if err := validateServerAddress(section.Address); err != nil {
		return Server{}, err
	}
	if strings.TrimSpace(section.TokenFile) == "" || strings.ContainsFunc(section.TokenFile, unicode.IsControl) {
		return Server{}, errors.New("server.token_file must be a non-empty path without control characters")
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
