package vm

import (
	"os"
	"strconv"
	"strings"
)

// readMachineMemory is Linux's /proc/meminfo's MemTotal and MemAvailable,
// within the memory cgroup's limit where one is set (cgroup v2's
// memory.max, less its memory.current).
func readMachineMemory() machineMemory {
	b, err := os.ReadFile("/proc/meminfo")
	if err != nil {
		return machineMemory{}
	}
	var m machineMemory
	var total, available bool
	for _, line := range strings.Split(string(b), "\n") {
		f := strings.Fields(line)
		if len(f) < 2 {
			continue
		}
		kb, err := strconv.ParseUint(f[1], 10, 64)
		if err != nil {
			continue
		}
		switch f[0] {
		case "MemTotal:":
			m.total, total = kb<<10, true
		case "MemAvailable:":
			m.available, available = kb<<10, true
		}
	}
	if !total || !available {
		return machineMemory{}
	}
	m.known = true
	if limit, ok := cgroupNumber("/sys/fs/cgroup/memory.max"); ok && limit < m.total {
		m.total = limit
		used, _ := cgroupNumber("/sys/fs/cgroup/memory.current")
		left := uint64(0)
		if used < limit {
			left = limit - used
		}
		m.available = min(m.available, left)
	}
	return m
}

// cgroupNumber is the number in a cgroup file, false where there is none
// ("max", or no such file).
func cgroupNumber(path string) (uint64, bool) {
	b, err := os.ReadFile(path)
	if err != nil {
		return 0, false
	}
	n, err := strconv.ParseUint(strings.TrimSpace(string(b)), 10, 64)
	return n, err == nil
}
