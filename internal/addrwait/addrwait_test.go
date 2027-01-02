package addrwait

import (
	"errors"
	"fmt"
	"math"
	"runtime"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-quickjs/go-quickjs/internal/gopace"
)

// clock stands for Go's collector: which mark runs, and how many have ended.
type clock struct {
	marks bool
	ended uint64
	reads int    // of marks
	stop  int    // the mark ends as marks is read for so many times, where it is not 0
	atEnd func() // then, if there is one
}

// next ends the mark that runs, if one does, and begins another where follow says so.
func (c *clock) next(follow bool) {
	if c.marks {
		c.ended++
	}
	c.marks = follow
}

// system is one whose ranges are numbers and that says what it is asked.
type system struct {
	System
	clock
	said    []string
	refused string // what it refuses: "empty", "release" or neither
	cycles  int    // how many of Go's were asked for
}

func newSystem(most uint64) *system {
	s := &system{}
	s.in = &waits{most: most, ended: func() uint64 { return s.clock.ended }, marks: func() bool {
		s.reads++
		if s.stop != 0 && s.reads == s.stop {
			if s.next(false); s.atEnd != nil {
				s.atEnd()
			}
			return false
		}
		return s.clock.marks
	}, collect: func() bool {
		s.cycles++
		s.next(true)
		s.next(false)
		return true
	}}
	answer := func(what string) func(uintptr, uint64) error {
		return func(base uintptr, size uint64) error {
			if s.refused == what {
				return errors.New("refused")
			}
			s.said = append(s.said, fmt.Sprintf("%s %d+%d", what, base, size))
			return nil
		}
	}
	s.Empty, s.Release = answer("empty"), answer("release")
	return s
}

// may is that a whole cycle may be run.
func may() bool { return true }

// says fails where the system was asked for other than want since the last time.
func (s *system) says(t *testing.T, when string, want ...string) {
	t.Helper()
	if !slices.Equal(s.said, want) {
		t.Errorf("%s: the system was asked for %q, want %q", when, s.said, want)
	}
	s.said = nil
}

func TestGive(t *testing.T) {
	t.Parallel()
	s := newSystem(math.MaxUint64)
	s.Give(100, 10)
	s.says(t, "no mark runs", "release 100+10")

	s.next(true)
	s.Give(200, 10)
	s.says(t, "given while Go marks", "empty 200+10")
	s.in.look()
	s.says(t, "the mark runs still")
	s.next(false)
	s.in.look()
	s.says(t, "the mark has ended", "release 200+10")

	// One mark after another, with no look between them: the flag is set at each look.
	s.next(true)
	s.Give(300, 10)
	s.next(true)
	s.Give(400, 10)
	s.says(t, "the first mark has ended and the second runs", "empty 300+10", "release 300+10", "empty 400+10")
	s.next(true)
	if s.in.look() {
		t.Error("something waits still")
	}
	s.says(t, "the second has ended and a third runs", "release 400+10")
}

// TestGiveLate has what may be in something dead wait for a mark that began afterwards.
func TestGiveLate(t *testing.T) {
	t.Parallel()
	s := newSystem(math.MaxUint64)
	s.GiveLate(100, 10)
	s.in.look()
	s.next(true)
	s.in.look()
	s.says(t, "no mark has ended since", "empty 100+10")
	s.next(false)
	s.in.look()
	s.says(t, "one has", "release 100+10")

	s.next(true)
	s.GiveLate(200, 10)
	s.next(false)
	s.in.look()
	s.next(true)
	s.in.look()
	s.says(t, "the mark has ended in which it was given", "empty 200+10")
	s.next(true)
	s.in.look()
	s.says(t, "the one after it has", "release 200+10")
}

