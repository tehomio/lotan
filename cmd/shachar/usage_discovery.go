package main

import usageclient "github.com/tehomio/lotan/internal/usage"

// providerPresent is the discovery rule for the auth_keys provider at index i
// whose effective rotation rot is known, given the pass's accepted generation
// and its readings (accepted nil when the pass accepted none) and the
// provider's previous eligibility prev. It is pure: no auth store, no
// snapshot field beyond the accepted readings, no I/O.
//
// The primary (i == 0) is always present. A known empty rotation is
// undiscovered. A rotation that is the family's base login alone is
// discovered only while the accepted generation reads that login as
// available; with no accepted generation it keeps prev. Any other known,
// nonempty rotation is discovered.
func providerPresent(i int, rot usageclient.Rotation, accepted *acceptedGeneration,
	readings map[memberKey]usageclient.Observation, prev bool,
) bool {
	switch {
	case i == 0:
		return true
	case len(rot.Members) == 0:
		return false
	case !baseOnly(rot):
		return true
	case accepted == nil:
		return prev
	}
	o, ok := readings[memberKey{provider: string(rot.Provider), account: string(rot.Provider)}]
	return ok && o.Status != usageclient.StatusUnavailable
}

// baseOnly reports whether rot is exactly its family's base login: one member
// whose label and Pi selector are both the family's provider id.
func baseOnly(rot usageclient.Rotation) bool {
	base := usageclient.MemberID{AccountID: string(rot.Provider), PiProvider: string(rot.Provider)}
	return len(rot.Members) == 1 && rot.Members[0] == base
}
