//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import "weak"

// jitIdleKeep is the JIT's part of idleKeep: the templates with property
// sites that have run, and what each's counts were at the last look.
type jitIdleKeep struct {
	seen []jitIdleSeen
}

// jitIdleSeen is a template and what the last look found of it.
type jitIdleSeen struct {
	cc weak.Pointer[closureCode]
	// runs is what its counts were (jitRunsOf).
	runs uint64
	// still is how many looks in a row found that its function had not run,
	// and wait how many must before one due for its compile is let go of:
	// twice the longest still after which it ran again.
	still, wait uint32
	// idle says, during a look, that its function has not run since the
	// last, and forgotten that its caches were emptied and it has not run
	// since.
	idle, forgotten bool
}

// jitNote notes that cc's function is given its register code, which with
// the JIT it is once.
func (k *idleKeep) jitNote(cc *closureCode) {
	if len(k.seen) == cap(k.seen) {
		live := k.seen[:0]
		for _, x := range k.seen {
			if x.cc.Value() != nil {
				live = append(live, x)
			}
		}
		clear(k.seen[len(live):])
		k.seen = live
	}
	// About to run.
	cc.jitRan = true
	k.seen = append(k.seen, jitIdleSeen{cc: weak.Make(cc)})
}

// jitRanFrameless notes that cc's function was run without a frame, which
// no budget counts.
func (cc *closureCode) jitRanFrameless() { cc.jitRan = true }

// jitIdleLook is idleLook with the JIT. A template whose counts are what
// they were at the last look did not run between the two, unless it ran
// where the tiers count nothing: answered without a frame (jitRan), or
// inlined in code another function has. One that has code of either tier
// is left to the cache's flush, which lets go of code unused: its caches go
// at the look after. What it learned at its sites goes with them, so that
// the function, run again, is compiled for what it meets then.
//
// One due for its compile (idleDue), which its next call or check makes,
// keeps its caches for that call where it is known to come back: until it
// has not run for twice as long as it ever did before it ran again.
// Emptied then, one that runs once at a time would find them empty at every
// call its compile was due at.
//
// No look while the cache's clocks are held (seesCollections).
func (r *Runtime) jitIdleLook(k *idleKeep) {
	s := r.jit
	if s != nil && !s.seesCollections() || s == nil && jitClocksHeld.Load() {
		return
	}
	live, idle := k.seen[:0], false
	for _, x := range k.seen {
		cc := x.cc.Value()
		if cc == nil {
			continue
		}
		if n := jitRunsOf(cc); n != x.runs || cc.jitRan {
			x.runs, x.idle, x.forgotten = n, false, false
			cc.jitRan = false
			x.wait, x.still = max(x.wait, 2*x.still), 0
		} else {
			x.still = min(x.still+1, 1<<30)
			if !x.forgotten {
				x.idle = !cc.jitHasCode() && (x.still >= x.wait || !s.idleDue(cc))
				idle = idle || x.idle
			}
		}
		live = append(live, x)
	}
	clear(k.seen[len(live):])
	k.seen = live
	if !idle {
		return
	}
	// What the JIT learned of a function is of all its templates (its key),
	// of which a host's program makes one each time it is run: forgotten
	// only once none of them runs. The templates of a program's runs before
	// this one, which code compiled in them keeps, had each collection
	// forget what was learned of a function inlined in another's code, and
	// that code deoptimize again for it.
	inlined := s.inlinedTemplates()
	used := map[jitKey]bool{}
	for cc := range inlined {
		used[cc.jitRegKey] = true
	}
	for i := range live {
		if x := &live[i]; !x.idle && !x.forgotten {
			if cc := x.cc.Value(); cc != nil {
				used[cc.jitRegKey] = true
			}
		}
	}
	for i := range live {
		x := &live[i]
		if !x.idle {
			continue
		}
		x.idle = false
		if cc := x.cc.Value(); cc != nil && !inlined[cc] {
			held := cc.sitesHeld()
			if cc.sitesForget() {
				// As an entry forgotten is (siteLearned).
				cc.jitLearned++
				cc.jitFedWas = uint8(min(held, 255))
			}
			if !used[cc.jitRegKey] {
				x.forgotten = true
				s.idleForget(cc)
				s.idleRefeed(cc)
				x.runs = jitRunsOf(cc)
			}
		}
	}
}

// idleForget has what the JIT keeps of cc's function, which has no code,
// hold no object (regForget): the layouts met at its sites past what their
// caches hold, the functions its calls met, its pools. The flush does so
// where it lets go of a function's code. A function that ran inlined in
// others' code has none of its own to let go of, and what that code met at
// its sites is learned as its own: of 200 functions one caller called, the
// four or five it was compiled with inlined kept some twenty finished
// requests for good.
func (s *jitState) idleForget(cc *closureCode) {
	if s == nil {
		return
	}
	key := cc.jitRegKey
	if l := s.regLearned[key]; l != nil && s.regLifeSpare(key, l, jitCalled{}) {
		regForget(l)
		s.regAccount(l)
	}
}

