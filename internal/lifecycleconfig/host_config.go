package lifecycleconfig

import (
	"bytes"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"

	"github.com/BurntSushi/toml"

	"github.com/tehomio/lotan/internal/fspath"
)

const hostConfigFile = "config.toml"

// HostConfigValidator re-validates a candidate ~/.lotan/config.toml before it replaces the
// real file (config.ValidateUserGlobalConfig); lifecycleconfig cannot import the config package
// that imports it, so the caller supplies it.
type HostConfigValidator func(path string) error

// WriteHostConfigSetting sets the host-config key (see IsHostConfigSetting) to value in
// <privateRoot>/config.toml, keeping every other table, key and comment. The candidate is staged
// beside the file with mode 0600, re-validated with validate, and only then renamed over the
// file; a key or value off the compiled allowlist, an existing file that is not a private
// regular file, or a candidate validate refuses leaves the original untouched. The file is
// created 0600 when absent.
func WriteHostConfigSetting(privateRoot, key, value string, validate HostConfigValidator) error {
	if !IsHostConfigSetting(key) {
		return refuseHostConfigKey(key)
	}
	f, err := hostConfigSettings[key](value)
	if err != nil {
		return fmt.Errorf("host setting %q: %w", key, err)
	}
	literal := strconv.FormatFloat(f, 'f', -1, 64)
	return editHostConfig(privateRoot, key, validate, func(src []byte) ([]byte, bool, error) {
		return setTOMLFloat(src, key, literal, f)
	})
}

// RemoveHostConfigSetting deletes the host-config key from <privateRoot>/config.toml, keeping
// everything else and dropping a table it leaves empty. A missing file or key is not an error.
func RemoveHostConfigSetting(privateRoot, key string, validate HostConfigValidator) error {
	if !IsHostConfigSetting(key) {
		return refuseHostConfigKey(key)
	}
	return editHostConfig(privateRoot, key, validate, func(src []byte) ([]byte, bool, error) {
		return removeTOMLKey(src, key)
	})
}

// refuseHostConfigKey is the error for a key that is not a host-config key: config.toml takes
// only the compiled host-config allowlist, never a per-repository lifecycle key or a secret.
func refuseHostConfigKey(key string) error {
	return refuseHostSetting(key, "the list a hub may set in config.toml, the host-config allowlist", hostConfigSettingKeys())
}

// hostConfigMu serializes read-modify-write edits of config.toml within the process.
var hostConfigMu sync.Mutex

func editHostConfig(privateRoot, key string, validate HostConfigValidator, edit func([]byte) ([]byte, bool, error)) error {
	if privateRoot == "" || validate == nil {
		return errors.New("host setting: no private root or validator for the host config")
	}
	hostConfigMu.Lock()
	defer hostConfigMu.Unlock()
	path := filepath.Join(privateRoot, hostConfigFile)
	src, err := readPrivate(path)
	missing := errors.Is(err, fs.ErrNotExist)
	switch {
	case missing:
		src = nil
	case err != nil:
		return fmt.Errorf("host setting: refusing %s: %w", path, err)
	}
	var probe map[string]any
	if _, err := toml.Decode(string(src), &probe); err != nil {
		// Position only: a ParseError echoes the value tokens, which may be [worker.env] secrets.
		var parse toml.ParseError
		if errors.As(err, &parse) {
			return fmt.Errorf("host setting: %s: invalid TOML (at line %d, column %d)", path, parse.Position.Line, parse.Position.Col)
		}
		return fmt.Errorf("host setting: %s: invalid TOML", path)
	}
	out, changed, err := edit(src)
	if err != nil {
		return fmt.Errorf("host setting %q: %w", key, err)
	}
	if !changed || (missing && out == nil) {
		return nil
	}
	dir, err := fspath.OpenPrivateDir(privateRoot, true)
	if err != nil {
		return fmt.Errorf("host setting: %w", err)
	}
	defer func() { _ = dir.Close() }()
	var rnd [8]byte
	if _, err := rand.Read(rnd[:]); err != nil {
		return fmt.Errorf("host setting: candidate name: %w", err)
	}
	stage := fmt.Sprintf(".%s.candidate-%d-%s", hostConfigFile, os.Getpid(), hex.EncodeToString(rnd[:]))
	opts := fspath.WriteOptions{Perm: 0o600, Temp: fspath.TempName{Infix: ".tmp-"}}
	if err := fspath.WriteFileAt(int(dir.Fd()), stage, out, opts); err != nil {
		return fmt.Errorf("host setting: stage %s: %w", path, err)
	}
	stagePath := filepath.Join(privateRoot, stage)
	if err := validate(stagePath); err != nil {
		_ = os.Remove(stagePath)
		return fmt.Errorf("host setting %q: the resulting %s is invalid, left unchanged: %w", key, path, err)
	}
	if err := os.Rename(stagePath, path); err != nil {
		_ = os.Remove(stagePath)
		return fmt.Errorf("host setting: %w", err)
	}
	return nil
}

var (
	tomlHeaderLine = regexp.MustCompile(`^\s*(\[\[?)\s*([^\[\]]*?)\s*\]\]?\s*(#.*)?$`)
	tomlValueLine  = regexp.MustCompile(`^(\s*%s\s*=\s*)([^#]*?)(\s*(#.*)?)$`)
)

