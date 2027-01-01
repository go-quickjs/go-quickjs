//go:build quickjs_jit && !android && !ios && (((linux || windows) && amd64) || ((darwin || linux) && arm64))

package jit

import (
	"errors"
	"os"
	"os/exec"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"unsafe"
)

// The process is registered for the synchronizations before any test runs,
// so that arenas place code as they do in the long run; a test of the time
// before that says so (arenaMem's unready).
func init() {
	if syncsFetch {
		if err := new(arenaMem).syncFetch(1); err != nil {
			println("synchronize instruction fetch:", err.Error())
		}
	}
}

// placeRun is place, its code synchronized and ready to run.
func placeRun(a *Arena, code []byte) ([]byte, error) {
	placed, err := a.place(code)
	if err == nil {
		err = a.synchronize(placed.at, placed.code)
	}
	if err != nil {
		return nil, err
	}
	return placed.run(), nil
}

// needSync skips a test of what only an arena whose code waits for the
// threads does.
func needSync(t *testing.T) {
	t.Helper()
	if !syncsFetch {
		t.Skip("code waits for no synchronization on this architecture; the quickjs_verify tag has it do so")
	}
}

// allRan gives a its range, every page of it as if it had held code.
func allRan(t *testing.T, a *Arena) {
	t.Helper()
	r, err := a.grow(chunkBytes)
	if err != nil {
		t.Fatal(err)
	}
	if writeWindows && !r.ran.all {
		if err := makeExecutable(r.mem); err != nil {
			t.Fatal(err)
		}
	}
	r.ran.all = true
}

// panicOf is what f panics with, "" for nothing.
func panicOf(f func()) (text string) {
	defer func() {
		if r := recover(); r != nil {
			text = r.(string)
		}
	}()
	f()
	return ""
}

// TestFetchSyncLeftOut leaves the synchronization out after each kind of
// placing in pages that ran code before, and has the makers of code panic
// rather than publish it; and gives it, and has them not.
func TestFetchSyncLeftOut(t *testing.T) {
	// Serial: holds the process's synchronizations.
	needSync(t)
	code := storeConst(1)
	const want = "jit: code published before the process's threads were synchronized with its flush"
	for _, c := range []struct {
		name  string
		place func(a *Arena) (at uint64, make func())
	}{
		{"place", func(a *Arena) (uint64, func()) {
			f, err := a.place(code)
			if err != nil {
				t.Fatal(err)
			}
			return f.at, func() { newRawCode(a, f) }
		}},
		{"placeApart", func(a *Arena) (uint64, func()) {
			f, err := a.placeApart([][]byte{code, code})
			if err != nil {
				t.Fatal(err)
			}
			return f.at, func() { rawCodes(a, f) }
		}},
	} {
		for _, reuse := range []bool{false, true} {
			a := NewArena()
			if reuse {
				a = NewReusingArena()
			}
			// Every page of the arena's as if it had held code.
			allRan(t, a)
			fetchSyncs.mu.Lock()
			at, publish := c.place(a)
			got := panicOf(publish)
			fetchSyncs.mu.Unlock()
			if got != want {
				t.Fatalf("%s, reusing %v: published without a synchronization, panic %q", c.name, reuse, got)
			}
			if err := a.mem.syncFetch(at); err != nil {
				t.Fatal(err)
			}
			if got := panicOf(publish); got != "" {
				t.Fatalf("%s, reusing %v: panic %q after the synchronization", c.name, reuse, got)
			}
		}
	}
}

// TestFetchSyncShared has placings that wait at once served by one call of
// the system.
func TestFetchSyncShared(t *testing.T) {
	// Serial: counts the process's synchronizations.
	needSync(t)
	const n = 16
	m := new(arenaMem)
	fetchSyncs.mu.Lock()
	before := fetchSyncs.begun.Load()
	var wg sync.WaitGroup
	errs := make([]error, n)
	for i := range errs {
		at := fetchSyncs.begun.Load() + 1
		wg.Go(func() { errs[i] = m.syncFetch(at) })
	}
	fetchSyncs.mu.Unlock()
	wg.Wait()
	if err := errors.Join(errs...); err != nil {
		t.Fatal(err)
	}
	if got := fetchSyncs.begun.Load() - before; got != 1 {
		t.Fatalf("%d placings waiting at once made %d calls of the system, want 1", n, got)
	}
}