// TestRefused has the system refuse what is given back: it waits, and goes when the system
// takes it. What has pages still is no mapping for anybody.
func TestRefused(t *testing.T) {
	t.Parallel()
	s := newSystem(math.MaxUint64)
	s.refused = "release"
	s.Give(100, 10)
	s.in.look()
	s.says(t, "the system takes no range", "empty 100+10")
	s.refused = ""
	s.in.look()
	s.says(t, "it takes them", "release 100+10")

	s.next(true)
	s.refused = "empty"
	s.Give(200, 10)
	if base, _, taken, err := s.Make(10, func() (uintptr, error) { return 300, nil }, may); base != 300 || taken || err != nil {
		t.Errorf("a mapping is made at %d (taken %v, %v), want 300, a new one", base, taken, err)
	}
	s.next(false)
	s.in.look()
	s.says(t, "its pages were not taken", "release 200+10")
}

func TestMake(t *testing.T) {
	t.Parallel()
	refuse := func() (uintptr, error) { return 0, errors.New("refused") }
	give := func() (uintptr, error) { return 1, nil }
	for _, c := range []struct {
		name  string
		waits []uint64 // the sizes of what waits, at 1000 and on by thousands
		size  uint64
		get   func() (uintptr, error)
		want  uintptr
		got   uint64
	}{
		{"nothing waits", nil, 800, give, 1, 800},
		{"of the size", []uint64{900, 800, 1600}, 800, give, 2000, 800},
		{"an eighth larger", []uint64{901, 900}, 800, give, 2000, 900},
		{"none is fit", []uint64{901, 799}, 800, give, 1, 800},
		{"the system refuses", []uint64{5000, 799, 4000}, 800, refuse, 3000, 4000},
		{"the system refuses and none is large enough", []uint64{799}, 800, refuse, 0, 800},
	} {
		s := newSystem(math.MaxUint64)
		s.next(true)
		for i, n := range c.waits {
			s.Give(uintptr(i+1)*1000, n)
		}
		s.stop = s.reads + 20
		base, got, taken, err := s.Make(c.size, c.get, may)
		if base != c.want || got != c.got || taken != (base >= 1000) || (err != nil) != (base == 0) {
			t.Errorf("%s: %d bytes at %d (taken %v, %v), want %d at %d", c.name, got, base, taken, err, c.got, c.want)
		}
		if n := s.Waiting(); taken && slices.ContainsFunc(s.in.list, func(w waiting) bool { return w.base == base }) {
			t.Errorf("%s: what was taken waits still, among %d bytes", c.name, n)
		}
	}
}

// TestMakeAwaits has a mapping made where more waits than may, or where the system has none
// before it has back what waits: who makes it waits for the mark's end, and for no other.
func TestMakeAwaits(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		name string
		most uint64
		get  func(s *system) error
		want []string
	}{
		{"less waits than may", 100, func(s *system) error { return nil }, []string{"empty 1000+100", "get"}},
		{"more does", 99, func(s *system) error { return nil }, []string{"empty 1000+100", "release 1000+100", "get"}},
		{"the system refuses", 100, func(s *system) error {
			if s.clock.marks {
				return errors.New("refused")
			}
			return nil
		}, []string{"empty 1000+100", "get", "release 1000+100", "get"}},
	} {
		s := newSystem(c.most)
		s.next(true)
		s.Give(1000, 100)
		s.stop = s.reads + 20
		if _, _, _, err := s.Make(200, func() (uintptr, error) {
			s.said = append(s.said, "get")
			return 1, c.get(s)
		}, may); err != nil {
			t.Errorf("%s: %v", c.name, err)
		}
		s.says(t, c.name, c.want...)
	}
	// Nor does it have a cycle begun, but where the system refuses while something waits
	// that no mark which runs is to end for.
	for _, late := range []bool{false, true} {
		s := newSystem(100)
		if late {
			s.GiveLate(1000, 100)
		}
		_, _, taken, err := s.Make(200, func() (uintptr, error) {
			if s.said = append(s.said, "get"); !late || s.cycles == 0 {
				return 0, errors.New("refused")
			}
			return 1, nil
		}, may)
		if want := []string{"empty 1000+100", "get", "release 1000+100", "get"}; late {
			s.says(t, "refused, and what waits is for the next mark", want...)
		} else {
			s.says(t, "refused, and nothing waits", "get")
		}
		if taken || (err == nil) != late || s.cycles != map[bool]int{true: 1}[late] {
			t.Errorf("something waits %v: %v, with %d cycles", late, err, s.cycles)
		}
	}
	// Where none may be run the refusal stands.
	n := newSystem(100)
	n.GiveLate(1000, 100)
	if _, _, _, err := n.Make(200, func() (uintptr, error) { return 0, errors.New("refused") }, func() bool { return false }); err == nil || n.cycles != 0 {
		t.Errorf("no cycle may be run, and %d were (%v)", n.cycles, err)
	}
	// A mark that follows at once is not waited for.
	s := newSystem(0)
	s.next(true)
	s.Give(1000, 100)
	marks := s.in.marks
	s.in.marks = func() bool {
		if s.reads == 20 {
			s.next(true)
		}
		return marks()
	}
	s.Make(200, func() (uintptr, error) { return 1, nil }, may)
	if s.reads > 30 {
		t.Errorf("the flag was read %d times: the next mark was waited for too", s.reads)
	}
}

