package main

import "golang.org/x/sys/unix"

// ioctlReadTermios is the termios read request isTerminal issues (as golang.org/x/term).
const ioctlReadTermios = unix.TCGETS
