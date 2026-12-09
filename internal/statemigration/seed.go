// Seeding the home-local telemetry source: the non-interactive half of init
// that adds the existing [telemetry] source table to Layout.LocalConfigPath.
//
// The blank line below keeps this header out of package-doc position:
// migrate.go owns this package's doc comment.

package statemigration

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"reflect"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/BurntSushi/toml"
	"golang.org/x/sys/unix"

	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/fspath"
)

// MaxSeedInput bounds the TOML a seed reads.
const MaxSeedInput = 8 << 10

// maxLocalConfigBytes bounds the existing home-local config a seed reads.
const maxLocalConfigBytes = 1 << 20

// SeedOutcome is what a seed did.
type SeedOutcome int

const (
	// SeedCreated wrote a new home-local config holding only the table.
	SeedCreated SeedOutcome = iota + 1
	// SeedAppended added the table to an existing home-local config.
	SeedAppended
	// SeedAlreadyConfigured left an existing config that already defines telemetry untouched.
	SeedAlreadyConfigured
)

// telemetryKeys are the [telemetry] source fields, in the order a seed writes them.
var telemetryKeys = []string{"otlp_endpoint", "otlp_protocol", "vault_address", "vault_secret", "vault_field"}

// ParseSeed reads a seed payload: exactly one [telemetry] table holding only the existing source
// fields as strings, valid under the loader's telemetry rules and complete: otlp_endpoint and the
// whole Vault source (vault_address, vault_secret, vault_field) are required. Refusals name keys,
// never values.
func ParseSeed(input []byte) (config.Telemetry, error) {
	if len(input) > MaxSeedInput {
		return config.Telemetry{}, fmt.Errorf("the telemetry table on stdin is larger than %d bytes", MaxSeedInput)
	}
	if !utf8.Valid(input) || bytes.HasPrefix(input, []byte("\uFEFF")) {
		return config.Telemetry{}, errors.New("the telemetry table on stdin is not BOM-free UTF-8 TOML")
	}
	var top map[string]any
	md, err := toml.Decode(string(input), &top)
	if err != nil {
		return config.Telemetry{}, errors.New("the telemetry table on stdin is not valid TOML")
	}
	table, ok := top["telemetry"].(map[string]any)
	if len(top) != 1 || !ok {
		return config.Telemetry{}, errors.New("stdin must hold exactly one [telemetry] table and nothing else")
	}
	for _, key := range md.Keys() {
		if len(key) == 1 && key[0] == "telemetry" {
			continue
		}
		if len(key) != 2 || key[0] != "telemetry" || !slices.Contains(telemetryKeys, key[1]) {
			return config.Telemetry{}, fmt.Errorf("stdin sets %s, which is not a [telemetry] source field", key.String())
		}
	}
	values := map[string]string{}
	for key, raw := range table {
		text, ok := raw.(string)
		if !ok {
			return config.Telemetry{}, fmt.Errorf("telemetry.%s must be a string", key)
		}
		values[key] = text
	}
	src, err := config.ValidateTelemetry(config.Telemetry{
		OTLPEndpoint: values["otlp_endpoint"], OTLPProtocol: values["otlp_protocol"],
		VaultAddress: values["vault_address"], VaultSecret: values["vault_secret"], VaultField: values["vault_field"],
	})
	if err != nil {
		return config.Telemetry{}, err
	}
	if !src.Configured() {
		return config.Telemetry{}, errors.New("the telemetry table on stdin names no source")
	}
	// A seed writes a complete source: the general endpoint and the Vault credential source
	// together, so a partial table never lands and blocks a corrected rerun.
	var missing []string
	for _, kv := range [][2]string{
		{"otlp_endpoint", src.OTLPEndpoint}, {"vault_address", src.VaultAddress},
		{"vault_secret", src.VaultSecret}, {"vault_field", src.VaultField},
	} {
		if kv[1] == "" {
			missing = append(missing, "telemetry."+kv[0])
		}
	}
	if len(missing) > 0 {
		return config.Telemetry{}, fmt.Errorf("the telemetry table on stdin must also set %s", strings.Join(missing, ", "))
	}
	return src, nil
}

