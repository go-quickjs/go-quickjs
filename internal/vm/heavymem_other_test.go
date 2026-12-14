//go:build !linux && !darwin && !windows

package vm

// readMachineMemory is unknown on this OS: the heavy tests' gate goes by
// the CPUs alone (heavySlotsFor).
func readMachineMemory() machineMemory { return machineMemory{} }
