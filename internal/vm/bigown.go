package vm

// A BigInt a local holds alone, given back when the local is assigned the
// next: `sum = sum + a * a` and `a = a + 1n` in a loop make a result each
// turn and leave the one before to the collector, which C QuickJS frees as
// it goes, its count of references at zero. The interpreter has no such
// count; it asks instead of the function's code which locals' values go
// nowhere but into operators (regcomp's soleLocals): a local's value read
// only as an operand of arithmetic, a bitwise operator or a comparison,
// whose result is a value of its own, is never seen by anything but the
// local. A BigInt an operator makes and a store to such a local keeps is
// marked so (heap.BigSole, bytecode.RArithOwnA), and when the local is
// assigned the result of an operator of two BigInts, the value it held, so
// marked, is given back once the operator has made the next (regBigRelease).
