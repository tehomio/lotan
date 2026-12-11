//go:build !linux && !darwin

package pressure

// Probe reports every host this package has no reader for as unmeasurable
// (nil), which HoldReason never holds on; see the package doc for why absence
// must not read as pressure. proc and sliceDir are Linux concepts and unused.
func Probe(proc string, sliceDir string) *Snapshot {
	return nil
}
