//go:build linux || darwin || netbsd || openbsd || solaris

package heap

import "golang.org/x/sys/unix"

const mapNoReserve = unix.MAP_NORESERVE
