//go:build !amd64 && !arm64

package engine

func storeRefCounted() uintptr { return 0 }