// TestFetchSyncAtOnce has many arenas place code in pages that ran code
// before, at once, and run it: each finds its own code, after no more
// synchronizations than placings.
func TestFetchSyncAtOnce(t *testing.T) {
	// Serial: counts the process's synchronizations.
	needSync(t)
	const workers, placings = 8, 200
	before := fetchSyncs.begun.Load()
	var wg sync.WaitGroup
	for w := range workers {
		wg.Go(func() {
			a := NewReusingArena()
			for i := range placings {
				v := uint16(w*placings + i)
				c, err := PlaceRaw(a, storeConst(v))
				if err != nil {
					t.Error(err)
					return
				}
				var out uint64
				c.Enter(unsafe.Pointer(&out))
				if out != uint64(v) {
					t.Errorf("worker %d's code %d stored %d, want %d", w, i, out, v)
				}
				if err := c.Close(); err != nil {
					t.Error(err)
				}
			}
		})
	}
	wg.Wait()
	made := fetchSyncs.begun.Load() - before
	if made == 0 || made > workers*placings {
		t.Fatalf("%d placings made %d synchronizations", workers*placings, made)
	}
	t.Logf("%d placings made %d synchronizations", workers*placings, made)
}

// TestFetchSyncFails has the system refuse the synchronization: nothing is
// placed, and the arena holds nothing.
func TestFetchSyncFails(t *testing.T) {
	t.Parallel()
	needSync(t)
	a := NewArena()
	allRan(t, a)
	refused := errors.New("refused")
	a.mem.fault = func(call sysCall, _ []byte) error {
		if call == sysSyncFetch {
			return refused
		}
		return nil
	}
	// No other test's call may serve these placings.
	fail := func(name string, place func() error) {
		for range 100 {
			err := place()
			if err == nil {
				continue // served by another test's
			}
			if !errors.Is(err, refused) || !errors.Is(err, ErrUnavailable) {
				t.Fatalf("%s: %v, want ErrUnavailable and the system's error", name, err)
			}
			if _, live := a.Mapped(); live != 0 {
				t.Fatalf("%s: %d bytes left placed", name, live)
			}
			return
		}
		t.Fatalf("%s: never refused", name)
	}
	fail("PlaceRaw", func() error {
		c, err := PlaceRaw(a, storeConst(1))
		if err == nil {
			c.Close()
		}
		return err
	})
	fail("PlaceRawApart", func() error {
		cs, err := PlaceRawApart(a, storeConst(1), storeConst(2))
		for _, c := range cs {
			c.Close()
		}
		return err
	})
}

