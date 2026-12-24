// The identity of the process that journalled a run.claimed, so phase 1.6
// (unspawned.go) hands back only a claim whose starting process is gone.
//
// The blank line below keeps this header out of package-doc position:
// scheduler.go owns this package's doc comment. See "Package doc comments"
// in docs/scheduler-go-internals.md.

package scheduler

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"strconv"
	"strings"
	"syscall"

	"github.com/tehomio/lotan/internal/events"
)

// claimerToken is this process image's random identity. A re-exec (`lotan
// drain restart`, an update) keeps the pid and its start time but draws a new
// token, which is how a claim the previous image stranded is told from one
// this image is starting.
var claimerToken = func() string {
	b := make([]byte, 16)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}()

// claimerStamp is the run.claimed data identifying this process as the
// claimer.
func claimerStamp() map[string]any {
	stamp := map[string]any{
		events.RunClaimedClaimerPIDKey:   os.Getpid(),
		events.RunClaimedClaimerTokenKey: claimerToken,
	}
	if start := processStart(os.Getpid()); start != "" {
		stamp[events.RunClaimedClaimerStartKey] = start
	}
	return stamp
}

// claimerAlive reports whether the process that journalled claimed (a
// run.claimed's data) may still be starting the run: it is this very process
// image, or another process with the recorded pid is alive and — where its
// start can be read — is the same process that claimed. A claim recorded
// before the claimer was stamped, by an earlier image of this process, or by
// a process that is gone is not alive.
func claimerAlive(claimed map[string]any) bool {
	pid := intOf(claimed[events.RunClaimedClaimerPIDKey])
	token, _ := claimed[events.RunClaimedClaimerTokenKey].(string)
	if pid <= 1 || token == "" {
		return false
	}
	if pid == os.Getpid() {
		return token == claimerToken
	}
	if err := syscall.Kill(pid, 0); err != nil && !errors.Is(err, syscall.EPERM) {
		return false
	}
	recorded, _ := claimed[events.RunClaimedClaimerStartKey].(string)
	current := processStart(pid)
	// A recycled pid (after a reboot, or a wraparound) is a different start.
	return recorded == "" || current == "" || recorded == current
}

// processStart is pid's boot id and start time on Linux, which together
// name one process across pid reuse and reboots; "" where /proc cannot say.
func processStart(pid int) string {
	stat, err := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/stat")
	if err != nil {
		return ""
	}
	// The command name is parenthesised and may hold spaces: the fields
	// after its closing paren start at field 3 (state); starttime is 22.
	end := strings.LastIndexByte(string(stat), ')')
	if end < 0 {
		return ""
	}
	fields := strings.Fields(string(stat[end+1:]))
	if len(fields) < 20 {
		return ""
	}
	boot, _ := os.ReadFile("/proc/sys/kernel/random/boot_id")
	return strings.TrimSpace(string(boot)) + "/" + fields[19]
}

// intOf reads a journalled integer (a json.Number, a float64 from a plain
// decode, or an int as recorded in-process); 0 when absent or unreadable.
func intOf(v any) int {
	switch t := v.(type) {
	case json.Number:
		n, _ := t.Int64()
		return int(n)
	case float64:
		return int(t)
	case int:
		return t
	}
	return 0
}
