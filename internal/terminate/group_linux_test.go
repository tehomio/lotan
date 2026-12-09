//go:build linux

// Real-process and seam tests for Group through OpenPID's pidfd handle. The only processes
// signalled for real are children these tests start (each bounded by a 60s sleep and killed in
// cleanup). A child that must lead its own group gets Setpgid; the one that must not shares the
// test binary's group, so the tests never put a group signal anywhere near the caller's group:
// where Group is expected to refuse, groupKill is swapped for a recorder that does not forward.
package terminate

import (
	"bufio"
	"errors"
	"fmt"
	"math"
	"os"
	"os/exec"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

// startLeader starts `sleep 60` as the leader of its own new process group. Cleanup kills the
// whole group, so no child outlives the test.
func startLeader(t *testing.T) *exec.Cmd {
	t.Helper()
	cmd := exec.Command("sleep", "60")
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL); _ = cmd.Process.Kill(); _ = cmd.Wait() })
	return cmd
}

// swapGroupSeams replaces getpgid, groupKill and the pidfd seams with recorders that append to
// one shared log and forward nothing; pidfd_open yields fd 77.
func swapGroupSeams(t *testing.T, pgid func(int) (int, error), pidfdSignalErr error) *[]string {
	t.Helper()
	oOpen, oSend, oClose, oGetpgid, oGroupKill := pidfdOpen, pidfdSendSignal, pidfdClose, getpgid, groupKill
	t.Cleanup(func() {
		pidfdOpen, pidfdSendSignal, pidfdClose, getpgid, groupKill = oOpen, oSend, oClose, oGetpgid, oGroupKill
	})
	log := &[]string{}
	rec := func(format string, args ...any) { *log = append(*log, fmt.Sprintf(format, args...)) }
	pidfdOpen = func(pid, _ int) (int, error) { rec("open %d", pid); return 77, nil }
	pidfdSendSignal = func(fd int, sig unix.Signal, _ *unix.Siginfo, _ int) error {
		rec("pidfd_send_signal %d %d", fd, int(sig))
		return pidfdSignalErr
	}
	pidfdClose = func(fd int) error { rec("close %d", fd); return nil }
	getpgid = func(pid int) (int, error) { rec("getpgid %d", pid); return pgid(pid) }
	groupKill = func(pid int, sig syscall.Signal) error { rec("kill %d %d", pid, int(sig)); return nil }
	return log
}

func openPIDGroup(t *testing.T, pid int) GroupSignaller {
	t.Helper()
	p, err := OpenPID(pid)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = p.Close() })
	g, ok := p.(GroupSignaller)
	if !ok {
		t.Fatalf("OpenPID handle %T does not implement GroupSignaller", p)
	}
	return g
}

func TestGroupARealLeaderIsSentSIGTERMThroughItsPidfd(t *testing.T) {
	cmd := startLeader(t)
	g := openPIDGroup(t, cmd.Process.Pid)
	if leads, err := g.LeadsGroup(); err != nil || !leads {
		t.Fatalf("LeadsGroup = %v, %v; want true, nil", leads, err)
	}
	pid := int64(cmd.Process.Pid)
	out := Group(&pid, "terminal_9", OpenPID, alwaysTied)
	want := Outcome{OK: true, Reason: "sent SIGTERM to wrapper " + strconv.FormatInt(pid, 10) + "'s process group"}
	if out != want {
		t.Fatalf("outcome = %+v, want %+v", out, want)
	}
	waitSignaled(t, cmd)
}

