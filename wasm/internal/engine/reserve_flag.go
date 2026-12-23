//go:build (linux || darwin || netbsd || openbsd) && (amd64 || arm64 || riscv64 || ppc64le || s390x || loong64 || 386 || arm)

package engine

import "golang.org/x/sys/unix"

// mapNoReserve has a reservation set no swap space aside (reserve).
const mapNoReserve = unix.MAP_NORESERVE