// TestMakeOfWhatWasDropped: a mapping is refused while nothing waits, but there are
// runtimes that a cycle of Go's may find dropped. One is run, what it finds is given, and
// the mapping is made of that, or of what the system has by then.
func TestMakeOfWhatWasDropped(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		name    string
		dropped bool
		may     bool
		found   func(s *system)
		want    []string
		base    uintptr
		cycles  int
	}{
		{"none is there", false, true, nil, []string{"get"}, 0, 0},
		{"no cycle may be run", true, false, nil, []string{"get"}, 0, 0},
		{"nothing is found", true, true, func(*system) {}, []string{"get", "get"}, 0, 1},
		{"what is found waits", true, true, func(s *system) { s.GiveLate(1000, 400) },
			[]string{"get", "empty 1000+400"}, 1000, 1},
		{"what is found has gone", true, true, func(s *system) { s.Give(1000, 100) },
			[]string{"get", "release 1000+100", "get"}, 1, 1},
	} {
		s := newSystem(math.MaxUint64)
		s.Dropped = func() (bool, func()) { return c.dropped, func() { c.found(s) } }
		base, _, taken, err := s.Make(200, func() (uintptr, error) {
			if s.said = append(s.said, "get"); slices.Contains(s.said, "release 1000+100") {
				return 1, nil
			}
			return 0, errors.New("refused")
		}, func() bool { return c.may })
		s.says(t, c.name, c.want...)
		if base != c.base || taken != (base == 1000) || (err == nil) != (base != 0) || s.cycles != c.cycles {
			t.Errorf("%s: made at %d (taken %v, %v) with %d cycles, want %d with %d", c.name, base, taken, err, s.cycles, c.base, c.cycles)
		}
	}
}

// TestAskIfOver: where addresses are scarce a cycle is asked for as more wait for one than
// may; as one that was asked for has ended, another for what was given meanwhile, if that is
// an eighth of as much; and none otherwise, nor for what the system refuses to take.
func TestAskIfOver(t *testing.T) {
	t.Parallel()
	s := newSystem(800)
	asked := 0
	s.in.ask = func() bool { asked++; return true }
	check := func(when string, want int) {
		t.Helper()
		if asked != want {
			t.Errorf("%s: %d cycles asked for, want %d", when, asked, want)
		}
		asked = 0
	}
	s.GiveLate(1000, 900)
	check("addresses are not scarce", 0)
	s.in.scarce = true
	s.GiveLate(2000, 1)
	check("901 bytes wait, of 800 that may", 1)
	s.next(true)
	s.GiveLate(3000, 200) // for the one after
	check("a cycle marks", 1)
	s.next(false)
	s.in.look()
	s.in.askIfOver(true)
	check("it has ended, and 200 wait", 1)
	s.next(true)
	s.next(false)
	s.in.look()
	s.in.askIfOver(true)
	check("the next has ended", 0)
	if n := s.Waiting(); n != 0 {
		t.Errorf("%d bytes wait still", n)
	}
	s.GiveLate(4000, 700)
	s.next(true)
	s.GiveLate(5000, 100)
	s.next(false)
	s.in.look()
	s.in.askIfOver(true)
	check("one that nobody asked for has ended", 0)
	s.refused = "release"
	s.next(true)
	s.next(false)
	for i := range 20 {
		s.GiveLate(uintptr(6000+i), 100)
		s.next(true)
		s.next(false)
		s.in.look()
		s.in.askIfOver(true)
	}
	check("the system takes nothing back", 0)
}

