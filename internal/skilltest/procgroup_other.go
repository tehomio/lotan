//go:build !unix

package skilltest

import "os/exec"

// isolate keeps the default cancel, which kills only the script itself:
// process groups are not portable off unix.
func isolate(*exec.Cmd) {}

func teardown(int) {}
