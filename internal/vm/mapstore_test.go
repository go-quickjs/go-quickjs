package vm

import (
	"fmt"
	"testing"

	"github.com/go-quickjs/go-quickjs/internal/heap"
)

// A collection's storage follows what it holds, not everything it has ever
// held: a Map used as a queue, or a Set cleared again and again, keeps a list
// and an index the size of its live entries. Deleted entries used to stay in
// the list for good, so iterating an empty Map walked every key it had had,
// and clear, which marked each of them again, made a Set cleared after every
// few additions quadratic.
func TestMapStorageBounded(t *testing.T) {
	t.Parallel()
	r := newTestRuntime(t, Config{})
	defer r.Close()
	sc := r.heap.OpenHandleScope()
	defer r.heap.CloseHandleScope(sc)

	newOwned := func() *jsMap {
		o := r.newObj(r.proto.mapProto, ClassMap)
		r.heap.PinValue(Obj(o).HeapValue())
		m := newJSMap(r)
		r.objSetData(o, m)
		return m
	}

	queue := newOwned()
	for i := 0; i < 100000; i++ {
		queue.set(r, Int(i), Int(i))
		if i >= 10 {
			if !queue.delete(Int(i - 10)) {
				t.Fatalf("delete %d found nothing", i-10)
			}
		}
	}
	if queue.size != 10 || queue.entriesLen > 64 || queue.entriesCap > 256 || len(queue.index) > 256 {
		t.Errorf("queue of 10: size %d, entries %d (cap %d), index %d",
			queue.size, queue.entriesLen, queue.entriesCap, len(queue.index))
	}
	for i := 99990; i < 100000; i++ {
		if v, ok := queue.get(r, Int(i)); !ok || v.Number() != float64(i) {
			t.Fatalf("get %d = %v %v", i, v, ok)
		}
	}

	set := newOwned()
	for i := 0; i < 100000; i++ {
		k := Str(r.newString(string(rune('a' + i%10))))
		set.set(r, k, k)
		if i%10 == 9 {
			set.clear()
		}
	}
	if set.size != 0 || set.entriesCap > 64 || len(set.index) > 64 {
		t.Errorf("cleared set: size %d, entries cap %d, index %d", set.size, set.entriesCap, len(set.index))
	}

	// A map that grew large and then emptied gives the room back.
	big := newOwned()
	for i := 0; i < 50000; i++ {
		big.set(r, Int(i), Undefined)
	}
	for i := 0; i < 50000; i++ {
		big.delete(Int(i))
	}
	if big.size != 0 || big.entriesCap > 64 || len(big.index) > 64 {
		t.Errorf("emptied map: size %d, entries cap %d, index %d", big.size, big.entriesCap, len(big.index))
	}
}

// TestMapIsWholeWhereTheHeapIsFull: a Map whose entries the engine's heap has no room for, as
// it grows or as it gives back what it no longer needs, is as it was: each entry is found
// by its key. The refusal ends the runtime, so that no script sees the Map again, and what
// runs as it ends finds none half changed.
func TestMapIsWholeWhereTheHeapIsFull(t *testing.T) {
	t.Parallel()
	const full = 1 << 16 // the entries that an index of 2^17 slots holds: a storage of 1 MB
	for _, shrinks := range []bool{false, true} {
		t.Run(fmt.Sprintf("it gives back %v", shrinks), func(t *testing.T) {
			t.Parallel()
			r := newTestRuntime(t, Config{HeapHooks: &heap.ReserveHooks{MaxCageBytes: 32 << 20}})
			m := newJSMap(r)
			// refused reports whether run came to an allocation with no room for it.
			refused := func(run func()) (is bool) {
				defer func() {
					if p := recover(); p != nil {
						if is = p == any(ErrMemoryLimit) && r.heap.Exhausted(); !is {
							panic(p)
						}
					}
				}()
				run()
				return false
			}
			for i := range full {
				m.set(r, Int(i), Int(-i))
			}
			if !refused(func() {
				for range 1000 {
					_, _ = r.heap.AllocValueArray(heap.KindValueArray, 30000) // 240 KB
				}
			}) {
				t.Fatal("the heap is not full")
			}
			from, to, gen := 0, full, m.gen
			if !refused(func() {
				if !shrinks {
					m.set(r, Int(to), Int(-to))
					return
				}
				for from < full {
					from++
					m.delete(Int(from - 1))
				}
			}) {
				t.Fatalf("the Map was given room with %d entries of %d", m.size, full)
			}
			if shrinks && (m.gen == gen || from <= full/2) {
				t.Fatalf("refused with %d deleted, want more than half deleted, and the list made denser once", from)
			}
			if m.size != to-from {
				t.Errorf("there are %d entries, want %d", m.size, to-from)
			}
			for i := range full + 1 {
				v, ok := m.get(r, Int(i))
				if want := i >= from && i < to; ok != want || ok && v != Int(-i) {
					t.Fatalf("with %d to %d there, %d is %v, %v", from, to, i, v, ok)
				}
			}
		})
	}
}

