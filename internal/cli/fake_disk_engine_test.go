package cli

import (
	"context"
	"testing"

	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/disk"
)

// fakeDiskEngine stands in for *disk.Manager behind the command's own
// interface and records how it was driven.
type fakeDiskEngine struct {
	inspect    disk.InspectReport
	inspectErr error
	gc         disk.GCReport
	gcErr      error

	inspectCalls int
	gcCalls      []disk.GCOptions
}

func (f *fakeDiskEngine) Inspect(context.Context) (disk.InspectReport, error) {
	f.inspectCalls++
	return f.inspect, f.inspectErr
}

func (f *fakeDiskEngine) GC(_ context.Context, opts disk.GCOptions) (disk.GCReport, error) {
	f.gcCalls = append(f.gcCalls, opts)
	return f.gc, f.gcErr
}

// swapDiskEngine installs fake behind newDiskEngine and restores the seam
// when the test ends.
func swapDiskEngine(t *testing.T, fake *fakeDiskEngine) {
	t.Helper()
	previous := newDiskEngine
	t.Cleanup(func() { newDiskEngine = previous })
	newDiskEngine = func(config.Config) diskEngine { return fake }
}

// swapStatusDiskProbe pins what `status` reports for the disk and restores
// the seam when the test ends.
func swapStatusDiskProbe(t *testing.T, snapshot statusDisk) {
	t.Helper()
	previous := statusDiskProbe
	t.Cleanup(func() { statusDiskProbe = previous })
	statusDiskProbe = func(config.Config) statusDisk { return snapshot }
}
