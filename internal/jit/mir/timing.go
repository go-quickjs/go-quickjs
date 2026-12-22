package mir

// A Phase is a stretch of a compile that Times accounts for: the SSA's
// build and optimization, which the compile's host times, and the
// backend's own phases.
type Phase int

const (
	// PhaseBuild and PhaseOptimize are ssa's BuildIn and Optimize, the
	// host's laps.
	PhaseBuild Phase = iota
	PhaseOptimize
	// PhasePrepare is the backend's checks and analyses before the
	// allocation: ssa.Origins, the layout, the lazy and fused values, the
	// budget loops.
	PhasePrepare
	// PhaseUses numbers the positions and lists every value's uses.
	PhaseUses
	// PhaseLiveness is the blocks' live sets.
	PhaseLiveness
	// PhaseIntervals is the intervals, sorted by start.
	PhaseIntervals
	// PhaseHints is the phis' hints and groups.
	PhaseHints
	// PhaseScan is the linear scan, both classes.
	PhaseScan
	// PhaseSaves is what each native call saves, the keep cells'
	// coloring and the frame's layout past them.
	PhaseSaves
	// PhaseRecords is the native calls' records, decided once for the
	// frame's layout and the emitter (decideRecords): the descriptions of
	// the calls' states, which the emitter had made as it emitted each.
	PhaseRecords
	// PhaseEmit is the code generator's instruction selection: every
	// block's code, the edges' moves, the exits, the cold code.
	PhaseEmit
	// PhaseEncode is the assembler's finish -- jumps shortened, labels
	// bound -- and the code's descriptions copied out.
	PhaseEncode
	// NumPhases bounds the phases.
	NumPhases
)

var phaseNames = [NumPhases]string{"build", "optimize", "prepare", "uses", "liveness", "intervals", "hints", "scan", "saves", "records", "emit", "encode"}

// String is the phase's name.
func (p Phase) String() string {
	if p >= 0 && p < NumPhases {
		return phaseNames[p]
	}
	return "phase?"
}

// Times accumulates how long each phase of the compiles takes, read from
// Clock: a compile's host calls Start before its build, and Lap at the end
// of each phase it runs itself; the backend laps its own phases.
type Times struct {
	Clock func() int64
	// Ticks are each phase's, in Clock's units; Compiles counts the
	// backend's compiles.
	Ticks    [NumPhases]int64
	Compiles int
	// Steps are each phase's steps in the loops whose length is not the
	// item's own (core's steps): work, where Ticks are time, for a test
	// that the work is linear in the function's size. PhaseBuild's and
	// PhaseOptimize's, which a repeated compile alone counts
	// (JITCompileRepeat), are the values built and the values numbered by
	// the optimizations' end.
	Steps [NumPhases]int64
	// Discarded and DiscardedValues are the SSA builds thrown away on the
	// way to the ones compiled and the values they made (ssa.Func's), which
	// PhaseBuild's time holds and its Steps do not; a repeated compile
	// alone counts them.
	Discarded, DiscardedValues int64
	// Bytes and Objects are what the repeated compiles allocated on the
	// heap, which the first compile of each, whose code is kept, is not
	// part of: a compile's own garbage, apart from the program's.
	Bytes, Objects int64
	last           int64
}

// Timing, if not nil, is what every compile's phases are timed in. It is
// set by a measuring host before any runtime compiles, and read on the
// compiling goroutine: one runtime at a time.
var Timing *Times

// Start begins a compile's first phase.
func (t *Times) Start() { t.last = t.Clock() }

// Lap ends phase p, which began at the last lap or Start.
func (t *Times) Lap(p Phase) {
	now := t.Clock()
	t.Ticks[p] += now - t.last
	t.last = now
}
