// Package hubclient is a lotan loop's connection to the lotan-server hub
// (proto package lotan.hub.v1, falling back to the legacy shachar.hub.v1 a
// pre-rename hub serves; see internal/hubserver for the other half).
//
// Run registers the loop, opens the Connect stream with a Hello, heartbeats
// at the interval the hub announced, pushes the repository state (the
// internal/webview board plus the beads closed this session) whenever it
// changes, and answers the hub's Requests with Replies: backlog search,
// answering a run's question, requesting Research, and the hc terminal
// requests (list, start, kill, remove, attach) relayed to the local
// herdr-core daemon through internal/hcrpc. An attached terminal's bytes,
// resizes and close are relayed between the Connect stream and the hc attach
// stream, and a change in hc's terminal set is announced with
// TerminalsChanged.
//
// The hub is best effort. Run never returns before its context ends and
// never blocks its caller's work: an unreachable hub costs one warning per
// outage and a reconnect with capped exponential backoff, and AutoStart can
// launch a local shachar-server, detached, when the address is loopback. The
// hub has no authentication; it is meant for a trusted LAN.
//
// The only journal writes are the two the retired `shachar web` console made:
// an input.answered for an answer and a research.requested for a Research
// request, both with actor human.
package hubclient
