package runrecord

import "github.com/tehomio/lotan/internal/payload"

// BundledPhases loads the embedded formula declarations.
func BundledPhases() (PhaseMap, error) {
	files, err := payload.FormulaFiles()
	if err != nil {
		return PhaseMap{}, err
	}
	return LoadPhases(files)
}