// TestFreshPages checks which placings go without a synchronization: those
// in pages never executable, at addresses never executable. It runs itself
// as a process of its own, since code any other test of this one's placed
// and gave back makes every later address one that may have been.
func TestFreshPages(t *testing.T) {
	const child = "QUICKJS_FRESH_PAGES"
	if os.Getenv(child) == "" {
		t.Parallel()
		needSync(t)
		exe, err := os.Executable()
		if err != nil {
			t.Fatal(err)
		}
		cmd := exec.Command(exe, "-test.run=^TestFreshPages$", "-test.v")
		cmd.Env = append(os.Environ(), child+"=1")
		out, err := cmd.CombinedOutput()
		if err != nil || !strings.Contains(string(out), "--- PASS: TestFreshPages") {
			t.Fatalf("%v\n%s", err, out)
		}
		t.Logf("%s", out)
		return
	}
	code := storeConst(1)
	if checksFetch {
		// The record the checking builds keep finds each of the mistakes a
		// placing that waits for nothing could make. Its arena is kept, so
		// that the next has addresses of its own.
		wrong := NewArena()
		defer wrong.ReleaseEmpty()
		if _, err := wrong.place(code); err != nil {
			t.Fatal(err)
		}
		wrong.mem.wrong = wrongFresh
		if got := panicOf(func() { wrong.place(code) }); !strings.Contains(got, "made executable 2 times") {
			t.Fatalf("code in a page that ran before, placed as fresh: panic %q", got)
		}
		wrong.mem.wrong = 0
		if writeWindows {
			// Its page filled, so that the batch is on the next.
			if _, err := wrong.place(make([]byte, os.Getpagesize()-2*codeAlign)); err != nil {
				t.Fatal(err)
			}
		}
		wrong.mem.wrong = wrongOrder
		if got := panicOf(func() { wrong.placeApart([][]byte{code}) }); !strings.Contains(got, "were flushed before it was sealed") {
			t.Fatalf("code sealed before its flush: panic %q", got)
		}
	}
	if writeWindows {
		freshInWindows(t)
		return
	}
	// The arena's goroutine is held before it makes a spare, so that the
	// chunk given back below is one, and not a third.
	a := NewArena()
	gate := make(chan struct{})
	a.mem.fillGate = gate
	place := func(what string, fresh bool) []byte {
		t.Helper()
		f, err := a.place(code)
		if err != nil {
			t.Fatal(err)
		}
		if (f.at == 0) != fresh {
			t.Fatalf("%s: waits for synchronization %d, fresh is to be %v", what, f.at, fresh)
		}
		return f.code
	}
	apart := func(what string, fresh bool) []byte {
		t.Helper()
		f, err := a.placeApart([][]byte{code, code})
		if err != nil {
			t.Fatal(err)
		}
		if (f.at == 0) != fresh {
			t.Fatalf("%s: waits for synchronization %d, fresh is to be %v", what, f.at, fresh)
		}
		for _, c := range f.code[1:] {
			a.release(c)
		}
		return f.code[0]
	}
	reserve := func(what string, fresh bool) []byte {
		t.Helper()
		r, err := a.ReserveApart(4096)
		if err != nil {
			t.Fatal(err)
		}
		r.Start()
		r.B = append(r.B, code...)
		old := !a.mem.rangeOf(r.room).neverRan(r.c.mem[r.from&^(os.Getpagesize()-1):][:os.Getpagesize()])
		if old == fresh {
			t.Fatalf("%s: its page counted as run %v", what, old)
		}
		cs, err := r.Place([][]byte{r.B[:len(code)]})
		if err != nil {
			t.Fatal(err)
		}
		return cs[0].code
	}
	var held [][]byte
	held = append(held, place("the first code", true))
	held = append(held, place("code in the same page", false))
	held = append(held, apart("a batch on the next page", true))
	held = append(held, place("code after the batch", false))
	held = append(held, reserve("a reservation on the next page", true))
	// Before the system is ready, code goes on a page of its own instead.
	a.mem.unready = true
	held = append(held, place("code placed before the system is ready", true))
	held = append(held, place("the next", true))
	a.mem.unready = false
	held = append(held, place("code in the last one's page", false))
	for _, c := range held {
		if err := a.release(c); err != nil {
			t.Fatal(err)
		}
	}
	if n := a.Chunks(); n != 0 {
		t.Fatalf("%d chunks left", n)
	}
	// The chunk given back is a spare, and taken again first.
	first := uintptr(unsafe.Pointer(&held[0][0]))
	again := place("code in a chunk used before", false)
	if at := uintptr(unsafe.Pointer(&again[0])); at != first {
		t.Fatalf("the chunk is at %#x, not taken again at %#x", at, first)
	}
	a.mem.unready = true
	held = [][]byte{again, place("code in it before the system is ready", false), apart("a batch in it", false), reserve("a reservation in it", false)}
	a.mem.unready = false
	for _, c := range held {
		if err := a.release(c); err != nil {
			t.Fatal(err)
		}
	}
	// Such a chunk is not taken again before the system is ready, while
	// others are free.
	a.mem.unready = true
	other := place("code placed when the chunks used before are spares", true)
	a.mem.unready = false
	if err := a.release(other); err != nil {
		t.Fatal(err)
	}
	// The range given back, as a closed runtime's is, and its addresses
	// handed out to another arena.
	close(gate)
	for a.ReleaseEmpty(); a.Ranges() != 0; a.ReleaseEmpty() {
		runtime.Gosched()
	}
	same := false
	for range 20 {
		a = NewArena()
		c := place("code in another arena after a range was given back", false)
		r := a.mem.rangesOf()[0]
		same = same || first >= r.base && first < r.base+uintptr(len(r.mem))
		if err := a.release(c); err != nil {
			t.Fatal(err)
		}
		a.ReleaseEmpty()
	}
	t.Logf("the addresses given back came again: %v", same)
}

