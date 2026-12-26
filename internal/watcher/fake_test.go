package watcher_test

import (
	"context"
	"net/netip"

	"github.com/tehomio/lotan/internal/watcher"
)

type stubPlugin struct {
	name       string
	runnerOnly bool
}

func (s stubPlugin) Name() string     { return s.name }
func (s stubPlugin) RunnerOnly() bool { return s.runnerOnly }
func (s stubPlugin) Probe(context.Context, watcher.ProbeRequest) (watcher.ProbeResult, error) {
	return watcher.ProbeResult{Status: watcher.StatusOK, Summary: "ok"}, nil
}
func (s stubPlugin) QueryChanges(context.Context, watcher.ChangeQueryRequest) (watcher.ChangeQueryResult, error) {
	return watcher.ChangeQueryResult{Summary: "ok"}, nil
}

type fakeHostResolver struct {
	ips []netip.Addr
}

func (f fakeHostResolver) LookupNetIP(context.Context, string, string) ([]netip.Addr, error) {
	return f.ips, nil
}
