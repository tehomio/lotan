package limits

import (
	"time"

	"github.com/tehomio/lotan/internal/process"
)

// systemdRun is the absolute path fakePlatform's Which answers with.
const systemdRun = "/usr/bin/systemd-run"

// fakePlatform returns a Platform whose every seam is an inert no-op, plus the
// *process.RecordingRunner it was wired with so a caller can register responses
// and read back the calls.
//
// Shared on purpose: apply and the read-back get wired into the worker by a
// downstream package, which needs its own fake Platform to test that wiring
// without touching a real syscall, spawning a real systemd-run, or reading the
// real /proc or /sys. Duplicating this builder would risk two fakes drifting
// apart.
//
// EVERY seam is defaulted here on purpose. A test overrides one by assigning
// a field on the returned value:
//
//	platform, runner := fakePlatform()
//	platform.OnlineCPUs = func() ([]int, error) { return []int{0, 1}, nil }
//
// so a caller never has to touch this file to add a case. The runner comes back
// beside the Platform rather than being fished out of the interface field,
// because Platform.Run is a process.Runner and a caller that wants Calls would
// otherwise have to type-assert it.
func fakePlatform() (Platform, *process.RecordingRunner) {
	runner := &process.RecordingRunner{}
	return Platform{
		SetAffinity: func(cpus []int) error { return nil },
		// nice returns the resulting ABSOLUTE niceness; a fresh process's
		// first call returns the increment itself, so echoing the argument is
		// the realistic default rather than zero.
		SetNice:    func(increment int) (int, error) { return increment, nil },
		OnlineCPUs: func() ([]int, error) { return []int{}, nil },
		Run:        runner,
		Which:      func(name string) (string, error) { return systemdRun, nil },
		ReadCgroup: func(pid int, unit string) map[string]string { return map[string]string{} },
		Sleep:      func(d time.Duration) {},
	}, runner
}