// The whole group is signalled, not just its leader: a grandchild in the leader's group dies too.
func TestGroupARealSignalReachesAMemberOfTheLeadersGroup(t *testing.T) {
	cmd := exec.Command("sh", "-c", "sleep 60 & echo $!; wait")
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL); _ = cmd.Process.Kill(); _ = cmd.Wait() })
	line, err := bufio.NewReader(stdout).ReadString('\n')
	if err != nil {
		t.Fatal(err)
	}
	member, err := strconv.Atoi(strings.TrimSpace(line))
	if err != nil {
		t.Fatalf("grandchild pid %q: %v", line, err)
	}
	if pgid, err := unix.Getpgid(member); err != nil || pgid != cmd.Process.Pid {
		t.Fatalf("fixture: grandchild pgid = %d, %v; want the leader's %d", pgid, err, cmd.Process.Pid)
	}
	pid := int64(cmd.Process.Pid)
	if out := Group(&pid, "terminal_9", OpenPID, alwaysTied); !out.OK {
		t.Fatalf("outcome = %+v", out)
	}
	waitSignaled(t, cmd)
	deadline := time.Now().Add(10 * time.Second)
	for !processGone(member) {
		if time.Now().After(deadline) {
			t.Fatalf("group member %d survived SIGTERM to its group", member)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// processGone reports whether pid no longer exists or is a zombie awaiting reaping by its adopter.
func processGone(pid int) bool {
	raw, err := os.ReadFile(fmt.Sprintf("/proc/%d/stat", pid))
	if err != nil {
		return true
	}
	stat := string(raw)
	i := strings.LastIndex(stat, ")")
	return i < 0 || len(stat) < i+3 || stat[i+2] == 'Z' || stat[i+2] == 'X'
}

// The guard that stops Group from ever signalling the caller's own group: a tied child that
// shares the test's group is NOT a leader, so Group refuses it and nothing is signalled.
func TestGroupARealNonLeaderIsRefusedAndNotSignalled(t *testing.T) {
	cmd := startSleeper(t) // no Setpgid: shares this test binary's process group
	pid := cmd.Process.Pid
	if pgid, err := unix.Getpgid(pid); err != nil || pgid == pid {
		t.Fatalf("fixture: child pgid = %d, %v; want the parent's group, not its own pid %d", pgid, err, pid)
	}
	g := openPIDGroup(t, pid)
	if leads, err := g.LeadsGroup(); err != nil || leads {
		t.Fatalf("LeadsGroup = %v, %v; want false, nil", leads, err)
	}
	oGroupKill := groupKill
	var forwarded []int
	groupKill = func(p int, sig syscall.Signal) error { forwarded = append(forwarded, p); return nil }
	t.Cleanup(func() { groupKill = oGroupKill })

	id := int64(pid)
	out := Group(&id, "terminal_9", OpenPID, alwaysTied)
	want := Outcome{OK: false, Reason: fmt.Sprintf("wrapper %d does not lead its own process group", pid)}
	if out != want {
		t.Fatalf("outcome = %+v, want %+v", out, want)
	}
	if len(forwarded) != 0 {
		t.Fatalf("groupKill called with %v, want never", forwarded)
	}
	assertChildRunning(t, cmd)
}

// assertChildRunning proves the child was not signalled. Signal 0 succeeds on a zombie, which is
// what a SIGTERMed, unreaped child is, so after a settle delay read the kernel's state instead.
func assertChildRunning(t *testing.T, cmd *exec.Cmd) {
	t.Helper()
	time.Sleep(200 * time.Millisecond)
	if processGone(cmd.Process.Pid) {
		t.Fatal("child was signalled or is gone, want alive")
	}
}

func TestGroupARealPidfdSurvivesTheLeaderDyingDuringTheTieCheck(t *testing.T) {
	cmd := startLeader(t)
	pid := int64(cmd.Process.Pid)
	out := Group(&pid, "terminal_9", OpenPID, func(int64, string) error { killAndReap(cmd); return nil })
	want := Outcome{OK: false, Reason: "wrapper " + strconv.FormatInt(pid, 10) + " is already gone"}
	if out != want {
		t.Fatalf("outcome = %+v, want %+v", out, want)
	}
}

func TestPidfdLeadsGroupConfirmsLivenessAfterGetpgid(t *testing.T) {
	log := swapGroupSeams(t, func(pid int) (int, error) { return pid, nil }, nil)
	leads, err := openPIDGroup(t, 4242).LeadsGroup()
	if err != nil || !leads {
		t.Fatalf("LeadsGroup = %v, %v", leads, err)
	}
	if want := []string{"open 4242", "getpgid 4242", "pidfd_send_signal 77 0"}; !slices.Equal(*log, want) {
		t.Fatalf("seam calls = %q, want %q (getpgid, THEN the pidfd liveness signal)", *log, want)
	}
}

// getpgid answered for a pid whose pinned process is gone (the number may be reused): the answer
// is discarded and the group is never signalled.
func TestPidfdLeadsGroupReportsESRCHWhenThePinnedProcessIsGoneAfterGetpgid(t *testing.T) {
	log := swapGroupSeams(t, func(pid int) (int, error) { return pid, nil }, unix.ESRCH)
	leads, err := openPIDGroup(t, 4242).LeadsGroup()
	if !errors.Is(err, syscall.ESRCH) || leads {
		t.Fatalf("LeadsGroup = %v, %v; want false, ESRCH", leads, err)
	}
	if slices.ContainsFunc(*log, func(s string) bool { return strings.HasPrefix(s, "kill") }) {
		t.Fatalf("seam calls = %q, want no kill", *log)
	}
}

func TestPidfdLeadsGroupPassesGetpgidErrorsThroughWithoutTheLivenessSignal(t *testing.T) {
	log := swapGroupSeams(t, func(int) (int, error) { return 0, unix.EPERM }, nil)
	if _, err := openPIDGroup(t, 4242).LeadsGroup(); !errors.Is(err, syscall.EPERM) {
		t.Fatalf("LeadsGroup err = %v, want EPERM", err)
	}
	if want := []string{"open 4242", "getpgid 4242"}; !slices.Equal(*log, want) {
		t.Fatalf("seam calls = %q, want %q", *log, want)
	}
}

func TestPidfdSignalGroupReconfirmsLivenessRightBeforeTheKill(t *testing.T) {
	log := swapGroupSeams(t, func(pid int) (int, error) { return pid, nil }, nil)
	if err := openPIDGroup(t, 4242).SignalGroup(syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	want := []string{"open 4242", "pidfd_send_signal 77 0", "kill -4242 " + strconv.Itoa(int(syscall.SIGTERM))}
	if !slices.Equal(*log, want) {
		t.Fatalf("seam calls = %q, want %q", *log, want)
	}
}

func TestPidfdSignalGroupDoesNotKillWhenThePinnedProcessIsGone(t *testing.T) {
	log := swapGroupSeams(t, func(pid int) (int, error) { return pid, nil }, unix.ESRCH)
	if err := openPIDGroup(t, 4242).SignalGroup(syscall.SIGTERM); !errors.Is(err, syscall.ESRCH) {
		t.Fatalf("SignalGroup = %v, want ESRCH", err)
	}
	if want := []string{"open 4242", "pidfd_send_signal 77 0"}; !slices.Equal(*log, want) {
		t.Fatalf("seam calls = %q, want %q", *log, want)
	}
}

// kill(0) is the caller's group and kill(-1) is everything, and a pid above MaxInt32 is truncated
// by the kernel into one of them: such a pid never reaches groupKill, and is refused before even
// the liveness signal.
func TestPidfdSignalGroupRefusesPidsOutsideTheKernelRange(t *testing.T) {
	for _, pid := range []int{1, 0, -1, math.MaxInt32 + 1, 1 << 32} {
		t.Run(strconv.Itoa(pid), func(t *testing.T) {
			log := swapGroupSeams(t, func(p int) (int, error) { return p, nil }, nil)
			g := pidfdProcess{fd: 77, pid: pid}
			if err := g.SignalGroup(syscall.SIGTERM); !errors.Is(err, syscall.EINVAL) {
				t.Fatalf("SignalGroup = %v, want EINVAL", err)
			}
			if len(*log) != 0 {
				t.Fatalf("seam calls = %q, want none", *log)
			}
		})
	}
}

// Fixture honesty for the row above: the same handle with a pid above 1 does reach groupKill.
func TestPidfdSignalGroupReachesGroupKillForPidsAboveOne(t *testing.T) {
	log := swapGroupSeams(t, func(p int) (int, error) { return p, nil }, nil)
	if err := (pidfdProcess{fd: 77, pid: 2}).SignalGroup(syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(*log, "kill -2 "+strconv.Itoa(int(syscall.SIGTERM))) {
		t.Fatalf("seam calls = %q, want a kill of -2", *log)
	}
}

// End to end through the pidfd seams: open, getpgid, liveness, liveness, kill(-pid), close, in that order.
func TestGroupThroughThePidfdSeamsKillsTheNegatedPidAfterTwoLivenessChecks(t *testing.T) {
	log := swapGroupSeams(t, func(pid int) (int, error) { return pid, nil }, nil)
	pid := int64(4242)
	out := Group(&pid, "terminal_9", OpenPID, alwaysTied)
	if want := (Outcome{OK: true, Reason: "sent SIGTERM to wrapper 4242's process group"}); out != want {
		t.Fatalf("outcome = %+v, want %+v", out, want)
	}
	want := []string{
		"open 4242", "getpgid 4242", "pidfd_send_signal 77 0", "pidfd_send_signal 77 0",
		"kill -4242 " + strconv.Itoa(int(syscall.SIGTERM)), "close 77",
	}
	if !slices.Equal(*log, want) {
		t.Fatalf("seam calls = %q, want %q", *log, want)
	}
}

// OpenPID's unpinned fallback (pidfd unavailable) carries no group capability: a group signal
// would be pid-addressed with nothing pinning the leader, so Group refuses it.
func TestGroupRefusesOpenPIDsUnpinnedFallback(t *testing.T) {
	for _, errno := range []syscall.Errno{unix.ENOSYS, unix.EPERM} {
		t.Run(errno.Error(), func(t *testing.T) {
			kills, _ := swapSeams(t, errno)
			var groupKills []int
			oGetpgid, oGroupKill := getpgid, groupKill
			getpgid = func(pid int) (int, error) { return pid, nil }
			groupKill = func(pid int, _ syscall.Signal) error { groupKills = append(groupKills, pid); return nil }
			t.Cleanup(func() { getpgid, groupKill = oGetpgid, oGroupKill })

			pid := int64(4242)
			out := Group(&pid, "terminal_9", OpenPID, alwaysTied)
			want := Outcome{OK: false, Reason: "wrapper 4242's handle cannot signal a process group"}
			if out != want {
				t.Fatalf("outcome = %+v, want %+v", out, want)
			}
			if len(*kills) != 0 || len(groupKills) != 0 {
				t.Fatalf("fallbackKill=%v groupKill=%v, want neither", *kills, groupKills)
			}
		})
	}
}
