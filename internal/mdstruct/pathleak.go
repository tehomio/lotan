package mdstruct

import (
	"fmt"
	"regexp"
	"strings"
)

// CodePathLeak is the finding code of a machine-specific home path.
const CodePathLeak = "path-leak"

// leakRE matches a per-user home directory of a real account; a placeholder
// such as /home/<user>/ or /home/$USER/ is not a leak.
var leakRE = regexp.MustCompile(`(?:^|[^A-Za-z0-9_.~/-])(/home/[A-Za-z0-9_][A-Za-z0-9_.-]*/|/Users/[A-Za-z0-9_][A-Za-z0-9_.-]*/|[A-Za-z]:\\Users\\[A-Za-z0-9_][^\\\s]*\\)`)

// CheckPathLeaks flags machine-specific home paths anywhere in data (the
// whole file at path, code included: a leaked path in an example leaks just
// the same), one error per line, with 1-based file lines.
func CheckPathLeaks(path string, data []byte) []Finding {
	var out []Finding
	for i, line := range strings.Split(string(data), "\n") {
		if m := leakRE.FindStringSubmatch(line); m != nil {
			out = append(out, Finding{Severity: SeverityError, Path: path, Line: i + 1, Code: CodePathLeak,
				Message: fmt.Sprintf("machine-specific path %q", m[1])})
		}
	}
	return out
}
