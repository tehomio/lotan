//go:build darwin || dragonfly || freebsd || netbsd || openbsd

package main

import "golang.org/x/sys/unix"

// ioctlReadTermios is the termios read request isTerminal issues (as golang.org/x/term).
const ioctlReadTermios = unix.TIOCGETA