// sitesHeld counts the layouts that the caches of cc's property sites hold.
func (cc *closureCode) sitesHeld() int {
	n := 0
	for i := range cc.ic {
		c := &cc.ic[i]
		if c.shape != noShape {
			n++
		}
		if c.poly != nil {
			n += int(c.poly.n)
			if c.poly.seen != nil {
				n += int(c.poly.seen.n)
			}
		}
	}
	return n
}

// idleDue reports whether the compile of cc's function is due at its next
// call or check: its budget is spent, or its compile asked for at a loop's
// check.
func (s *jitState) idleDue(cc *closureCode) bool {
	if s == nil {
		return false
	}
	life := s.regLearned[cc.jitRegKey]
	return life != nil && (life.warming || life.invalid) &&
		(life.requested || life.tierBudget <= jitRegTicked(cc)+jitRegEdgeWork(cc))
}

// idleRefeed has cc's function, which has no code and whose sites' caches
// were emptied, be fed again before it is compiled (jitRegFedAgain). Its
// count goes on from where it stood, of all its runs; its feedback is of
// those since. Its native callers' asks wait so too (jitRegFedOwn).
//
// What the caches learn again meanwhile is no change to wait for
// (jitRegWarmUp): it is what they held. A change that put the compile off
// by jitICThreshold invocations after each emptying put it off for good: a
// function called 399 times between any two spans of idling was run by the
// interpreter 4,800 times and never compiled. A count begun again at the
// emptying would be as endless. V8 begins it again
// (FeedbackCell::reset_feedback_vector), but only once it flushes the
// function's bytecode, unused for longer.
func (s *jitState) idleRefeed(cc *closureCode) {
	if s == nil {
		return
	}
	life := s.regLearned[cc.jitRegKey]
	if life == nil || !life.warming && !life.invalid {
		// Its budget not begun: as it begins (jitRegHot).
		return
	}
	n := jitRegRunsSince(cc)
	left := life.tierBudget - jitRegTicked(cc) - jitRegEdgeWork(cc)
	life.invoked += n
	life.unfed = life.invoked
	life.requested, life.osrUrgency = false, 0
	life.tierBudget = max(left, 1)
	life.refeed = life.tierBudget
	life.tierMark, life.tierMarkOf, life.tierChanged = uint64(cc.jitLearned), weak.Make(cc), false
	jitRegArmTicks(cc, life.tierBudget)
	cc.jitEnters = false
	// Its first back edge's check counts them again (jitRegArmEdges).
	cc.jitRegEdges, cc.jitRegEdgesSet = 0, 0
}

// jitRegFedAgain reports whether the caches of the property sites of cc's
// function, emptied while it idled, are fed as before: they hold as many
// layouts as then (jitFedWas), or it has done the feedback's budget of work
// since, done.
func jitRegFedAgain(cc *closureCode, done int64) bool {
	return done >= jitBudgetForFeedback || cc.sitesHeld() >= int(cc.jitFedWas)
}

// jitHasCode reports whether cc has code of a tier that the cache holds, or
// has parked. An entry let go of stays the template's until its next call
// (jitRegLetGoOf).
func (cc *closureCode) jitHasCode() bool {
	e := cc.jitReg
	return e != nil && (e.cached || e.parked != nil) || cc.jitBL != nil || cc.jitBLTyped != nil
}

// jitRunsOf is a number made of cc's budgets' counts, another after its
// function has run: each run's return, and each back edge, takes its work
// from them, and an arming anew notes the runs so far.
func jitRunsOf(cc *closureCode) uint64 {
	n := uint64(cc.jitRegTick)*0x9e3779b97f4a7c15 ^ uint64(cc.jitRegEdges)*0xc2b2ae3d27d4eb4f ^
		uint64(cc.blLeft)*0x165667b19e3779f9 ^ cc.jitRegArmRuns*0x27d4eb2f165667c5
	if c := cc.jitRegCounts; len(c) != 0 {
		n ^= c[0] * 0xff51afd7ed558ccd
	}
	return n
}

// inlinedTemplates are the templates of the functions that the code the
// cache holds has inlined, whose runs there count for the code's function
// alone.
func (s *jitState) inlinedTemplates() map[*closureCode]bool {
	if s == nil {
		return nil
	}
	in := map[*closureCode]bool{}
	add := func(fb *jitFeedback) {
		if fb == nil {
			return
		}
		for _, cl := range fb.inlined {
			if cl != nil {
				in[cl.closureCode] = true
			}
		}
	}
	for _, e := range s.regCache {
		if e.code == nil {
			continue
		}
		add(e.keep)
		for _, o := range e.loopCodes() {
			add(o.keep)
		}
	}
	return in
}
