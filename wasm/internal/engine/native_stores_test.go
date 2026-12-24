//go:build amd64 || arm64

package engine

// storeRefCounted is the address of the barrier routine that counts its
// stores (instanceTest's storeRef).
func storeRefCounted() uintptr { return wasmNativeStoreRefCountedAddr() }