// TestAwait: who has given more than may wait goes on once it has gone, and the last who has
// any once all has, if as much was given in all. It does not wait where no cycle may be run,
// or addresses are not scarce.
func TestAwait(t *testing.T) {
	// Serial: whether a cycle runs is the process's (gopace.Collecting).
	for _, c := range []struct {
		name        string
		scarce      bool
		last, hold  bool
		gone        uint64 // what was given before, and has gone
		bytes, left uint64
	}{
		{"more than may", true, false, false, 0, 900, 0},
		{"as many as may", true, false, false, 900, 800, 800},
		{"the last of many, an eighth and one", true, true, false, 700, 101, 0},
		{"the last of many, an eighth", true, true, false, 701, 100, 100},
		{"the last of few", true, true, false, 0, 800, 800},
		{"none may be run", true, true, true, 0, 900, 900},
		{"not scarce", false, true, false, 0, 900, 900},
	} {
		s := newSystem(800)
		s.in.ended, s.in.marks = process.ended, func() bool { return false }
		s.in.scarce, s.in.ask = c.scarce, process.ask
		if c.hold {
			defer gopace.Hold()()
		}
		for gopace.Collecting() { // for the case before, and this one's bytes would go with it
			time.Sleep(100 * time.Microsecond)
		}
		s.in.put(waiting{sys: &s.System, base: 1000, size: c.bytes, due: s.in.ended() + 1})
		s.in.given = c.gone + c.bytes
		s.Await(time.Minute, c.last)
		if n := s.Waiting(); n != c.left {
			t.Errorf("%s: %d of %d bytes wait as it returns, want %d", c.name, n, c.bytes, c.left)
		}
		if n := s.in.givenSinceLast(); c.last && c.scarce && n != 0 {
			t.Errorf("%s: %d bytes count as given since", c.name, n)
		}
	}
}

// TestCyclesAreCountedNow: how many cycles have ended is asked of Go each time, and is no
// figure that somebody had before. By an older one a range would be taken for due at a cycle
// whose mark began before the range was given.
func TestCyclesAreCountedNow(t *testing.T) {
	// Serial: runs collections.
	for i := range 20 {
		was := process.ended()
		runtime.GC()
		if now := process.ended(); now <= was {
			t.Fatalf("cycle %d: %d have ended, and %d before it", i, now, was)
		}
	}
}

// over is called as a cycle that was asked for is over (gopace.EachOver).
var over atomic.Pointer[func()]

func init() {
	gopace.EachOver(func() {
		if f := over.Load(); f != nil {
			(*f)()
		}
	})
}

// TestAsksAnew: what is given while a cycle that was asked for sweeps still, as what a
// runtime had is that this cycle has found dropped, has another run once that one is over,
// and no more than that one, though each that gave some was refused it.
func TestAsksAnew(t *testing.T) {
	// Serial: counts the cycles that the process asks for.
	for gopace.Collecting() {
		time.Sleep(100 * time.Microsecond)
	}
	s := newSystem(800)
	s.in.scarce, s.in.ended, s.in.ask = true, process.ended, process.ask
	f := s.in.asksAnew
	over.Store(&f)
	defer over.Store(nil)
	begun := gopace.Begun()
	given := make(chan bool)
	if !gopace.Collect(func() {
		runtime.GC()
		for i := range 9 {
			s.GiveLate(uintptr(1000*i+1000), 100)
		}
		close(given)
	}, nil) {
		t.Fatal("no cycle is run")
	}
	<-given
	for end := time.Now().Add(10 * time.Second); s.Waiting() != 0 && time.Now().Before(end); {
		time.Sleep(time.Millisecond)
	}
	for gopace.Collecting() {
		time.Sleep(time.Millisecond)
	}
	if n, cycles := s.Waiting(), gopace.Begun()-begun; n != 0 || cycles != 2 {
		t.Errorf("%d of 900 bytes wait, after %d cycles, want none after 2", n, cycles)
	}
}

