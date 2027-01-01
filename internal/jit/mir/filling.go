package mir

// Filling is code between a function's pieces that nothing leads to, which
// traps: it puts the function's jumps as far apart as a test asks, whatever
// its statements compile to (Options' Fill). Each block it follows ends in a
// jump of its own, to the block after the filling where it would have run on
// into it; the exits and the cold paths end in one always. It is the length
// that the blocks are spread over evenly, and that the exits and the cold
// paths after them are spread over again. 0 is none.
type Filling uint32

// FillGrowing is the filling that follows every other block alone, and each
// exit and cold path, and grows from 0 to 255 bytes from one to the next and
// again: jumps of every length about a byte's displacement's reach, and
// blocks that run on into the next beside them.
const FillGrowing Filling = 1

// Filled is how far apart the jumps of code made with filling are.
type Filled struct {
	// Cold is where the exits begin, the cold paths after them.
	Cold  int
	Jumps []FilledJump
}

// FilledJump is a jump to a label: where it starts and where the label is,
// which arm64's may reach through veneers.
type FilledJump struct{ From, To int }

// filling is a compile's filling so far.
type filling struct {
	// cold is where the exits begin, and pieces how many of them and of the
	// cold paths are laid.
	cold, pieces int
}

// fills reports whether filling follows block i of the order they are laid in.
func (f Filling) fills(i int) bool { return f != FillGrowing || i%2 == 0 }

// afterBlock is the filling after block i of n, the code being at bytes long.
func (c *core) afterBlock(i, n, at int) int {
	f := c.opts.Fill
	switch {
	case !f.fills(i):
		return 0
	case f == FillGrowing:
		return i / 2 % 256
	}
	return max(0, int(int64(f)*int64(i+1)/int64(n))-at)
}

// afterCold is the filling after the exit, cold path or catch just laid, the
// n there are so far, the code being at bytes long; and whether it is the last
// of them.
func (c *core) afterCold(n, at int) (int, bool) {
	i := c.filled.pieces
	c.filled.pieces++
	n = max(n, i+1)
	if c.opts.Fill == FillGrowing {
		return i % 256, i+1 == n
	}
	return max(0, c.filled.cold+int(int64(c.opts.Fill)*int64(i+1)/int64(n))-at), i+1 == n
}

// filledJumps is the finished code's jumps: moved is where a place of the code
// as it was emitted has come to, and offset where a label is.
func (c *core) filledJumps(moved func(int) int, offset func(int32) int) *Filled {
	f := &Filled{Cold: moved(c.filled.cold), Jumps: make([]FilledJump, 0, len(c.ways.jumps))}
	for _, j := range c.ways.jumps {
		f.Jumps = append(f.Jumps, FilledJump{moved(int(j.pos)), offset(j.label)})
	}
	return f
}
