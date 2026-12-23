package bytecode

// Refusal is why f has no register code, as the compiler recorded it for
// the register interpreter's report (QJS_REGREPORT), or "". The compiler
// sets it as the process starts: package vm asks here, and so does not
// import the compiler, which would be linked before it.
var Refusal = func(f *Function) string { return "" }