// renderTelemetry is the table a seed appends.
func renderTelemetry(src config.Telemetry) []byte {
	var b strings.Builder
	b.WriteString("# The telemetry source, added by `" + config.Program + " init --seed-local-telemetry`. It holds no credential.\n")
	b.WriteString("[telemetry]\n")
	for _, kv := range [][2]string{
		{"otlp_endpoint", src.OTLPEndpoint}, {"otlp_protocol", src.OTLPProtocol},
		{"vault_address", src.VaultAddress}, {"vault_secret", src.VaultSecret}, {"vault_field", src.VaultField},
	} {
		b.WriteString(kv[0] + " = " + tomlString(kv[1]) + "\n")
	}
	return []byte(b.String())
}

// tomlString quotes s as a TOML basic string.
func tomlString(s string) string {
	var b strings.Builder
	b.WriteByte('"')
	for _, r := range s {
		switch {
		case r == '"' || r == '\\':
			b.WriteByte('\\')
			b.WriteRune(r)
		case r < 0x20 || r == 0x7f:
			fmt.Fprintf(&b, "\\u%04X", r)
		default:
			b.WriteRune(r)
		}
	}
	b.WriteByte('"')
	return b.String()
}

// definesTelemetry reports whether TOML metadata defines anything under telemetry, in any
// spelling (a table, even an empty one, a dotted key or an inline table).
func definesTelemetry(md toml.MetaData) bool {
	for _, key := range md.Keys() {
		if len(key) > 0 && key[0] == "telemetry" {
			return true
		}
	}
	return false
}

// decodeTelemetry decodes a whole config and returns its telemetry table.
func decodeTelemetry(data []byte) (config.Telemetry, toml.MetaData, error) {
	var doc struct {
		Telemetry config.Telemetry `toml:"telemetry"`
	}
	md, err := toml.Decode(string(data), &doc)
	return doc.Telemetry, md, err
}

// Seed adds the validated telemetry source to the layout's home-local config, and only there. An
// existing config that already defines telemetry is left byte for byte; otherwise the table is
// appended without touching the rest. The new content is validated, written 0600 to a private
// temporary file, fsynced, and published atomically under the migration lock after a recheck that
// the original is unchanged. A pending migration is refused before anything is written.
func Seed(l config.Layout, src config.Telemetry) (SeedOutcome, error) {
	if err := config.CheckLegacy(l); err != nil {
		return 0, err
	}
	if err := fault("seed-locking"); err != nil {
		return 0, err
	}
	lock, err := acquireLock(l)
	if err != nil {
		return 0, err
	}
	defer func() { _ = lock.Close() }()
	if err := config.CheckLegacy(l); err != nil {
		return 0, err
	}
	dir, err := fspath.OpenPrivateDir(l.RepoDir, true)
	if err != nil {
		return 0, fmt.Errorf("%s: %w", l.RepoDir, err)
	}
	defer func() { _ = dir.Close() }()
	dirFd := int(dir.Fd())
	name := "config.toml"
	existing, before, err := readLocalConfig(dirFd, l.LocalConfigPath)
	if err != nil {
		return 0, err
	}
	content := []byte{}
	if existing != nil {
		if bytes.HasPrefix(existing, []byte("\uFEFF")) {
			return 0, fmt.Errorf("%s: starts with a byte-order mark; fix it by hand before seeding", l.LocalConfigPath)
		}
		_, md, err := decodeTelemetry(existing)
		if err != nil {
			return 0, fmt.Errorf("%s: is not valid TOML; fix it by hand before seeding (nothing was written)", l.LocalConfigPath)
		}
		if definesTelemetry(md) {
			return SeedAlreadyConfigured, nil
		}
		content = append(content, existing...)
		if len(content) > 0 && content[len(content)-1] != '\n' {
			content = append(content, '\n')
		}
		if len(content) > 0 {
			content = append(content, '\n')
		}
	}
	content = append(content, renderTelemetry(src)...)
	got, _, err := decodeTelemetry(content)
	if err != nil || !reflect.DeepEqual(got, src) {
		return 0, fmt.Errorf("%s: adding the telemetry table would not give a valid configuration; nothing was written", l.LocalConfigPath)
	}
	tx, err := newTransaction()
	if err != nil {
		return 0, err
	}
	tmp := "." + name + "." + tx + ".tmp"
	if err := writePrivateFile(dirFd, tmp, content); err != nil {
		return 0, fmt.Errorf("%s: %w", l.LocalConfigPath, err)
	}
	published := false
	defer func() {
		if !published {
			_ = unix.Unlinkat(dirFd, tmp, 0)
		}
	}()
	if err := fault("seed-recheck"); err != nil {
		return 0, err
	}
	now, after, err := readLocalConfig(dirFd, l.LocalConfigPath)
	if err != nil {
		return 0, err
	}
	if (existing == nil) != (now == nil) || !bytes.Equal(existing, now) || before != after {
		return 0, fmt.Errorf("%s: changed while the telemetry table was being added; nothing was written — run the seed again", l.LocalConfigPath)
	}
	if existing == nil {
		// Publish without replacing: a link fails if a file appeared at the name meanwhile.
		if err := unix.Linkat(dirFd, tmp, dirFd, name, 0); err != nil {
			return 0, fmt.Errorf("%s: cannot publish (it may have appeared meanwhile): %w", l.LocalConfigPath, err)
		}
		_ = unix.Unlinkat(dirFd, tmp, 0)
	} else if err := unix.Renameat(dirFd, tmp, dirFd, name); err != nil {
		return 0, fmt.Errorf("%s: cannot publish: %w", l.LocalConfigPath, err)
	}
	published = true
	if err := unix.Fsync(dirFd); err != nil {
		return 0, fmt.Errorf("%s: cannot sync: %w", l.RepoDir, err)
	}
	if existing == nil {
		return SeedCreated, nil
	}
	return SeedAppended, nil
}

