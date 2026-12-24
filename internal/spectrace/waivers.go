// waivers.go loads the optional structured TOML waiver file. doc.go owns this
// package's doc comment; the blank line below keeps this header out of
// package-doc position.

package spectrace

import (
	"fmt"
	"io/fs"
	"strings"

	"github.com/BurntSushi/toml"
)

// waiverFile is the TOML document:
//
//	[[waiver]]
//	spec_ref = "openspec/specs/lotan/dashboard/spec.md#Lotan fleet dashboard"
//	reason = "external-repo: ..."
type waiverFile struct {
	Waiver []struct {
		SpecRef string `toml:"spec_ref"`
		Reason  string `toml:"reason"`
	} `toml:"waiver"`
}

// loadWaivers reads the waiver file at p. An unreadable, malformed, or
// unknown-key file is an error (exit 2); an entry with an empty spec_ref or
// reason, or a spec_ref listed twice, is an invalid-waiver problem.
func loadWaivers(fsys fs.FS, p string) ([]binding, []problem, error) {
	src, err := fs.ReadFile(fsys, p)
	if err != nil {
		return nil, nil, fmt.Errorf("waiver_file: %w", err)
	}
	var doc waiverFile
	md, err := toml.Decode(string(src), &doc)
	if err != nil {
		return nil, nil, fmt.Errorf("waiver_file %s: %w", p, err)
	}
	if extra := md.Undecoded(); len(extra) > 0 {
		keys := make([]string, len(extra))
		for i, k := range extra {
			keys[i] = k.String()
		}
		return nil, nil, fmt.Errorf("waiver_file %s: unknown keys %s", p, strings.Join(keys, ", "))
	}
	var out []binding
	var problems []problem
	seen := map[string]bool{}
	for i, w := range doc.Waiver {
		ref, reason := strings.TrimSpace(w.SpecRef), strings.TrimSpace(w.Reason)
		bad := func(msg string) {
			problems = append(problems, problem{Rule: RuleInvalidWaiver, File: p, Ref: ref,
				Message: fmt.Sprintf("[[waiver]] #%d: %s", i+1, msg)})
		}
		switch {
		case ref == "":
			bad("spec_ref is empty")
		case reason == "":
			bad("reason is empty; every waiver needs a justification")
		case seen[ref]:
			bad("spec_ref " + ref + " is waived more than once")
		default:
			seen[ref] = true
			out = append(out, binding{Kind: kindWaiver, File: p, Raw: ref, Reason: reason})
		}
	}
	return out, problems, nil
}
