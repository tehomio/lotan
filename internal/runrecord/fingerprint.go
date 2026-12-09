package runrecord

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"sort"
)

// Harness is the agent harness that ran the worker.
type Harness struct {
	Name    string `json:"name"`
	Version string `json:"version"`
}

// PersonaRow is one persona observed in the run, with the provider, model,
// effort and tier it ran with.
type PersonaRow struct {
	Persona  string `json:"persona"`
	Provider string `json:"provider"`
	Model    string `json:"model"`
	Effort   string `json:"effort"`
	Tier     string `json:"tier"`
}

// FileHash is one bundled formula or persona file the spawned worker could
// load: its payload-relative path and the sha256 of its content.
type FileHash struct {
	Path   string `json:"path"`
	SHA256 string `json:"sha256"`
}

// Components are the four observed parts of a configuration fingerprint. A nil
// ShacharVersion, nil Harness or nil Files means the component was not
// observed and hashes as absent (JSON null); an empty non-nil Files list is an
// observed empty set and differs from nil. Personas has no absent form: nil
// and empty both hash as an empty list.
type Components struct {
	ShacharVersion *string
	Harness        *Harness
	Personas       []PersonaRow
	Files          []FileHash
}

// DriftRow records how a later spawn of the run differed from the first one:
// its ordinal, its shachar_version and the file rows that differ. Drift is
// never part of the composite.
type DriftRow struct {
	Ordinal        int        `json:"ordinal"`
	ShacharVersion *string    `json:"shachar_version"`
	Files          []FileHash `json:"files"`
}

// Fingerprint is the record's fingerprint section: the components, the drift
// rows the fold fills in afterwards, and the composite over the components.
type Fingerprint struct {
	ShacharVersion *string      `json:"shachar_version"`
	Harness        *Harness     `json:"harness"`
	Personas       []PersonaRow `json:"personas"`
	Files          []FileHash   `json:"files"`
	Drift          []DriftRow   `json:"drift"`
	Composite      string       `json:"composite"`
	Composite12    string       `json:"composite12"`
}

// ComputeFingerprint canonicalises c and hashes it. The returned Fingerprint
// carries the canonical (sorted, de-duplicated) components, an empty non-nil
// Drift for the fold to fill, and the composite and its 12-character prefix.
// c is not modified.
//
// The canonical byte form, reproducible by any implementation, is the UTF-8
// JSON text of one object with these four keys, in this order (the
// lexicographic order of the keys):
//
//	files, harness, personas, shachar_version
//
// with no whitespace between tokens and every object's keys in lexicographic
// order. Values:
//
//   - files: null when absent; otherwise an array of objects with keys path
//     and sha256 (both strings), sorted by path and then sha256 in byte order,
//     with exact duplicate rows collapsed to one.
//   - harness: null when absent; otherwise an object with keys name and
//     version (both strings).
//   - personas: an array of objects with keys effort, model, persona,
//     provider and tier (all strings), sorted by persona, provider, model,
//     effort and then tier in byte order, exact duplicates collapsed; the
//     empty array when there are none.
//   - shachar_version: null when absent, otherwise a string.
//
// Strings use the encoding/json escaping of the Go standard library with HTML
// escaping turned off: the characters less-than, greater-than and ampersand
// stay literal, while quote, backslash, control characters and the line
// separators U+2028 and U+2029 are escaped. Drift never enters the bytes.
//
// composite is the lowercase hexadecimal sha256 of those bytes and composite12
// is its first 12 characters.
func ComputeFingerprint(c Components) Fingerprint {
	personas, files := canonicalPersonas(c.Personas), canonicalFiles(c.Files)
	sum := sha256.Sum256(canonicalJSON(c.ShacharVersion, c.Harness, personas, files))
	composite := hex.EncodeToString(sum[:])
	return Fingerprint{
		ShacharVersion: c.ShacharVersion,
		Harness:        c.Harness,
		Personas:       personas,
		Files:          files,
		Drift:          []DriftRow{},
		Composite:      composite,
		Composite12:    composite[:12],
	}
}

// canonicalBytes returns the canonical byte form of c's four components.
func canonicalBytes(c Components) []byte {
	return canonicalJSON(c.ShacharVersion, c.Harness, canonicalPersonas(c.Personas), canonicalFiles(c.Files))
}

func canonicalPersonas(in []PersonaRow) []PersonaRow {
	out := append([]PersonaRow{}, in...)
	sort.Slice(out, func(i, j int) bool {
		a, b := out[i], out[j]
		switch {
		case a.Persona != b.Persona:
			return a.Persona < b.Persona
		case a.Provider != b.Provider:
			return a.Provider < b.Provider
		case a.Model != b.Model:
			return a.Model < b.Model
		case a.Effort != b.Effort:
			return a.Effort < b.Effort
		}
		return a.Tier < b.Tier
	})
	return dedupe(out)
}

func canonicalFiles(in []FileHash) []FileHash {
	if in == nil {
		return nil
	}
	out := append([]FileHash{}, in...)
	sort.Slice(out, func(i, j int) bool {
		if out[i].Path != out[j].Path {
			return out[i].Path < out[j].Path
		}
		return out[i].SHA256 < out[j].SHA256
	})
	return dedupe(out)
}

// dedupe collapses adjacent equal rows of a sorted slice.
func dedupe[T comparable](s []T) []T {
	out := s[:0]
	for i, v := range s {
		if i == 0 || v != s[i-1] {
			out = append(out, v)
		}
	}
	return out
}

// canonicalJSON encodes already-canonical rows as the map of the documented
// byte form. encoding/json sorts map keys and writes no insignificant
// whitespace.
func canonicalJSON(version *string, harness *Harness, personas []PersonaRow, files []FileHash) []byte {
	doc := map[string]any{"shachar_version": nil, "harness": nil, "files": nil}
	if version != nil {
		doc["shachar_version"] = *version
	}
	if harness != nil {
		doc["harness"] = map[string]any{"name": harness.Name, "version": harness.Version}
	}
	rows := make([]any, 0, len(personas))
	for _, p := range personas {
		rows = append(rows, map[string]any{
			"persona": p.Persona, "provider": p.Provider, "model": p.Model, "effort": p.Effort, "tier": p.Tier,
		})
	}
	doc["personas"] = rows
	if files != nil {
		fr := make([]any, 0, len(files))
		for _, f := range files {
			fr = append(fr, map[string]any{"path": f.Path, "sha256": f.SHA256})
		}
		doc["files"] = fr
	}
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(doc); err != nil {
		// Maps of strings, nils and slices of the same always encode.
		panic("runrecord: canonical encode: " + err.Error())
	}
	return bytes.TrimSuffix(buf.Bytes(), []byte("\n"))
}
