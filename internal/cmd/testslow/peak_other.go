//go:build !linux && !darwin

package main

import "os"

// peakRSS gives no figure where wait4 does not report one.
func peakRSS(*os.ProcessState) (int64, bool) { return 0, false }
