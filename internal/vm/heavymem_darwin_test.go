package vm

import (
	"os/exec"
	"strconv"
	"strings"

	"golang.org/x/sys/unix"
)

// readMachineMemory is macOS's hw.memsize, and as available the pages
// vm_stat counts free, inactive, speculative and purgeable: what the
// system gives a process without swapping.
func readMachineMemory() machineMemory {
	total, err := unix.SysctlUint64("hw.memsize")
	if err != nil || total == 0 {
		return machineMemory{}
	}
	out, err := exec.Command("vm_stat").Output()
	if err != nil {
		return machineMemory{}
	}
	page, pages := uint64(0), uint64(0)
	for _, line := range strings.Split(string(out), "\n") {
		if _, rest, ok := strings.Cut(line, "page size of "); ok {
			page, _ = strconv.ParseUint(strings.Fields(rest)[0], 10, 64)
			continue
		}
		name, value, ok := strings.Cut(line, ":")
		if !ok {
			continue
		}
		switch strings.TrimSpace(name) {
		case "Pages free", "Pages inactive", "Pages speculative", "Pages purgeable":
			n, err := strconv.ParseUint(strings.TrimSuffix(strings.TrimSpace(value), "."), 10, 64)
			if err != nil {
				return machineMemory{}
			}
			pages += n
		}
	}
	if page == 0 {
		return machineMemory{}
	}
	return machineMemory{total: total, available: min(pages*page, total), known: true}
}