// A string key is hashed by its text, whatever made the string: a key of
// every length up to past maphash's, each made as a flat string, a rope
// and a slice of a longer one, finds the entry its equal made, through the
// rebuilds a map filled from empty makes and those its deletions make.
func TestMapStringKeysByText(t *testing.T) {
	t.Parallel()
	r := newTestRuntime(t, Config{})
	defer r.Close()
	v, err := r.Run(compileForTest(t, `
		const bad = []
		const text = n => { let s = ''; for (let i = 0; i < n; i++) s += String.fromCharCode(97 + (i * 7 + n) % 26); return s }
		const m = new Map()
		for (let n = 0; n <= 40; n++) m.set(text(n), n)
		for (let n = 0; n <= 40; n++) {
			const t = text(n), h = n >> 1
			const forms = [t, t.slice(0, h) + t.slice(h), ('#' + t + '#').slice(1, n + 1), [...t].join('')]
			for (const f of forms) if (m.get(f) !== n) bad.push(n + ': ' + JSON.stringify(f) + ' -> ' + m.get(f))
		}
		for (let n = 0; n <= 40; n += 2) m.delete(text(n))
		for (let n = 0; n <= 40; n++) if (m.has(text(n)) !== (n % 2 === 1)) bad.push('after deletes ' + n)
		const u = new Map([['\u00e9t\u00e9', 1], ['\ud83d\ude00', 2], ['caf\u00e9 au lait \u2615', 3]])
		if (u.get('\u00e9' + 't\u00e9') !== 1 || u.get('\ud83d' + '\ude00') !== 2 || u.get('caf\u00e9 au lait ' + '\u2615') !== 3) bad.push('non-ASCII')
		bad.push(m.size)
		bad.join(';')`))
	if err != nil {
		t.Fatal(err)
	}
	if s := r.strGo(v.String()); s != "20" {
		t.Fatalf("got %q, want %q", s, "20")
	}
}

// Keys equal as strings hash alike, and the short path spreads the keys a
// script makes of numbers over the index as a random function would:
// 100,000 keys into 65,536 places fill 1 - e^(-100000/65536) of them,
// 51,290.
func TestStrKeyHash(t *testing.T) {
	r := newTestRuntime(t, Config{})
	defer r.Close()
	seen := map[uint32]bool{}
	for i := 0; i < 100000; i++ {
		s := Str(r.newString(itoaForTest(i)))
		h := keyHash(r, s)
		if h != keyHash(r, Str(r.newString(itoaForTest(i)))) {
			t.Fatalf("%d hashed two ways", i)
		}
		seen[h&0xFFFF] = true
	}
	if len(seen) < 50500 {
		t.Errorf("100,000 keys took %d of 65,536 low halves", len(seen))
	}
}

func itoaForTest(i int) string {
	if i == 0 {
		return "0"
	}
	var b []byte
	for ; i > 0; i /= 10 {
		b = append([]byte{byte('0' + i%10)}, b...)
	}
	return string(b)
}

