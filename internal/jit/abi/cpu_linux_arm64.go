//go:build linux && arm64

package abi

import "golang.org/x/sys/cpu"

func detectCPU() CPU {
	return CPU{
		Round: true,
		JSCVT: cpu.ARM64.HasJSCVT,
	}
}
