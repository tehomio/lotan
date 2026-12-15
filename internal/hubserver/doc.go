// Package hubserver is lotan-server: the hub that lotan loops register
// with over gRPC (proto package lotan.hub.v1, and the wire-identical legacy
// shachar.hub.v1 for pre-rename loops) and that serves the dashboard
// and its HTTP API on the same port.
//
// The Registry keeps registered clients, their liveness and last state in
// memory only; the Service implements HubService (Register and the Connect
// stream) and relays hub requests and terminal byte streams to a connected
// client; the Server dispatches one listener between gRPC (HTTP/2 without TLS,
// content type application/grpc) and an HTTP mux carrying the JSON API, the
// server-sent event stream, the terminal attach WebSocket and the UI mount.
// The hub has no authentication: it is meant for a trusted LAN.
package hubserver
