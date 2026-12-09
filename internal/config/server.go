package config

import (
	"errors"
	"io/fs"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"unicode"

	"github.com/BurntSushi/toml"

	"github.com/tehomio/lotan/internal/errs"
)

// DefaultServerAddress is the hub a loop connects to when no [server] address
// is configured: shachar-server's default port on this machine.
const DefaultServerAddress = "localhost:7420"

// Server is the user-wide [server] table of ~/.shachar/config.toml: where the
// shachar-server hub listens. It is never a repository layer: one user's
// loops, whatever repository they schedule, report to the same hub.
type Server struct {
	// Address is the hub's host:port.
	Address string `toml:"address"`
}

// DefaultServer returns the built-in [server] defaults.
func DefaultServer() Server {
	return Server{Address: DefaultServerAddress}
}

// ServerConfigPath is the user-wide config file under home:
// <home>/.shachar/config.toml.
func ServerConfigPath(home string) string {
	return filepath.Join(home, ".shachar", homeConfigName)
}

// LoadServer reads the [server] table of the user-wide config file under
// home. A missing file, or one without [server], yields DefaultServer. Other
// top-level tables in the file are ignored; an unknown key inside [server],
// or an address that is not host:port, is an error naming the key and the
// file but never echoing the value.
func LoadServer(home string) (Server, error) {
	path := ServerConfigPath(home)
	data, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return DefaultServer(), nil
	}
	if err != nil {
		return DefaultServer(), errs.Configf("%s: cannot read: %v", path, err)
	}
	var doc struct {
		Server Server `toml:"server"`
	}
	doc.Server = DefaultServer()
	md, err := toml.Decode(string(data), &doc)
	if err != nil {
		return DefaultServer(), errs.Configf("%s: %s", path, tomlFailure(err))
	}
	for _, k := range md.Undecoded() {
		if len(k) >= 2 && k[0] == "server" {
			return DefaultServer(), errs.Configf("%s: unknown key %q", path, k.String())
		}
	}
	if err := validateServerAddress(doc.Server.Address); err != nil {
		return DefaultServer(), errs.Configf("%s: %v", path, err)
	}
	return doc.Server, nil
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
