package vm

// JITStats counts what the optional native tier did in a runtime, for tests
// and the conformance runner: they must tell code that ran natively from code
// that only could have. Compiled counts programs made, and Reoptimized
// the times a function's code was compiled again; Entries native
// entries; Guards guard failures; Hosts exits to Go for an operation;
// Budgets returns to Go when an entry's instruction budget ran out; and
// Interpreted invocations finished in the interpreter after native code;
// SSAEntries counts the entries into code the new pipeline compiled, and
// SSARecords the slots Go wrote of the frames native code left, from a
// native call's state or an exit's description: references moved, and
// primitives stored over references. Held is the memory the JIT holds, and
// Budget the most it may (Config.JITMemoryLimit); Evicted counts the
// functions whose code or refusal it dropped to make room, and Refused the
// compiles it found no room for. Inlined counts the callees the code
// it placed inlines, every compile's, and InlinedCode their size, in
// estimated bytes of V8's bytecode (ssa.Func's InlinedCode).
// Pooled is the process's, not the runtime's: what the workspaces compiles
// are made in keep while no compile uses them, shared by every runtime,
// which no runtime's Held counts (jit.Workspace). Contexts is how many
// contexts native code has to run its levels in now, ContextsMost the
// most it has had, and ContextsShrunk the times it gave back those a
// deeper recursion took, which Held does not count. Parkings counts the
// times the runtime parked its code as it returned to its host, Parked the
// functions' code it parked, and Unparked the code put back as it was at
// its next use; code parked and not put back was let go of. Retired is how
// many functions' code the cache has let go of but keeps, a run or a native
// call in it still, RetiredHeld what it holds, which Held counts, and
// RetiredMost the most it has held.
type JITStats struct {
	Compiled, Entries, Guards, Hosts, Budgets, Interpreted, SSAEntries, SSARecords uint64
	Held, Budget, Pooled                                                           int64
	Evicted, Refused                                                               uint64
	Reoptimized                                                                    uint64
	Inlined, InlinedCode                                                           uint64
	Contexts, ContextsMost                                                         int
	ContextsShrunk                                                                 uint64
	Parkings, Parked, Unparked                                                     uint64
	Retired                                                                        int
	RetiredHeld, RetiredMost                                                       int64
	// Baseline is how many templates the baseline tier gave code, and
	// InBaseline how many of Interpreted's invocations had baseline code
	// to go on in, which the native dispatcher's table finds (jitBLTableOf).
	Baseline, InBaseline uint64
	// WentOn is how many of Interpreted's invocations, left at a turn of a
	// loop, went on natively at the loop's next back edge (jitRegLeaveTo,
	// jitRegLoop), the rest of their invocation not the interpreter's.
	WentOn uint64
	// Unframed is how many comparisons and operators native code's routine
	// left to Go found no frame of the calling level's to be made on, and
	// were made at the call's exit: [0] with none of the operands' methods
	// called, or their answers taken, [1] with one's answer in hand.
	Unframed [2]uint64
}
