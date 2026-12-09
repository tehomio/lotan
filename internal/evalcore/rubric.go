package evalcore

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"sort"
)

// RubricDigest is the SHA-256, as lowercase hex, of the rubric's canonical
// JSON: criteria sorted by id, fixed field order, no insignificant
// whitespace. It is stable across reordering of criteria and across runs, so
// a digest frozen at prepare time can be checked at score time.
func RubricDigest(r Rubric) string {
	c := Rubric{PassThreshold: r.PassThreshold, Criteria: append([]Criterion(nil), r.Criteria...)}
	sort.SliceStable(c.Criteria, func(i, j int) bool { return c.Criteria[i].ID < c.Criteria[j].ID })
	if c.Criteria == nil {
		c.Criteria = []Criterion{}
	}
	b, _ := json.Marshal(c) // plain structs of strings and numbers: cannot fail
	return DigestBytes(b)
}

// DigestJSON is the SHA-256 of v's JSON encoding, as lowercase hex. v must be
// plain data (structs, slices, maps of strings and numbers).
func DigestJSON(v any) string {
	b, _ := json.Marshal(v) // plain data: cannot fail
	return DigestBytes(b)
}

// DigestBytes is the SHA-256 of b, as lowercase hex.
func DigestBytes(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}
