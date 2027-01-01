//go:build gc && (386 || amd64 || arm || arm64 || loong64 || mips || mipsle || mips64 || mips64le || ppc64 || ppc64le || riscv64 || s390x || wasm)

package heap

// hasGoRecord says that this build has goRecord.
const hasGoRecord = true

// goRecord is the address of the running goroutine's record (runtime.g), by
// the name Go's assembler has for it on every architecture: g where a
// register has it, (TLS) on x86.
//
//go:noescape
func goRecord() uintptr
