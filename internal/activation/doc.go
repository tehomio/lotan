// Package activation is the offline engine behind `shachar activate
// <profile>`: it writes the repository's Pi settings (.pi/settings.json) from
// the tier ladder, the persona roles of the adapter manifest, a checked-in
// persona profile and the existing settings file.
//
// The model and effort of every persona come from tiers.Ladder alone, never
// from adapter.toml's persona tables. Render is the pure core; it builds the
// document as ordered JSON and serializes it byte-identical to Python's
// json.dumps(obj, indent=2) followed by a newline, so a preserved key keeps its
// position and its value is re-emitted as Python would emit it. Activate reads
// the inputs from a checkout, renders, runs the orchestrator floor on every
// rendered provider table and only then writes .pi/settings.json via a
// temporary file renamed into place; any refusal leaves the existing file
// untouched.
//
// Activation never runs pi, consults a model catalog or uses the network. The
// package imports internal/tiers and internal/adapters, never the reverse,
// and only cmd/shachar imports it.
package activation
