//go:build !gc || !(386 || amd64 || arm || arm64 || loong64 || mips || mipsle || mips64 || mips64le || ppc64 || ppc64le || riscv64 || s390x || wasm)

package heap

// Without the goroutine's record its stack is not read (ScansStack).
const hasGoRecord = false

func goRecord() uintptr { return 0 }
