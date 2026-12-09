package main

import (
	"github.com/spf13/pflag"

	"github.com/tehomio/lotan/internal/install"
)

// scopeFlagUsage is the one help string for the --user toggle that init,
// update and verify share: addScopeFlag registers it and each command's
// usage prints it, so they cannot drift. It names no verb, because init and
// update write the scope while verify only checks it.
const scopeFlagUsage = "act on the user-level install (~/.shachar + ~/.beads/formulas) instead of the repo-local one (<repo>/.shachar + <repo>/.beads/formulas)"

// addScopeFlag registers the --user scope toggle shared by init, update and verify.
func addScopeFlag(fs *pflag.FlagSet) *bool {
	return fs.Bool("user", false, scopeFlagUsage)
}

// resolveInstallTargets is the ONE place the cmd layer turns options + --user
// into install Targets. init, verify and update call it.
// It discovers the
// repository once and resolves both scopes from that one discovery: target is
// the scope --user selects, repo is always the repo-local scope (equal to
// target without --user). verify uses repo for its shadow notes, which name
// the repo-local formulas bd loads ahead of a user-scope install.
func resolveInstallTargets(opts options, user bool) (target, repo install.Target, err error) {
	root, err := discoverRepo(opts.repo)
	if err != nil {
		return install.Target{}, install.Target{}, err
	}
	var resolved [2]install.Target
	for i, u := range [2]bool{user, false} {
		if resolved[i], err = install.Resolve(u, root); err != nil {
			return install.Target{}, install.Target{}, err
		}
	}
	return resolved[0], resolved[1], nil
}