func TestSetIteratorChangesDuringAdd(t *testing.T) {
	t.Parallel()
	r := newTestRuntime(t, Config{})
	defer r.Close()
	v, err := r.Run(compileForTest(t, `
		const a = [1, 2, 3, 4], it = a.values(), log = [];
		it.return = function () { log.push('close', this.next().value); return {}; };
		class S extends Set {
			add(v) {
				log.push(v);
				if (v === 1) {
					log.push(it.next().value);
					Object.defineProperty(a, 2, { get() { return 9; } });
				} else {
					throw new RangeError();
				}
			}
		}
		try { new S(it); } catch (e) { log.push(e.name); }
		log.join(',')
	`))
	if err != nil {
		t.Fatal(err)
	}
	if got := r.strGo(v.String()); got != "1,2,9,close,4,RangeError" {
		t.Fatalf("iterator trace: %s", got)
	}
}

func TestSetIteratorExhaustedDuringAdd(t *testing.T) {
	t.Parallel()
	r := newTestRuntime(t, Config{})
	defer r.Close()
	v, err := r.Run(compileForTest(t, `
		const a = [1, 2], it = a.values(), log = [];
		const next = it.next.bind(it);
		class S extends Set {
			add(v) {
				log.push(v);
				if (v === 1) {
					it.next = () => { throw "next read twice"; };
					a.push(3);
				} else if (v === 3) {
					log.push(next().done);
					a.push(4);
				}
			}
		}
		new S(it);
		log.join(',')
	`))
	if err != nil {
		t.Fatal(err)
	}
	if got := r.strGo(v.String()); got != "1,2,3,true" {
		t.Fatalf("iterator trace: %s", got)
	}
}

// The reservation must never exceed ordinary growth, including for
// long prefixes with few distinct keys. Insertion order is unchanged.
func TestSetPrefixGrowth(t *testing.T) {
	t.Parallel()
	r := newTestRuntime(t, Config{})
	defer r.Close()
	for _, n := range []int{1, 2, 3, 4, 5, 16, 17, 64, 65, 128, 256, 257, 1024} {
		ordinary := jsMap{rt: r}
		batch := jsMap{rt: r}
		var input []Value
		for i := 0; i < 3*n; i++ {
			v := Int((i * 1031) % n)
			input = append(input, v)
			ordinary.addValue(v)
		}
		if seedSetPrefix[struct{}](&batch, input) != len(input) || batch.size != ordinary.size ||
			batch.entriesCap > ordinary.entriesCap || len(batch.index) > len(ordinary.index) {
			t.Fatalf("growth with %d distinct keys", n)
		}
		for i := 0; i < ordinary.entriesLen; i++ {
			if batch.lookup(ordinary.entryKey(i)) != i || batch.seqs[i] != ordinary.seqs[i] {
				t.Fatalf("entry %d of %d", i, n)
			}
		}
	}
}

func TestSetPrefixResumesAtHole(t *testing.T) {
	t.Parallel()
	r := newTestRuntime(t, Config{})
	defer r.Close()
	v, err := r.Run(compileForTest(t, `
		const o = {}, sym = Symbol();
		const a = [o, sym, NaN, -0, , 0, NaN, o, sym, "s", 3n];
		const p = Object.getPrototypeOf(a.values()), next = p.next;
		Object.defineProperty(Array.prototype, 4, {configurable:true, get() {
			delete Array.prototype[4];
			p.next = () => { throw "next read twice" };
			a.push("last");
			return "s";
		}});
		const s = new Set(a);
		p.next = next;
		const k = [...s];
		[k.length, k[0]===o, k[1]===sym, Number.isNaN(k[2]), Object.is(k[3],0), ...k.slice(4)].join('|')
	`))
	if err != nil {
		t.Fatal(err)
	}
	if got := r.strGo(v.String()); got != "7|true|true|true|true|s|3|last" {
		t.Fatal(got)
	}
}

