package vm

import (
	"sync"
	"testing"
	"unsafe"

	"github.com/go-quickjs/go-quickjs/internal/heap"
)

// The first reads near a string's ends are counted in the string itself
// (nearPoint), as its code units are kept there, with no lock: so no two
// runtimes may hold one String. Runtimes that run one compiled program and
// take in one serialized message read the same constants, one of them
// empty, and the same texts at once, each from strings of its own, which
// the race detector says.
func TestStringEndsConcurrentRuntimes(t *testing.T) {
	t.Parallel()
	const src = `
		const text = "a\u00e9\ud83d\ude00\u754cbcdefghijklmnopq\u00e9\ud83d\ude00z", none = "";
		function ends(s) {
			let sum = 0;
			for (let n = 0; n < 4; n++)
				for (const i of [1, 2, 3, s.length - 3, s.length - 2, s.length >> 1])
					sum += s.charCodeAt(i) + s.codePointAt(i);
			return sum;
		}
		(message) => [ends(text), ends(message.text), none.charCodeAt(0), none.codePointAt(0)].join()`
	fn := compileForTest(t, src)
	first := newTestRuntime(t, Config{})
	defer first.Close()
	made, err := first.Run(compileForTest(t, `({text: "\u00e9".repeat(3) + "x".repeat(20) + "\ud83d\ude00\u00e9"})`))
	if err != nil {
		t.Fatal(err)
	}
	message, err := first.Serialize(made, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	runtimes := make([]*Runtime, 4)
	for i := range runtimes {
		runtimes[i] = newTestRuntime(t, Config{})
		defer runtimes[i].Close()
	}
	got := make([]string, len(runtimes))
	start := make(chan struct{})
	var wg sync.WaitGroup
	for i, r := range runtimes {
		wg.Go(func() {
			<-start
			read, err := r.Run(fn)
			if err != nil {
				t.Error(err)
				return
			}
			m, err := r.Deserialize(message, nil)
			if err != nil {
				t.Error(err)
				return
			}
			v, err := r.Call(read, Undefined, []Value{m})
			if err != nil {
				t.Error(err)
				return
			}
			got[i] = r.strGo(v.String())
		})
	}
	close(start)
	wg.Wait()
	for i, s := range got {
		if s != got[0] || s == "" {
			t.Errorf("runtime %d: %q, the first %q", i, s, got[0])
		}
	}
	// The strings are the runtimes' own, whatever their goroutines' order
	// let the detector see.
	seen := map[unsafe.Pointer]int{}
	for i, r := range runtimes {
		s := r.constString("a\u00e9\U0001f600\u754cbcdefghijklmnopq\u00e9\U0001f600z")
		p := r.heap.Ptr(heap.Ref(s))
		if j, ok := seen[p]; ok {
			t.Errorf("runtimes %d and %d hold one string", j, i)
		}
		seen[p] = i
	}
}
