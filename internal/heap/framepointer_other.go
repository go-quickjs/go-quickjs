//go:build !gc || (!amd64 && !arm64)

package heap

// EndsStack: the stack is read whole here, whoever has entered.
const EndsStack = false

func framePointer() (record, border uintptr) { return 0, 0 }