// TestRefusedAsksNoMore: what the system does not take back, more of it than may wait, has
// no cycle begun once those have run that it waited for, though each that ends looks again.
func TestRefusedAsksNoMore(t *testing.T) {
	// Serial: counts the cycles that the process asks for.
	for gopace.Collecting() {
		time.Sleep(100 * time.Microsecond)
	}
	s := newSystem(800)
	s.in.scarce, s.in.ended, s.in.ask = true, process.ended, process.ask
	s.refused = "release"
	var ends atomic.Int32
	f := func() {
		s.in.asksAnew()
		ends.Add(1)
	}
	over.Store(&f)
	defer over.Store(nil)
	run := func(gc func()) (cycles uint64) {
		begun, was := gopace.Begun(), ends.Load()
		if !gopace.Collect(gc, nil) {
			t.Fatal("no cycle is run")
		}
		for end := time.Now().Add(10 * time.Second); ends.Load() == was || gopace.Collecting(); {
			if time.Sleep(time.Millisecond); time.Now().After(end) {
				t.Fatalf("no end of it after %d cycles", gopace.Begun()-begun)
			}
		}
		return gopace.Begun() - begun
	}
	if n := run(func() { runtime.GC(); s.GiveLate(1000, 900) }); n != 2 {
		t.Errorf("%d cycles for what is given while the first sweeps, want 2", n)
	}
	for range 3 {
		if n := run(runtime.GC); n != 1 || s.Waiting() != 900 {
			t.Errorf("%d cycles, and %d bytes wait; want the one asked for, and the 900 refused", n, s.Waiting())
		}
	}
}

// TestMakeWhileAnotherReleases: a mapping is refused, and what waited is off the list by then,
// another having looked, but the system does not have it back yet. That is waited for.
func TestMakeWhileAnotherReleases(t *testing.T) {
	t.Parallel()
	type script struct {
		*system
		look func() // another's, which is releasing as it returns
	}
	for _, c := range []struct {
		name   string
		begin  func(s script)
		get    func(s script, asked int) // before it is refused
		cycle  func(s script)
		may    bool
		asked  int
		cycles int
	}{
		{name: "before the refusal", begin: func(s script) {
			s.GiveLate(1000, 100)
			s.next(true)
			s.next(false)
			s.look()
		}, may: true, asked: 2},
		{name: "as the mark that is waited for ends", begin: func(s script) {
			s.next(true)
			s.Give(1000, 100)
			s.atEnd = func() { s.look() }
			s.stop = s.reads + 20
		}, may: true, asked: 2},
		{name: "as the cycle that is run ends", begin: func(s script) { s.GiveLate(1000, 100) },
			cycle: func(s script) { s.look() }, may: true, asked: 2, cycles: 1},
		{name: "since the last look, and no cycle may be run", begin: func(s script) {
			s.next(true)
			s.Give(2000, 100)
			s.GiveLate(1000, 100)
			s.stop = s.reads + 20
		}, get: func(s script, asked int) {
			if asked == 2 {
				s.next(true)
				s.next(false)
				s.look()
			}
		}, asked: 3},
	} {
		s := script{system: newSystem(1000)}
		begun, over := make(chan bool), make(chan bool)
		var asked, askedThen atomic.Int32
		var released atomic.Bool
		s.look = func() {
			askedThen.Store(asked.Load())
			go func() { s.in.look(); close(over) }()
			<-begun
		}
		s.Release = func(base uintptr, _ uint64) error {
			if base != 1000 {
				return nil
			}
			begun <- true
			// Until the system has been asked again, too early, or long enough for that.
			for i := 0; i < 50 && asked.Load() <= max(askedThen.Load(), 1); i++ {
				time.Sleep(time.Millisecond)
			}
			released.Store(true)
			return nil
		}
		run := s.in.collect
		s.in.collect = func() bool {
			run()
			c.cycle(s)
			return true
		}
		c.begin(s)
		_, _, _, err := s.Make(200, func() (uintptr, error) {
			n := int(asked.Add(1))
			if released.Load() {
				return 1, nil
			}
			if c.get != nil {
				c.get(s, n)
			}
			return 0, errors.New("refused")
		}, func() bool { return c.may })
		if <-over; err != nil || int(asked.Load()) != c.asked || s.cycles != c.cycles {
			t.Errorf("%s: asked %d times, with %d cycles, want %d and %d: %v", c.name, asked.Load(), s.cycles, c.asked, c.cycles, err)
		}
	}
}

