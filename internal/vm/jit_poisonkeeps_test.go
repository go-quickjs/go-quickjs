//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"strings"
	"testing"
)

// The package's tests' runtimes poison the keep cells of each frame Go
// makes whole for the interpreter (jitTestConfig's poisonKeeps): a word a
// description named by a keep cell's address, read after the frame was
// laid for the interpreter, fails instead of reading what the cell held. They
// poison the frame's dead registers too (jitPoisonDead), and Go's handlers
// stop at one they read.
func init() {
	testDefaults = append(testDefaults, func(c *testConfig) { c.jit.poisonKeeps, c.jit.poisonDead = true, true })
	checkDead = checkDeadRead
}

// TestJITDeadRegistersPoisoned: a frame that native code leaves for the
// interpreter has a poison in its dead registers, one or the other, and Go's
// handlers stop at an operand that holds either.
func TestJITDeadRegistersPoisoned(t *testing.T) {
	t.Parallel()
	seen := map[Value]int{}
	stopped := 0
	jitTestSwitch(t, func(c *jitTestConfig) {
		c.leftNote = func(r *Runtime, e *jitRegEntry, wb, pc int) {
			d := uint(r.frameDepth - 1)
			cl := r.frames[d/frameBlockSize][d%frameBlockSize].cl
			rc := cl.reg.rc
			for i := 2; i < rc.NumRegs; i++ {
				if v := r.stack[wb+i]; (v == deadNumber || v == deadObject) && !e.p.LiveAt(e.ipc(pc), i) {
					seen[v]++
				}
			}
			// The instruction the interpreter goes on with, had the
			// state left out the first register it reads.
			read := -1
			rc.Regs(pc, func(reg int) {
				if read < 0 {
					read = reg
				}
			}, func(int) {})
			if read < 0 {
				return
			}
			regs := regWindow(r.stack, wb)
			for _, poison := range []Value{deadNumber, deadObject} {
				func() {
					was := regs[read]
					regs[read] = poison
					defer func() {
						regs[read] = was
						if m, _ := recover().(string); strings.Contains(m, "which native code that left called dead") {
							stopped++
						} else {
							t.Errorf("%s at %d reads a poison and does not stop: %q", rc.Code[pc].Op(), pc, m)
						}
					}()
					checkDeadRead(regs, rc.Code[pc], pc, &regState{r: r, c: cl.reg, cl: cl})
				}()
			}
		}
	})
	rts := jitAndPlain(t, `
function f(o, x) { const a = x + 1, b = a * 2, c = b - x; let s = a + b + c; s += o.k; o.k = s; return s }
function run(x) { try { return String(f({ k: 1 }, x)) } catch (e) { return String(e) } }
function all() {
	const out = []
	for (const x of ["b", 5n, { valueOf() { return 3 } }, "7", null, 2n]) {
		for (let i = 0; i < 200; i++) run(i)
		out.push(run(x))
	}
	return out.join(" ")
}`)
	sameInBoth(t, rts, "all()")
	if seen[deadNumber] == 0 || seen[deadObject] == 0 || stopped == 0 {
		t.Errorf("dead registers that held the number %d, the object %d, and %d stops", seen[deadNumber], seen[deadObject], stopped)
	}
}