func TestMapPrefixResumesAtGetter(t *testing.T) {
	t.Parallel()
	r := newTestRuntime(t, Config{})
	defer r.Close()
	v, err := r.Run(compileForTest(t, `
 const k={}, a=[[k,1],[-0,2],[NaN,3],[k,4],["s",5],[0,6]];
 const p=Object.getPrototypeOf(a.values()), next=p.next;
 Object.defineProperty(a[4], 0, {get(){
   p.next=()=>{throw "next read twice"};
   a[5][1]=7;
   a.push([NaN,8]);
   return "s";
 }});
 const m=new Map(a);
 p.next=next;
 const keys=[...m.keys()];
 [keys[0]===k,Object.is(keys[1],0),Number.isNaN(keys[2]),keys[3],...m.values()].join("|")
 `))
	if err != nil {
		t.Fatal(err)
	}
	if got := r.strGo(v.String()); got != "true|true|true|s|4|7|8|5" {
		t.Fatal(got)
	}
}

// Reaching an interrupt on the final next must still poll, even when
// the constructor has read every element without making an iterator.
func TestSetPrefixBudget(t *testing.T) {
	t.Parallel()
	r := newTestRuntime(t, Config{})
	defer r.Close()
	for n := 0; n <= 5; n++ {
		src := Obj(r.newArrayFrom([]Value{Int(0), Int(1), Int(2), Int(3), Int(4)}[:n]))
		for budget := 1; budget <= 3*n+4; budget++ {
			r.interruptCounter = budget
			m := jsMap{rt: r}
			add := func(v Value) error {
				if err := r.tick(); err != nil {
					return err
				}
				m.addValue(v)
				return nil
			}
			if err := seedArray[struct{}](r, src, &m, add, seedSetPrefix[struct{}]); err != nil {
				t.Fatal(err)
			}
			got := r.interruptCounter
			if m.size != n {
				t.Fatalf("length %d, budget %d: size %d", n, budget, m.size)
			}
			r.interruptCounter = budget
			for i := 0; i < 3*n+2; i++ {
				if err := r.tick(); err != nil {
					t.Fatal(err)
				}
			}
			if got != r.interruptCounter {
				countErrorf(t, "length %d, budget %d: %d ticks left, want %d", n, budget, got, r.interruptCounter)
			}
		}
	}
}

func TestMapPrefixClosesAtInvalidEntry(t *testing.T) {
	t.Parallel()
	r := newTestRuntime(t, Config{})
	defer r.Close()
	v, err := r.Run(compileForTest(t, `
		const a = [[0, 1], [2, 3], null, [4, 5]];
		let closed = 0, key;
		Object.getPrototypeOf(a.values()).return = function() {
			closed++;
			key = this.next().value[0];
			return {};
		};
		try { new Map(a) } catch (e) {
			[e instanceof TypeError, closed, key].join("|")
		}
	`))
	if err != nil {
		t.Fatal(err)
	}
	if got := r.strGo(v.String()); got != "true|1|4" {
		t.Fatal(got)
	}
}

// Start a probe at the last slot and give unequal keys the same hash.
// An equal key beyond the wrap changes the Map's value in place. The
// Set keeps the first value, even for distinct strings of equal text.
func TestMapSeedCollision(t *testing.T) {
	t.Parallel()
	r := newTestRuntime(t, Config{})
	defer r.Close()
	for _, replace := range []bool{false, true} {
		held := r.heap.OpenHandleScope()
		m := jsMap{rt: r, index: make([]mapSlot, 8)}
		m.growEntries(4)
		const text = "a long string for the second key"
		first := Str(r.newString(text))
		r.heap.PinValue(first.HeapValue())
		again := Str(r.newString(text))
		r.heap.PinValue(again.HeapValue())
		sc := seedCache{m: &m}
		sc.refresh()
		sc.put(Int(1), Int(1), 7, replace)
		sc.put(first, first, 7, replace)
		v, want := again, first
		if replace {
			v, want = Int(3), Int(3)
		}
		sc.put(again, v, 7, replace)
		sc.flush()
		if m.size != 2 || m.seq != 2 || m.index[7].at != 1 || m.index[0].at != 2 ||
			!m.entryKey(1).sameBits(first) || !m.entryVal(1).sameBits(want) {
			t.Fatalf("replace %v: %+v", replace, m)
		}
		r.heap.CloseHandleScope(held)
	}
}
