// Package hubforge is lotan-server's pure-Go GitHub REST client: the forge
// access the hub needs without a gh binary, a shell or a bare-mirror clone.
//
// It has two halves. auth.go holds the TokenSources, one per credential mode:
// a GitHub App (an RS256 JWT minted from private_key_file, exchanged for a
// cached installation token), a token_file re-read on every call, and a
// token_env re-read on every call. client.go holds the Client, built by New
// from a Config, which speaks the REST endpoints behind three consumers:
//
//   - hubserver.PullRequests (Client.PullRequests), which lists open pull
//     requests and merges one after the release-train gate allows it;
//   - supervisorforge.Client (Client.SupervisorClient), the supervisor's write
//     boundary: merge, title and body edits, close and reopen, the changed
//     files, and release view and asset download;
//   - forge.Forge (Client.ForgeFor), the scheduler's read view that
//     hubcloseout.Runner drives.
//
// The package reaches the network only through internal/netutil's HTTP client,
// so proxies and private CAs work as they do everywhere else, and a redirect
// is never followed with credentials attached. New does no network and no
// key-file I/O; key and token files are opened (symlink-friendly, so a
// Kubernetes Secret rotation is picked up) on every mint or call.
//
// Secrets never leave the package: every error is scrubbed of the exact
// token, JWT, PEM blocks, GitHub token shapes, Authorization headers and
// terminal control sequences.
//
// Boundaries: internal/scheduler must never import this package
// (boundary_test.go), and CI is read from Actions runs and combined commit
// statuses only, never from a field a fine-grained token cannot read.
// internal/forge keeps NO MERGE BY DESIGN; the merge lives here, on the
// supervisor side, and always carries the head SHA the caller verified.
package hubforge
