//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"fmt"
	"slices"

	"github.com/go-quickjs/go-quickjs/internal/jit/abi"
)

// Every test of the package runs with the polls' answers checked
// (jitPollCheck): a loop's native code goes on after its poll without asking
// whether it still holds, so nothing Go does at a poll may break what the
// code depends on (jitDepsBreak). Whoever gives a poll more to do and breaks
// one fails here, in any test whose loop polls then.
func init() {
	jitPollCheck = func(r *Runtime, ctx *abi.Context) {
		e := jitPolledCode(r, ctx)
		if e != nil && slices.ContainsFunc(e.deps, func(d *jitDeps) bool { return d.broken }) {
			panic(fmt.Sprintf("vm: a poll of Go's broke what the code that polled depends on, that of %s", e.key.Value().Name))
		}
	}
}

// jitPolledCode is the code of the level whose loop polls in ctx: the run's,
// or that of its native callee whose words the context holds.
func jitPolledCode(r *Runtime, ctx *abi.Context) *jitRegEntry {
	s, lv := r.jit, jitLevelOf(ctx)
	if i := int(lv.Index()); lv.Live() == 0 && !r.jitRegRunCallee(ctx) {
		if i < len(s.regRuns) && s.regRuns[i].f != nil {
			return s.regRuns[i].e
		}
		return nil
	}
	if id := ctx.CodeID(); id != 0 && id < uint64(len(s.regSelves)) {
		return s.regSelves[id]
	}
	return nil
}
