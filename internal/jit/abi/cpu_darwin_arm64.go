//go:build darwin && arm64

package abi

import "syscall"

func detectCPU() CPU {
	supported, err := syscall.SysctlUint32("hw.optional.arm.FEAT_JSCVT")
	return CPU{
		Round: true,
		JSCVT: err == nil && supported != 0,
	}
}