// TestReleaseThatEndsBadly: one that panics, or that the system refuses, is over all the same.
func TestReleaseThatEndsBadly(t *testing.T) {
	t.Parallel()
	for _, panics := range []bool{false, true} {
		s := newSystem(100)
		s.GiveLate(1000, 100)
		s.next(true)
		s.next(false)
		s.Release = func(uintptr, uint64) error {
			if panics {
				panic("release")
			}
			return errors.New("refused")
		}
		func() {
			defer func() { recover() }()
			s.in.look()
		}()
		s.Release = func(uintptr, uint64) error { return nil }
		if !s.in.releases.TryLock() {
			t.Fatalf("panics %v: the release is not over", panics)
		}
		s.in.releases.Unlock()
		if more := s.in.lookAll(); more {
			t.Errorf("panics %v: something waits still", panics)
		}
	}
}

// TestMakeUnderTheLock: the tests' look at locks (gopace.CheckLocks) has the list's too.
func TestMakeUnderTheLock(t *testing.T) {
	// Serial: how long is waited for a lock is the process's.
	defer gopace.CheckLocks(gopace.CheckLocks(time.Millisecond))
	s := newSystem(100)
	s.in.mu.Lock()
	defer s.in.mu.Unlock()
	defer func() {
		if said, _ := recover().(string); !strings.Contains(said, "addrwait's list is locked") {
			t.Errorf("panicked with %q", said)
		}
	}()
	s.Make(200, func() (uintptr, error) { return 1, nil }, may)
}

// TestCollectorEndsTheWait gives a range with the process's own list and has Go collect:
// what waits goes though nobody gives or makes anything more.
func TestCollectorEndsTheWait(t *testing.T) {
	// Serial: the collector's cycles.
	gone := make(chan string, 8)
	s := &System{Empty: func(uintptr, uint64) error { return nil }, Release: func(base uintptr, size uint64) error {
		gone <- fmt.Sprint(base, "+", size)
		return nil
	}}
	s.GiveLate(4096, 8192)
	if n := s.Waiting(); n != 8192 {
		t.Errorf("%d bytes wait, want 8192", n)
	}
	for end := time.Now().Add(time.Minute); ; {
		runtime.GC()
		select {
		case what := <-gone:
			if what != "4096+8192" || s.Waiting() != 0 {
				t.Errorf("the system has %s back and %d bytes wait", what, s.Waiting())
			}
			return
		case <-time.After(time.Millisecond):
			if time.Now().After(end) {
				t.Fatal("what was given waits still")
			}
		}
	}
}

// TestFlag reads the flag as Go collects: it is set while it marks, and unset else.
func TestFlag(t *testing.T) {
	// Serial: the collector's cycles.
	stop := make(chan bool)
	seen := make(chan bool)
	go func() {
		on, off := false, false
		for {
			select {
			case <-stop:
				seen <- on && off
				return
			default:
				if process.marks() {
					on = true
				} else {
					off = true
				}
				runtime.Gosched()
			}
		}
	}()
	keep := strings.Repeat("x", 1<<10)
	var many []*string
	for range 1 << 18 {
		s := keep
		many = append(many, &s)
	}
	for range 20 {
		runtime.GC()
	}
	runtime.KeepAlive(many)
	stop <- true
	if !<-seen {
		t.Error("Go's flag was not seen both set and unset through its collections")
	}
}