// fileFacts identifies one version of a file.
type fileFacts struct {
	id    ident
	size  int64
	mtime int64
}

// readLocalConfig reads the home-local config relative to dirFd without following a link. It
// must be a regular, single-link, owner-owned 0600 file; nil bytes mean it is absent.
func readLocalConfig(dirFd int, display string) ([]byte, fileFacts, error) {
	fd, err := unix.Openat(dirFd, "config.toml", unix.O_RDONLY|unix.O_NOFOLLOW|unix.O_NONBLOCK|unix.O_CLOEXEC, 0)
	if errors.Is(err, unix.ENOENT) {
		return nil, fileFacts{}, nil
	}
	if err != nil {
		return nil, fileFacts{}, fmt.Errorf("%s: cannot open the home-local config without following a link: %w", display, err)
	}
	f := os.NewFile(uintptr(fd), display)
	defer func() { _ = f.Close() }()
	var st unix.Stat_t
	if err := unix.Fstat(fd, &st); err != nil {
		return nil, fileFacts{}, err
	}
	switch {
	case uint32(st.Mode)&unix.S_IFMT != unix.S_IFREG:
		return nil, fileFacts{}, fmt.Errorf("%s: the home-local config is not a regular file", display)
	case st.Nlink != 1:
		return nil, fileFacts{}, fmt.Errorf("%s: the home-local config has other names (hard links)", display)
	case int(st.Uid) != ownerUID():
		return nil, fileFacts{}, fmt.Errorf("%s: the home-local config is owned by another user", display)
	case uint32(st.Mode)&0o777 != 0o600:
		return nil, fileFacts{}, fmt.Errorf("%s: the home-local config's mode is %04o, not 0600", display, uint32(st.Mode)&0o777)
	}
	if err := unix.SetNonblock(fd, false); err != nil {
		return nil, fileFacts{}, err
	}
	info, err := f.Stat()
	if err != nil {
		return nil, fileFacts{}, err
	}
	data, err := io.ReadAll(io.LimitReader(f, maxLocalConfigBytes+1))
	if err != nil || len(data) > maxLocalConfigBytes {
		return nil, fileFacts{}, fmt.Errorf("%s: the home-local config cannot be read or is too large", display)
	}
	return data, fileFacts{id: identOf(&st), size: info.Size(), mtime: info.ModTime().UnixNano()}, nil
}

// writePrivateFile creates name inside dirFd exclusively, 0600, writes data and fsyncs it.
func writePrivateFile(dirFd int, name string, data []byte) error {
	fd, err := unix.Openat(dirFd, name, unix.O_WRONLY|unix.O_CREAT|unix.O_EXCL|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0o600)
	if err != nil {
		return fmt.Errorf("cannot create a temporary file: %w", err)
	}
	err = unix.Fchmod(fd, 0o600)
	if err == nil {
		err = writeAll(fd, data)
	}
	if err == nil {
		err = unix.Fsync(fd)
	}
	if cerr := unix.Close(fd); err == nil {
		err = cerr
	}
	if err != nil {
		_ = unix.Unlinkat(dirFd, name, 0)
		return fmt.Errorf("cannot write a temporary file: %w", err)
	}
	return nil
}