// freshInWindows is TestFreshPages where code is written in a thread's
// window: a page is executable once code in it was sealed, for good, code in
// one that is waits, and code goes on the next page where that leaves little
// of the page before it.
func freshInWindows(t *testing.T) {
	page := os.Getpagesize()
	run := func(what string, a *Arena, fresh bool, codes ...[]byte) [][]byte {
		t.Helper()
		var f flushed[[][]byte]
		var err error
		if len(codes) > 1 {
			f, err = a.placeApart(codes)
		} else {
			var one flushed[[]byte]
			one, err = a.place(codes[0])
			f = flushed[[][]byte]{[][]byte{one.code}, one.at}
		}
		if err != nil {
			t.Fatalf("%s: %v", what, err)
		}
		if (f.at == 0) != fresh {
			t.Fatalf("%s: waits for synchronization %d, fresh is to be %v", what, f.at, fresh)
		}
		if err := a.synchronize(f.at, f.code...); err != nil {
			t.Fatal(err)
		}
		for i, c := range f.run() {
			var out uint64
			enterRaw(&c[0], unsafe.Pointer(&out))
			if out != 7 {
				t.Fatalf("%s: code %d stored %d", what, i, out)
			}
		}
		return f.code
	}
	// code is n bytes that store 7.
	code := func(n int) []byte { return append(storeConst(7), make([]byte, n-len(storeConst(7)))...) }
	at := func(b []byte) uintptr { return uintptr(unsafe.Pointer(&b[0])) }

	// A range the system makes no page executable in later is mapped so
	// whole, and everything waits.
	refused := NewArena()
	refused.mem.fault = func(call sysCall, _ []byte) error {
		if call == sysExecutable {
			return errors.New("refused")
		}
		return nil
	}
	run("the first code where pages cannot be made executable", refused, false, code(64))
	run("a long one", refused, false, code(3*page))
	run("a batch", refused, false, code(page), code(64))
	if !refused.mem.rangesOf()[0].ran.all {
		t.Fatal("a range mapped executable is not counted as run")
	}

	for _, reuse := range []bool{false, true} {
		a := NewArena()
		if reuse {
			a = NewReusingArena()
		}
		var held [][]byte
		var first uintptr
		// put places codes, off bytes past the first code, or, with none given,
		// anywhere.
		put := func(what string, fresh bool, off int, codes ...[]byte) {
			t.Helper()
			got := run(what, a, fresh, codes...)
			if held = append(held, got...); first == 0 {
				first = at(got[0])
			}
			if b := at(got[0]); off >= 0 && b != first+uintptr(off) {
				t.Fatalf("%s at %#x, want %d past %#x", what, b, off, first)
			}
		}
		put("the first code", true, 0, code(64))
		put("a second", false, 64, code(64))
		put("a long one", false, 128, code(8*page))
		// Three pages of the ten may go unused, less what they have.
		put("a small one after it", true, 9*page, code(64))
		put("a batch", true, 10*page, code(64), code(64))
		if !reuse {
			put("a small one with a quarter left unused", false, 10*page+128, code(64))
			if left := a.open.left; left != 2*page-128-64 {
				t.Fatalf("%d bytes left unused", left)
			}
		} else {
			put("a small one in what was left unused", false, 8*page+128, code(64))
		}

		// A page the system refuses to make executable holds no code, and
		// is asked for again.
		refuse := true
		a.mem.fault = func(call sysCall, _ []byte) error {
			if call == sysExecutable && refuse {
				return errors.New("refused")
			}
			return nil
		}
		if _, err := a.place(code(2 * page)); err == nil {
			t.Fatal("placed in pages the system does not make executable")
		}
		refuse = false
		put("the same once it does", false, -1, code(2*page))

		// A chunk given back is not a spare: the next is one that never ran.
		for _, c := range held {
			if err := a.release(c); err != nil {
				t.Fatal(err)
			}
		}
		if n := a.Chunks(); n != 0 {
			t.Fatalf("%d chunks left", n)
		}
		held = nil
		put("code after every chunk was given back", true, -1, code(64))
		if err := a.release(held[0]); err != nil {
			t.Fatal(err)
		}
	}

	// Once a range that held code is given back, the addresses of the next
	// may be its, and all its code waits.
	a := NewArena()
	c := run("code in an arena to be closed", a, true, code(64))
	if err := a.release(c[0]); err != nil {
		t.Fatal(err)
	}
	for a.ReleaseEmpty(); a.Ranges() != 0; a.ReleaseEmpty() {
		runtime.Gosched()
	}
	b := NewArena()
	run("code in another arena after a range was given back", b, false, code(64))
	run("a long one there", b, false, code(3*page))
}

