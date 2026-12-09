//go:build linux

package terminate

import (
	"errors"
	"fmt"
	"os/exec"
	"slices"
	"strconv"
	"syscall"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

// startSleeper starts a child the test owns; every real signal in this file targets only it.
func startSleeper(t *testing.T) *exec.Cmd {
	t.Helper()
	cmd := exec.Command("sleep", "60")
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cmd.Process.Kill(); _ = cmd.Wait() })
	return cmd
}

// waitSignaled waits for cmd and asserts it died of SIGTERM within 10s.
func waitSignaled(t *testing.T, cmd *exec.Cmd) {
	t.Helper()
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("child exited successfully; want SIGTERM")
		}
	case <-time.After(10 * time.Second):
		t.Fatal("child did not exit after SIGTERM")
	}
	ws, ok := cmd.ProcessState.Sys().(syscall.WaitStatus)
	if !ok || !ws.Signaled() || ws.Signal() != syscall.SIGTERM {
		t.Fatalf("child state = %v, want terminated by SIGTERM", cmd.ProcessState)
	}
}

func killAndReap(cmd *exec.Cmd) {
	_ = cmd.Process.Kill()
	_ = cmd.Wait()
}

func TestOpenPIDSignalsTheOpenedProcess(t *testing.T) {
	cmd := startSleeper(t)
	p, err := OpenPID(cmd.Process.Pid)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := p.Close(); err != nil {
			t.Errorf("I/O: %v", err)
		}
	}()
	if err := p.Signal(syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	waitSignaled(t, cmd)
}

// Real-process smoke (not proof of pinning, see the seam test below): a reaped pid's handle
// refuses to signal.
func TestOpenPIDHandleRefusesToSignalAfterTheProcessIsReaped(t *testing.T) {
	cmd := startSleeper(t)
	p, err := OpenPID(cmd.Process.Pid)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := p.Close(); err != nil {
			t.Errorf("I/O: %v", err)
		}
	}()
	killAndReap(cmd)
	if err := p.Signal(syscall.SIGTERM); !errors.Is(err, syscall.ESRCH) {
		t.Fatalf("Signal after reap = %v, want ESRCH", err)
	}
}

func TestOpenPIDOfANonexistentPidIsESRCH(t *testing.T) {
	if _, err := OpenPID(1 << 30); !errors.Is(err, syscall.ESRCH) {
		t.Fatalf("OpenPID(1<<30) = %v, want ESRCH", err)
	}
}

// TOCTOU through ReleasePane with the REAL OpenPID: the process dies between the open and the
// tie's answer. Real-process smoke only: after a reap, kill(pid) also reports ESRCH unless the
// pid number was reused, so this cannot tell a pidfd from a pid-addressed kill; the seam test
// TestReleasePanePinsThroughThePidfdNotThePid is what proves the pinning.
func TestReleasePaneARealPidfdSurvivesTheWrapperDyingDuringTheTieCheck(t *testing.T) {
	cmd := startSleeper(t)
	pid := int64(cmd.Process.Pid)
	closer := &fakeCloser{}
	out, err := ReleasePane(closer, newFakeSnapshot("terminal_9"), "terminal_9", &pid, ReleaseOptions{
		Tied: func(int64, string) error { killAndReap(cmd); return nil },
	})
	if err != nil || out == nil {
		t.Fatalf("outcome=%v err=%v", out, err)
	}
	want := Outcome{OK: false, Reason: "wrapper " + strconv.FormatInt(pid, 10) + " is already gone"}
	if *out != want {
		t.Fatalf("outcome = %+v, want %+v", *out, want)
	}
	if len(closer.closed) != 1 {
		t.Fatalf("closed = %v", closer.closed)
	}
}

// Fixture honesty for the test above: without the kill the same setup delivers SIGTERM.
func TestReleasePaneARealPidfdSignalsATiedWrapper(t *testing.T) {
	cmd := startSleeper(t)
	pid := int64(cmd.Process.Pid)
	closer := &fakeCloser{}
	out, err := ReleasePane(closer, newFakeSnapshot("terminal_9"), "terminal_9", &pid, ReleaseOptions{
		Tied: func(int64, string) error { return nil },
	})
	if err != nil || out == nil {
		t.Fatalf("outcome=%v err=%v", out, err)
	}
	want := Outcome{OK: true, Reason: "sent SIGTERM to wrapper " + strconv.FormatInt(pid, 10)}
	if *out != want {
		t.Fatalf("outcome = %+v, want %+v", *out, want)
	}
	if len(closer.closed) != 0 {
		t.Fatalf("closed = %v", closer.closed)
	}
	waitSignaled(t, cmd)
}

type killCall struct {
	pid int
	sig syscall.Signal
}

// swapSeams replaces the pidfd seams for one test; pidfdSendSignal records any use.
func swapSeams(t *testing.T, openErr error) (kills *[]killCall, pidfdSignals *int) {
	t.Helper()
	oOpen, oSend, oClose, oKill := pidfdOpen, pidfdSendSignal, pidfdClose, fallbackKill
	kills, pidfdSignals = &[]killCall{}, new(int)
	pidfdOpen = func(int, int) (int, error) { return -1, openErr }
	pidfdSendSignal = func(int, unix.Signal, *unix.Siginfo, int) error { *pidfdSignals++; return nil }
	pidfdClose = func(int) error { return nil }
	fallbackKill = func(pid int, sig syscall.Signal) error {
		*kills = append(*kills, killCall{pid, sig})
		return nil
	}
	t.Cleanup(func() { pidfdOpen, pidfdSendSignal, pidfdClose, fallbackKill = oOpen, oSend, oClose, oKill })
	return kills, pidfdSignals
}

