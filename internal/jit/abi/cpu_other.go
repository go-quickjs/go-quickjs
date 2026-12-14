//go:build !amd64 && !(arm64 && (darwin || linux))

package abi

import "runtime"

func detectCPU() CPU {
	return CPU{
		Round: runtime.GOARCH == "arm64",
	}
}