// TestRunWhileWritten has threads run code in a page as soon as it is placed
// there, and while more is placed beside it: the first access of a page made
// executable since it was mapped is the placing's own (enterPages). Without
// that, macOS fails an access of theirs with a bus error, which ends the
// process.
func TestRunWhileWritten(t *testing.T) {
	t.Parallel()
	if !writeWindows {
		t.Skip("no code is placed in a page while code in it runs")
	}
	pages := 2000
	if testing.Short() {
		pages = 500
	}
	for _, c := range []struct {
		name string
		make func(t *testing.T) *Arena
	}{
		{"a runtime's arena", func(*testing.T) *Arena { return NewArena() }},
		{"a module's arena", func(*testing.T) *Arena { return NewReusingArena() }},
		{"a range whose addresses ran", func(t *testing.T) *Arena { a := NewArena(); allRan(t, a); return a }},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			runWhileWritten(t, c.make(t), pages)
		})
	}
}

// runWhileWritten is TestRunWhileWritten in a, over as many pages.
func runWhileWritten(t *testing.T, a *Arena, pages int) {
	page := os.Getpagesize()
	var cur atomic.Pointer[byte]
	var stop atomic.Bool
	var runs atomic.Int64
	var wg sync.WaitGroup
	for range 3 {
		wg.Go(func() {
			var out uint64
			for !stop.Load() {
				p := cur.Load()
				if p == nil {
					continue
				}
				for range 200 {
					enterRaw(p, unsafe.Pointer(&out))
				}
				if out != 7 {
					t.Errorf("stored %d", out)
				}
				runs.Add(1)
			}
		})
	}
	code := storeConst(7)
	for range pages {
		// On a page of its own, since the code before filled its page.
		c, err := a.placeApart([][]byte{code, make([]byte, page-4096-codeAlign)})
		if err == nil {
			err = a.synchronize(c.at, c.code...)
		}
		if err != nil {
			t.Fatal(err)
		}
		cur.Store(&c.run()[0][0])
		for n := runs.Load(); runs.Load() < n+4; {
		}
		// As if as much was left unused as may be: the rest of the page.
		a.open.left = 1 << 30
		if _, err := placeRun(a, append(storeConst(6), make([]byte, 4096-codeAlign)...)); err != nil {
			t.Fatal(err)
		}
	}
	stop.Store(true)
	wg.Wait()
}

// TestLeavesRest checks how much an arena leaves unused for its code to wait
// for no thread.
func TestLeavesRest(t *testing.T) {
	t.Parallel()
	page := os.Getpagesize()
	a := &Arena{}
	for _, c := range []struct {
		used, left, free, rest int
		want                   bool
	}{
		{0, 0, 0, 64, false},
		{page, 0, 0, page / restShare, true},
		{page, 0, 0, page/restShare + 64, false},
		{page - 64, 0, 0, page / restShare, true},
		{8 * page, page, 0, page, true},
		{8 * page, page, 64, page, false},
		{8 * page, page + 64, 0, page, false},
	} {
		// In two chunks, the first a page's.
		a.chunks = []*chunk{{used: min(c.used, page)}, {used: max(c.used-page, 0), left: c.left, free: []span{{0, c.free}}}}
		if got := a.leavesRest(c.rest); got != c.want {
			t.Errorf("%d bytes used, %d left and %d free: %d more left %v, want %v", c.used, c.left, c.free, c.rest, got, c.want)
		}
	}
}
