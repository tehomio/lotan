// Package hubpb holds the Go code generated from proto package
// shachar.hub.v1 (proto/shachar/hub/v1): the HubService gRPC
// client and server and the hub's HTTP JSON bodies.
//
// The *.pb.go files are generated, never committed: `mise run go:generate`
// (go generate ./...) runs the directive below with buf, and the release
// build runs it too. In a fresh checkout without generation this package is
// empty and every importer fails to compile.
package hubpb

//go:generate sh -c "cd ../.. && buf generate --template internal/hubpb/buf.gen.yaml --path proto/shachar/hub/v1"