func TestOpenPIDFallsBackToAPidAddressedKillWhenPidfdIsUnavailable(t *testing.T) {
	for _, errno := range []syscall.Errno{unix.ENOSYS, unix.EPERM} {
		t.Run(errno.Error(), func(t *testing.T) {
			kills, pidfdSignals := swapSeams(t, errno)
			p, err := OpenPID(4242)
			if err != nil {
				t.Fatal(err)
			}
			if err := p.Signal(syscall.SIGTERM); err != nil {
				t.Fatal(err)
			}
			if len(*kills) != 1 || (*kills)[0] != (killCall{4242, syscall.SIGTERM}) {
				t.Fatalf("kills = %v", *kills)
			}
			if *pidfdSignals != 0 {
				t.Fatalf("pidfd signal used %d times in the fallback", *pidfdSignals)
			}
			u, ok := p.(unpinnedProcess)
			if !ok || u.unpinnedNote() != "pidfd_open: "+errno.Error() {
				t.Fatalf("fallback handle %T is not marked unpinned with its errno", p)
			}
			if err := p.Close(); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestOpenPIDDoesNotFallBackOnOtherErrors(t *testing.T) {
	kills, _ := swapSeams(t, unix.EINVAL)
	p, err := OpenPID(4242)
	if !errors.Is(err, unix.EINVAL) || p != nil {
		t.Fatalf("OpenPID = %v, %v; want nil, EINVAL", p, err)
	}
	if len(*kills) != 0 {
		t.Fatalf("kills = %v", *kills)
	}
}

// A nil OpenProcess resolves to OpenPID (observed through its fallback seam), and the fallback
// is not silent: the Outcome names the unpinned path and the errno that forced it.
func TestReleasePaneNilOpenProcessResolvesToOpenPID(t *testing.T) {
	kills, _ := swapSeams(t, unix.ENOSYS)
	pid := int64(4242)
	out, err := ReleasePane(&fakeCloser{}, newFakeSnapshot("terminal_9"), "terminal_9", &pid, ReleaseOptions{Tied: alwaysTied})
	if err != nil || out == nil || !out.OK {
		t.Fatalf("outcome=%v err=%v", out, err)
	}
	if want := "sent SIGTERM to wrapper 4242 (unpinned: pidfd_open: " + unix.ENOSYS.Error() + ")"; out.Reason != want {
		t.Fatalf("reason = %q, want %q", out.Reason, want)
	}
	if len(*kills) != 1 || (*kills)[0] != (killCall{4242, syscall.SIGTERM}) {
		t.Fatalf("kills = %v", *kills)
	}
}

// A pinned pidfd handle carries no unpinned note.
func TestOpenPIDAPinnedHandleIsNotMarkedUnpinned(t *testing.T) {
	recordSeams(t)
	p, err := OpenPID(4242)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := p.(unpinnedProcess); ok {
		t.Fatalf("pidfd handle %T is marked unpinned", p)
	}
}

// PINNING (seam-level): the signal goes to the fd pidfd_open returned, never to the pid, and the
// handle is closed exactly once. Fails if OpenPID stops pinning or the handle signals by pid.
func TestReleasePanePinsThroughThePidfdNotThePid(t *testing.T) {
	log := recordSeams(t)
	pid := int64(4242)
	out, err := ReleasePane(&fakeCloser{}, newFakeSnapshot("terminal_9"), "terminal_9", &pid, ReleaseOptions{Tied: alwaysTied})
	if err != nil || out == nil || !out.OK {
		t.Fatalf("outcome=%v err=%v", out, err)
	}
	// Exactly one open of the pid, one SIGTERM and one close, all on fd 77; no pid-addressed kill.
	want := []string{"open 4242", "pidfd_send_signal 77 " + strconv.Itoa(int(unix.SIGTERM)), "close 77"}
	if !slices.Equal(*log, want) {
		t.Fatalf("seam calls = %q, want %q", *log, want)
	}
}

// recordSeams installs fake pidfd seams (open yields fd 77) that append each call to the returned log.
func recordSeams(t *testing.T) *[]string {
	t.Helper()
	oOpen, oSend, oClose, oKill := pidfdOpen, pidfdSendSignal, pidfdClose, fallbackKill
	t.Cleanup(func() { pidfdOpen, pidfdSendSignal, pidfdClose, fallbackKill = oOpen, oSend, oClose, oKill })
	log := &[]string{}
	rec := func(format string, args ...any) { *log = append(*log, fmt.Sprintf(format, args...)) }
	pidfdOpen = func(pid, _ int) (int, error) { rec("open %d", pid); return 77, nil }
	pidfdSendSignal = func(fd int, sig unix.Signal, _ *unix.Siginfo, _ int) error {
		rec("pidfd_send_signal %d %d", fd, int(sig))
		return nil
	}
	pidfdClose = func(fd int) error { rec("close %d", fd); return nil }
	fallbackKill = func(pid int, sig syscall.Signal) error { rec("kill %d %d", pid, int(sig)); return nil }
	return log
}
