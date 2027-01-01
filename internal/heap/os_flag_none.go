//go:build freebsd || dragonfly

package heap

// mapNoReserve is 0 on FreeBSD and DragonFly, which reserve no memory for a
// mapping and have no such flag.
const mapNoReserve = 0
