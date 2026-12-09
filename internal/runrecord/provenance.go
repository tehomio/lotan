// Fingerprint provenance: the configuration fingerprint read from the run's
// own spawn-time journal values (run.spawned and run.revived), never from the
// binary that folds, the drift between the run's spawns, and the spawn-time
// asset lookup a backfill verifies step phases with.
//
// The blank line below keeps this header out of package-doc position: doc.go
// owns this package's doc comment.

package runrecord

import (
	"cmp"
	"maps"
	"slices"

	"github.com/tehomio/lotan/internal/events"
)

// The manual journal's run.spawned harness keys (contract manual-run-archive).
const (
	spawnHarnessNameKey    = "harness_name"
	spawnHarnessVersionKey = "harness_version"
)

// spawnEvents returns the run.spawned and run.revived events of evs, which
// are sorted by seq.
func spawnEvents(evs []events.Event) []events.Event {
	var out []events.Event
	for _, e := range evs {
		if e.Event == events.RunSpawned || e.Event == events.RunRevived {
			out = append(out, e)
		}
	}
	return out
}

// spawnVersion is a spawn's shachar_version, or nil when absent or not a
// string.
func spawnVersion(data map[string]any) *string {
	v, ok := data[events.RunSpawnedShacharVersionKey].(string)
	if !ok {
		return nil
	}
	return &v
}

// spawnAssets is a spawn's asset_hashes as path -> sha256. present is false
// when the key is absent or not an object; malformed reports an entry whose
// value is not a string, which is skipped.
func spawnAssets(data map[string]any) (hashes map[string]string, present, malformed bool) {
	raw, ok := data[events.RunSpawnedAssetHashesKey].(map[string]any)
	if !ok {
		_, has := data[events.RunSpawnedAssetHashesKey]
		return nil, false, has
	}
	hashes = make(map[string]string, len(raw))
	for path, v := range raw {
		sha, ok := v.(string)
		if !ok {
			malformed = true
			continue
		}
		hashes[path] = sha
	}
	return hashes, true, malformed
}

// fileRows turns hashes into rows sorted by path.
func fileRows(hashes map[string]string) []FileHash {
	rows := make([]FileHash, 0, len(hashes))
	for _, path := range slices.Sorted(maps.Keys(hashes)) {
		rows = append(rows, FileHash{Path: path, SHA256: hashes[path]})
	}
	return rows
}

// provenanceResult is the spawn-time half of the fingerprint.
type provenanceResult struct {
	version *string
	files   []FileHash
	drift   []DriftRow
	gaps    []string
}

// provenance reads shachar_version and files from the first spawn, and one
// drift row per later spawn that differs from it. A manual run's files are
// a gap whatever its spawn carries. Skill use is never observed yet, so its
// gap is always set.
func provenance(spawns []events.Event, origin string) provenanceResult {
	res := provenanceResult{gaps: []string{GapFingerprintFilesSkills}}
	var (
		firstHashes  map[string]string
		firstPresent bool
	)
	if len(spawns) > 0 {
		res.version = spawnVersion(spawns[0].Data)
		var malformed bool
		firstHashes, firstPresent, malformed = spawnAssets(spawns[0].Data)
		if firstPresent && origin != OriginManual {
			res.files = fileRows(firstHashes)
		}
		if malformed {
			res.gaps = addGap(res.gaps, GapFingerprintFiles)
		}
	}
	if res.version == nil {
		res.gaps = addGap(res.gaps, GapFingerprintShacharVersion)
	}
	if res.files == nil {
		res.gaps = addGap(res.gaps, GapFingerprintFiles)
	}
	for i := 1; i < len(spawns); i++ {
		if row, drifted := driftOf(res.version, firstHashes, firstPresent, spawns[i].Data, i+1); drifted {
			res.drift = append(res.drift, row)
			res.gaps = addGap(res.gaps, GapFingerprintFilesDrift)
		}
	}
	return res
}

// driftOf compares a later spawn's data, at the 1-based ordinal, with the
// first spawn's version and asset hashes. It returns the drift row and true
// when the version, the presence of assets or any file hash differs.
func driftOf(firstVersion *string, firstHashes map[string]string, firstPresent bool, later map[string]any, ordinal int) (DriftRow, bool) {
	version := spawnVersion(later)
	hashes, present, _ := spawnAssets(later)
	files := differingFiles(firstHashes, hashes)
	sameVersion := (version == nil) == (firstVersion == nil) && (version == nil || *version == *firstVersion)
	if sameVersion && present == firstPresent && len(files) == 0 {
		return DriftRow{}, false
	}
	return DriftRow{Ordinal: ordinal, ShacharVersion: version, Files: files}, true
}

// differingFiles lists, sorted by path, the later spawn's row of every path
// whose sha256 differs from the first spawn's. A path the later spawn lacks
// is listed with an empty sha256.
func differingFiles(first, later map[string]string) []FileHash {
	rows := []FileHash{}
	for path, sha := range later {
		if old, ok := first[path]; !ok || old != sha {
			rows = append(rows, FileHash{Path: path, SHA256: sha})
		}
	}
	for path := range first {
		if _, ok := later[path]; !ok {
			rows = append(rows, FileHash{Path: path})
		}
	}
	slices.SortFunc(rows, func(a, b FileHash) int { return cmp.Compare(a.Path, b.Path) })
	return rows
}

// spawnHarness reads the harness from the first run.spawned carrying the
// manual journal's harness_name and harness_version strings, or nil.
func spawnHarness(spawns []events.Event) *Harness {
	for _, s := range spawns {
		if s.Event != events.RunSpawned {
			continue
		}
		name, nameOK := s.Data[spawnHarnessNameKey].(string)
		version, versionOK := s.Data[spawnHarnessVersionKey].(string)
		if nameOK && versionOK {
			return &Harness{Name: name, Version: version}
		}
	}
	return nil
}

// fingerprint computes the record's fingerprint from the spawn-time values,
// the harness of the first usage that reported one (else the manual
// run.spawned harness keys) and the observed persona rows, with its gaps.
func fingerprint(spawns []events.Event, origin string, usageHarness *Harness, personas []PersonaRow) (Fingerprint, []string) {
	prov := provenance(spawns, origin)
	harness := usageHarness
	if harness == nil {
		harness = spawnHarness(spawns)
	}
	gaps := prov.gaps
	if harness == nil {
		gaps = addGap(gaps, GapFingerprintHarness)
	}
	fp := ComputeFingerprint(Components{
		ShacharVersion: prov.version,
		Harness:        harness,
		Personas:       personas,
		Files:          prov.files,
	})
	if prov.drift != nil {
		fp.Drift = prov.drift
	}
	return fp, gaps
}

// assetLookup returns the backfill phase verification lookup: for (seq,
// path) the asset_hashes[path] of the latest spawn before seq that carries
// asset_hashes; not found when that spawn lacks the path or no such spawn
// exists.
func assetLookup(spawns []events.Event) func(seq int64, path string) (string, bool) {
	return func(seq int64, path string) (string, bool) {
		for i := len(spawns) - 1; i >= 0; i-- {
			if spawns[i].Seq >= seq {
				continue
			}
			hashes, present, _ := spawnAssets(spawns[i].Data)
			if !present {
				continue
			}
			sha, ok := hashes[path]
			return sha, ok
		}
		return "", false
	}
}