// setTOMLFloat sets the dotted "<table>.<leaf>" key to the numeric literal in src, editing the
// text so comments and unrelated tables survive, and falling back to re-encoding the decoded
// document (which drops comments) only when the text edit does not yield the wanted value.
func setTOMLFloat(src []byte, key, literal string, want float64) ([]byte, bool, error) {
	if cur, ok := lookupFloat(src, key); ok && cur == want {
		return nil, false, nil
	}
	if out, err := textSetKey(src, key, literal); err == nil {
		if got, ok := lookupFloat(out, key); ok && got == want {
			return out, true, nil
		}
	}
	t := map[string]any{}
	if _, err := toml.Decode(string(src), &t); err != nil {
		return nil, false, err
	}
	parent, leaf := hostSettingPath(t, key, true)
	parent[leaf] = want
	var buf bytes.Buffer
	if err := toml.NewEncoder(&buf).Encode(t); err != nil {
		return nil, false, err
	}
	return buf.Bytes(), true, nil
}

// removeTOMLKey deletes the dotted key from src; changed is false when it is absent.
func removeTOMLKey(src []byte, key string) ([]byte, bool, error) {
	if _, ok := lookupFloat(src, key); !ok {
		return nil, false, nil
	}
	if out, err := textRemoveKey(src, key); err == nil {
		if _, still := lookupFloat(out, key); !still {
			return out, true, nil
		}
	}
	t := map[string]any{}
	if _, err := toml.Decode(string(src), &t); err != nil {
		return nil, false, err
	}
	if parent, leaf := hostSettingPath(t, key, false); parent != nil {
		delete(parent, leaf)
		if len(parent) == 0 {
			section, _, _ := strings.Cut(key, ".")
			delete(t, section)
		}
	}
	var buf bytes.Buffer
	if err := toml.NewEncoder(&buf).Encode(t); err != nil {
		return nil, false, err
	}
	return buf.Bytes(), true, nil
}

// lookupFloat reads the dotted key as a number from the TOML in src.
func lookupFloat(src []byte, key string) (float64, bool) {
	t := map[string]any{}
	if _, err := toml.Decode(string(src), &t); err != nil {
		return 0, false
	}
	parent, leaf := hostSettingPath(t, key, false)
	if parent == nil {
		return 0, false
	}
	switch v := parent[leaf].(type) {
	case float64:
		return v, true
	case int64:
		return float64(v), true
	}
	return 0, false
}

// keySpan locates the [section] table of key in lines: the header line, the index one past its
// last line, and the line of the leaf key within it (-1 when absent). header is -1 when the
// document has no such plain table header.
func keySpan(lines []string, key string) (header, end, at int) {
	section, leaf, _ := strings.Cut(key, ".")
	valueLine := regexp.MustCompile(fmt.Sprintf(tomlValueLine.String(), regexp.QuoteMeta(leaf)))
	header, end, at = -1, len(lines), -1
	for i, line := range lines {
		m := tomlHeaderLine.FindStringSubmatch(line)
		switch {
		case m == nil:
			if header >= 0 && at < 0 && valueLine.MatchString(line) {
				at = i
			}
		case header >= 0:
			return header, i, at
		case m[1] == "[" && m[2] == section:
			header = i
		}
	}
	return header, end, at
}

func splitLines(src []byte) []string {
	if len(src) == 0 {
		return nil
	}
	return strings.Split(strings.TrimSuffix(string(src), "\n"), "\n")
}

func joinLines(lines []string) []byte {
	if len(lines) == 0 {
		return nil
	}
	return []byte(strings.Join(lines, "\n") + "\n")
}

func textSetKey(src []byte, key, literal string) ([]byte, error) {
	section, leaf, _ := strings.Cut(key, ".")
	lines := splitLines(src)
	header, end, at := keySpan(lines, key)
	switch {
	case header < 0:
		if len(lines) > 0 && strings.TrimSpace(lines[len(lines)-1]) != "" {
			lines = append(lines, "")
		}
		lines = append(lines, "["+section+"]", leaf+" = "+literal)
	case at >= 0:
		valueLine := regexp.MustCompile(fmt.Sprintf(tomlValueLine.String(), regexp.QuoteMeta(leaf)))
		lines[at] = valueLine.ReplaceAllString(lines[at], "${1}"+literal+"${3}")
	default:
		last := end
		for last > header+1 && strings.TrimSpace(lines[last-1]) == "" {
			last--
		}
		lines = append(lines[:last], append([]string{leaf + " = " + literal}, lines[last:]...)...)
	}
	return joinLines(lines), nil
}

func textRemoveKey(src []byte, key string) ([]byte, error) {
	lines := splitLines(src)
	header, end, at := keySpan(lines, key)
	if header < 0 || at < 0 {
		return nil, errors.New("key is not in a plain table")
	}
	lines = append(lines[:at], lines[at+1:]...)
	end--
	empty := true
	for _, l := range lines[header+1 : end] {
		if t := strings.TrimSpace(l); t != "" && !strings.HasPrefix(t, "#") {
			empty = false
			break
		}
	}
	if empty {
		// A comment block right before the next table header documents that table: keep it.
		for end > header+1 && strings.HasPrefix(strings.TrimSpace(lines[end-1]), "#") {
			end--
		}
		lines = append(lines[:header], lines[end:]...)
	}
	return joinLines(lines), nil
}
