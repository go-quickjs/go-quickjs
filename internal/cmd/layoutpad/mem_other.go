//go:build !windows

package main

import (
	"os"
	"strconv"
	"strings"
)

// freeMemory is the memory available for more processes, from Linux's
// /proc/meminfo, 0 where it cannot be read.
func freeMemory() int64 {
	b, err := os.ReadFile("/proc/meminfo")
	if err != nil {
		return 0
	}
	for _, line := range strings.Split(string(b), "\n") {
		if f := strings.Fields(line); len(f) >= 2 && f[0] == "MemAvailable:" {
			if kb, err := strconv.ParseInt(f[1], 10, 64); err == nil {
				return kb << 10
			}
		}
	}
	return 0
}
