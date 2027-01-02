package amxtest

// state is EDX of CPUID's leaf 7 and the register XCR0, or zeros where the system has not
// enabled XGETBV, which reads it.
func state() (features uint32, xcr0 uint64)
