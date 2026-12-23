//go:build amd64 || arm64 || riscv64 || ppc64le || s390x || loong64 || 386 || arm

package engine

// mapNoReserve is no flag here, where the OS has none: Go's runtime reserves
// its heap's addresses with no access and no such flag too.
const mapNoReserve = 0
