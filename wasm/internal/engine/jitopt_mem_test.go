//go:build quickjs_jit && !android && !ios && ((amd64 && (linux || windows)) || (arm64 && (darwin || linux)))

package engine

import (
	"errors"
	"fmt"
	"math/rand/v2"
	"strings"
	"testing"
)

// optSameAsInterpreter is sameAsInterpreter with every function the
// optimizing tier accepts optimized at its first compile, each function it
// calls having to be optimized.
func optSameAsInterpreter(t *testing.T, src string, calls []jitCall) {
	t.Helper()
	sameAsInterpreterIn(t, tierInstance(t, src, 0), src, calls, optimized)
}

// The optimizing tier's accesses of every kind of memory -- memories other
// than 0, of i64 addresses, shared ones -- at every offset, atomic ones
// too, check each memory's own size,
// read where it is at each access, and reach its own bytes, after grows by
// the function, by its callees and by Go, as the baseline's do.
func TestOptMemory(t *testing.T) {
	for name, run := range map[string]func(*testing.T, func(*testing.T, string, []jitCall)){
		"Memory64Bounds":  memory64Bounds,
		"LastByte":        memoryLastByte,
		"MultiMemory":     multiMemory,
		"MultiMemoryGrow": multiMemoryGrow,
		"Atomics":         atomicsMatchInterpreter,
		"AtomicTraps":     atomicTraps,
	} {
		t.Run(name, func(t *testing.T) { run(t, optSameAsInterpreter) })
	}
}

// Random functions of loads and stores of four memories -- memory 0, an
// unshared one, one of i64 addresses and a shared one -- at addresses near
// each memory's end and offsets near 2^31 and 2^32 (and 2^64 for i64
// addresses) too, atomic accesses among them, with more values live than
// registers, the values
// stored constants, locals and values spilled, compute what the
// interpreter computes and leave the memories as it does, traps included.
func TestOptMemoryRandom(t *testing.T) {
	rng := rand.New(rand.NewPCG(3, 4))
	mems := []struct {
		decl, idx string
		size      uint64
	}{
		{"(memory $m0 1)", "i32", 65536},
		{"(memory $m1 2 4)", "i32", 131072},
		{"(memory $m2 i64 1 2)", "i64", 65536},
		{"(memory $m3 1 2 shared)", "i32", 65536},
	}
	loads := []struct {
		op, t string
		size  uint64
	}{
		{"i32.load", "i32", 4}, {"i64.load", "i64", 8}, {"f32.load", "f32", 4}, {"f64.load", "f64", 8},
		{"i32.load8_s", "i32", 1}, {"i32.load8_u", "i32", 1}, {"i32.load16_s", "i32", 2}, {"i64.load16_u", "i64", 2},
		{"i64.load32_s", "i64", 4}, {"i64.load32_u", "i64", 4},
	}
	stores := []struct {
		op, t string
		size  uint64
	}{
		{"i32.store", "i32", 4}, {"i64.store", "i64", 8}, {"f32.store", "f32", 4}, {"f64.store", "f64", 8},
		{"i32.store8", "i32", 1}, {"i32.store16", "i32", 2}, {"i64.store8", "i64", 1}, {"i64.store32", "i64", 4},
	}
	for iter := range 60 {
		var b strings.Builder
		b.WriteString("(module\n")
		for _, m := range mems {
			b.WriteString("  " + m.decl + "\n")
		}
		// Sixteen i64 locals, live to the end, keep the registers busy.
		b.WriteString("  (func (export \"run\") (param $p i32) (param $s i64) (result i64)\n    (local $acc i64)")
		for k := range 16 {
			fmt.Fprintf(&b, " (local $l%d i64)", k)
		}
		b.WriteString("\n")
		for k := range 16 {
			fmt.Fprintf(&b, "    (local.set $l%d (i64.mul (local.get $s) (i64.const %d)))\n", k, 2*k+1)
		}
		for range 24 {
			mi := rng.IntN(len(mems))
			m := mems[mi]
			// An address near the end: from the parameter, or a constant.
			var addr string
			if rng.IntN(3) == 0 {
				addr = fmt.Sprintf("(%s.const %d)", m.idx, m.size-uint64(rng.IntN(12)))
			} else {
				a := fmt.Sprintf("(i32.add (local.get $p) (i32.const %d))", rng.IntN(8))
				if m.idx == "i64" {
					a = fmt.Sprintf("(i64.extend_i32_u %s)", a)
				}
				addr = a
			}
			if rng.IntN(4) == 0 {
				// An atomic access, aligned but at the memory's end.
				a := "(i32.and (i32.add (local.get $p) (i32.const 8)) (i32.const -8))"
				if m.idx == "i64" {
					a = fmt.Sprintf("(i64.extend_i32_u %s)", a)
				}
				aoff := []int{0, 8, 16}[rng.IntN(3)]
				var val string
				switch k := rng.IntN(6); k {
				case 0:
					val = fmt.Sprintf("(i64.atomic.rmw.add $m%d offset=%d %s (local.get $l%d))", mi, aoff, a, rng.IntN(16))
				case 1:
					val = fmt.Sprintf("(i64.extend_i32_u (i32.atomic.rmw.cmpxchg $m%d offset=%d %s (i32.wrap_i64 (local.get $acc)) (i32.wrap_i64 (local.get $l%d))))", mi, aoff, a, rng.IntN(16))
				case 2:
					val = fmt.Sprintf("(i64.atomic.rmw8.xor_u $m%d offset=%d %s (local.get $acc))", mi, aoff+1, a)
				case 3:
					val = fmt.Sprintf("(i64.atomic.load32_u $m%d offset=%d %s)", mi, aoff+4, a)
				case 4:
					val = fmt.Sprintf("(i64.atomic.rmw16.or_u $m%d offset=%d %s (i64.const %d))", mi, aoff+2, a, rng.IntN(70000))
				default:
					fmt.Fprintf(&b, "    (i32.atomic.store16 $m%d offset=%d %s (i32.wrap_i64 (local.get $l%d)))\n", mi, aoff+6, a, rng.IntN(16))
					continue
				}
				fmt.Fprintf(&b, "    (local.set $acc (i64.add (i64.rotl (local.get $acc) (i64.const 7)) %s))\n", val)
				continue
			}
			off := []uint64{0, 0, 1, 4, 16, 255, 0, 1, 4, 16, 255, 0x7ffffff9, 0x80000000, 0xfffffff0}[rng.IntN(14)]
			if m.idx == "i64" && rng.IntN(20) == 0 {
				off = 0xfffffffffffffff8
			}
			if rng.IntN(2) == 0 {
				l := loads[rng.IntN(len(loads))]
				val := fmt.Sprintf("(%s $m%d offset=%d %s)", l.op, mi, off, addr)
				switch l.t {
				case "i32":
					val = fmt.Sprintf("(i64.extend_i32_u %s)", val)
				case "f32":
					val = fmt.Sprintf("(i64.extend_i32_u (i32.reinterpret_f32 %s))", val)
				case "f64":
					val = fmt.Sprintf("(i64.reinterpret_f64 %s)", val)
				}
				fmt.Fprintf(&b, "    (local.set $acc (i64.add (i64.rotl (local.get $acc) (i64.const 5)) %s))\n", val)
				continue
			}
			s := stores[rng.IntN(len(stores))]
			var val string
			switch rng.IntN(3) {
			case 0:
				val = fmt.Sprintf("(%s.const %d)", s.t, rng.IntN(1000)-500)
				if s.t == "f32" || s.t == "f64" {
					val = fmt.Sprintf("(%s.const %d.5)", s.t, rng.IntN(1000))
				}
			case 1:
				val = fmt.Sprintf("(local.get $l%d)", rng.IntN(16))
			default:
				val = "(local.get $acc)"
			}
			switch s.t {
			case "i32":
				if !strings.HasPrefix(val, "(i32.const") {
					val = fmt.Sprintf("(i32.wrap_i64 %s)", val)
				}
			case "f32":
				if !strings.HasPrefix(val, "(f32.const") {
					val = fmt.Sprintf("(f32.convert_i64_s %s)", val)
				}
			case "f64":
				if !strings.HasPrefix(val, "(f64.const") {
					val = fmt.Sprintf("(f64.reinterpret_i64 %s)", val)
				}
			}
			fmt.Fprintf(&b, "    (%s $m%d offset=%d %s %s)\n", s.op, mi, off, addr, val)
		}
		b.WriteString("    (local.get $acc)")
		for k := range 16 {
			fmt.Fprintf(&b, " (local.get $l%d) (i64.xor)", k)
		}
		b.WriteString("))\n")
		src := b.String()
		var calls []jitCall
		for _, p := range []uint64{0, 100, 65000, 65520, 65530, 131000, 131060} {
			calls = append(calls, jitCall{name: "run", args: []uint64{p, rng.Uint64()}})
		}
		t.Run(fmt.Sprint(iter), func(t *testing.T) { sameAsInterpreterTraps(t, src, calls) })
	}
}

// sameAsInterpreterTraps is optSameAsInterpreter where any call may trap,
// as the interpreter does.
func sameAsInterpreterTraps(t *testing.T, src string, calls []jitCall) {
	t.Helper()
	nat := tierInstance(t, src, 0)
	in := interpretedInstance(t, src)
	// A module of v128s has its functions with them the baseline's on a
	// CPU without the SIMD (optimizedV128).
	isOpt := optimized
	if strings.Contains(src, "v128") {
		isOpt = optimizedV128
	}
	for _, cl := range calls {
		rn, en := call(t, nat, cl.name, cl.args...)
		ri, ei := call(t, in, cl.name, cl.args...)
		if !sameJITOutcome(rn, en, ri, ei) {
			t.Fatalf("%s%#x: optimized %v %v, interpreted %v %v\n%s", cl.name, cl.args, rn, en, ri, ei, src)
		}
		if !isOpt(nat, cl.name) {
			t.Fatalf("%s not optimized", cl.name)
		}
		for i := range in.Memories {
			if string(nat.Memories[i].Bytes()) != string(in.Memories[i].Bytes()) {
				t.Fatalf("%s%#x: memory %d differs\n%s", cl.name, cl.args, i, src)
			}
		}
	}
}

// Goroutines running the optimizing tier's code on one shared memory update
// it atomically, as TestJITAtomicsConcurrent's run the baseline's.
func TestOptAtomicsConcurrent(t *testing.T) {
	atomicsConcurrent(t, func(t testing.TB, src string, imports ...Extern) *Instance {
		inst := thresholdInstance(t, src, 0, imports...)
		inst.Code.setOSRCalls(0)
		inst.Code.SetOptThreshold(0)
		inst.Code.SetOptBackground(false)
		return inst
	}, optimized)
}

// The optimizing tier's memory.copy and memory.fill of every kind of
// memory, table.size, table.grow and table.fill of i32 and i64 tables, and
// references held around them, as TestJITBulkBaseline's baseline code,
// idle and with the collector marking.
func TestOptBulk(t *testing.T) {
	for _, mode := range []string{"idle", "marking", "clobbered"} {
		t.Run(mode, func(t *testing.T) {
			if mode != "idle" {
				jitMarkingForTest(t, mode == "clobbered")
			}
			testJITBulk(t, true)
		})
	}
}

// goOpsWAT has the instructions the optimizing tier leaves to Go:
// memory.init of memory 0 and of an i64 memory, data.drop, table.init,
// table.copy and table.grow of an i32 and an i64 table, elem.drop, with
// references and numbers live around them.
const goOpsWAT = `(module
  (memory $a 1)
  (memory $b i64 1)
  (table $t 8 funcref)
  (table $u i64 8 funcref)
  (type $ft (func (result i32)))
  (func $f (result i32) (i32.const 7))
  (func $g (result i32) (i32.const 9))
  (data $d "\01\02\03\04\05\06\07\08")
  (elem $e func $f $g $f)
  (func (export "minit") (param i32 i32 i32) (memory.init $d (local.get 0) (local.get 1) (local.get 2)))
  (func (export "minitB") (param i64 i32 i32) (memory.init $b $d (local.get 0) (local.get 1) (local.get 2)))
  (func (export "dropD") (data.drop $d))
  (func (export "tinit") (param i32 i32 i32) (table.init $t $e (local.get 0) (local.get 1) (local.get 2)))
  (func (export "tinitU") (param i64 i32 i32) (table.init $u $e (local.get 0) (local.get 1) (local.get 2)))
  (func (export "tcopy") (param i32 i32 i32) (table.copy $t $t (local.get 0) (local.get 1) (local.get 2)))
  (func (export "tcopyTU") (param i32 i64 i32) (table.copy $t $u (local.get 0) (local.get 1) (local.get 2)))
  (func (export "dropE") (elem.drop $e))
  (func (export "tget") (param i32) (result i32)
    (if (result i32) (ref.is_null (table.get $t (local.get 0)))
      (then (i32.const -1))
      (else (call_indirect $t (type $ft) (local.get 0)))))
  (func (export "uget") (param i64) (result i32)
    (if (result i32) (ref.is_null (table.get $u (local.get 0)))
      (then (i32.const -1))
      (else (call_indirect $u (type $ft) (local.get 0)))))
  ;; A reference and numbers live across table.grow, table.fill and the
  ;; segments' instructions.
  (func (export "around") (param $n i32) (param $x i64) (result i64)
    (local $r funcref) (local $k i32) (local $y i64)
    (local.set $r (ref.func $g))
    (local.set $y (i64.mul (local.get $x) (i64.const 3)))
    (local.set $k (table.grow $t (local.get $r) (local.get $n)))
    (table.fill $u (i64.const 1) (local.get $r) (i64.extend_i32_u (local.get $n)))
    (memory.init $a $d (i32.const 100) (i32.const 2) (i32.const 3))
    (i64.add (i64.add (local.get $y) (i64.extend_i32_u (local.get $k)))
      (i64.add (i64.extend_i32_u (table.set $t (i32.const 0) (local.get $r)) (call_indirect $t (type $ft) (i32.const 0)))
        (i64.add (table.grow $u (ref.null func) (i64.const 1)) (i64.load8_u $a (i32.const 102)))))))`

// The instructions the optimizing tier leaves to Go compute what the
// interpreter does, traps included, and their functions are optimized.
func TestOptGoOps(t *testing.T) {
	mt := TrapMemOutOfBounds
	tt := TrapTableOutOfBounds
	et := TrapElementSegmentOutOfBounds
	calls := []jitCall{
		{name: "minit", args: []uint64{10, 0, 8}},
		{name: "minit", args: []uint64{65530, 0, 8}, trap: mt},
		{name: "minit", args: []uint64{0, 4, 5}, trap: mt},
		{name: "minitB", args: []uint64{65528, 1, 7}},
		{name: "minitB", args: []uint64{1 << 40, 0, 1}, trap: mt},
		{name: "tinit", args: []uint64{0, 0, 3}},
		{name: "tinit", args: []uint64{6, 0, 3}, trap: tt},
		{name: "tinitU", args: []uint64{5, 1, 2}},
		{name: "tcopy", args: []uint64{3, 0, 3}},
		{name: "tcopy", args: []uint64{7, 0, 2}, trap: tt},
		{name: "tcopyTU", args: []uint64{0, 5, 3}},
		{name: "tcopyTU", args: []uint64{0, 7, 2}, trap: tt},
		{name: "around", args: []uint64{2, 5}},
		{name: "around", args: []uint64{3, 5}},
		{name: "around", args: []uint64{0x7fffffff, 5}, trap: tt},
		{name: "dropD"},
		{name: "minit", args: []uint64{0, 0, 0}},
		{name: "minit", args: []uint64{0, 0, 1}, trap: mt},
		{name: "dropE"},
		{name: "tinit", args: []uint64{0, 0, 1}, trap: et},
		{name: "tinit", args: []uint64{0, 0, 0}},
	}
	// around grew $t to 13 elements and $u to 10.
	for i := range uint64(14) {
		tc, uc := jitCall{name: "tget", args: []uint64{i}}, jitCall{name: "uget", args: []uint64{i}}
		if i >= 13 {
			tc.trap = tt
		}
		if i >= 10 {
			uc.trap = tt
		}
		calls = append(calls, tc, uc)
	}
	optSameAsInterpreter(t, goOpsWAT, calls)
}

// Random runs of accesses of one address in a block, whose checks the
// optimizing tier makes one check of their farthest end (the opt README's
// passes, bce), among loads of another address, stores and global.sets,
// trap where the interpreter's do -- at the same instruction -- and leave
// the memory and the global as they do.
func TestOptWideChecks(t *testing.T) {
	rng := rand.New(rand.NewPCG(5, 6))
	loads := []struct {
		op   string
		size uint64
	}{
		{"i64.load", 8}, {"i64.load32_u", 4}, {"i64.load16_s", 2}, {"i64.load8_u", 1},
	}
	for iter := range 80 {
		var b strings.Builder
		b.WriteString("(module\n  (memory 1 2)\n  (global $g (mut i64) (i64.const 0))\n")
		b.WriteString("  (func (export \"grow\") (result i32) (memory.grow (i32.const 1)))\n")
		b.WriteString("  (func (export \"g\") (result i64) (global.get $g))\n")
		b.WriteString("  (func (export \"run\") (param $p i32) (param $q i32) (result i64)\n    (local $acc i64)\n")
		for range 3 + rng.IntN(10) {
			off := rng.IntN(64)
			switch k := rng.IntN(12); {
			case k < 8:
				l := loads[rng.IntN(len(loads))]
				fmt.Fprintf(&b, "    (local.set $acc (i64.add (i64.rotl (local.get $acc) (i64.const 7)) (%s offset=%d (local.get $p))))\n", l.op, off)
			case k == 8:
				fmt.Fprintf(&b, "    (local.set $acc (i64.xor (local.get $acc) (i64.load offset=%d (local.get $q))))\n", off)
			case k == 9:
				fmt.Fprintf(&b, "    (i64.store offset=%d (local.get $p) (local.get $acc))\n", off)
			case k == 10:
				fmt.Fprintf(&b, "    (i64.store8 offset=%d (local.get $q) (local.get $acc))\n", off)
			default:
				b.WriteString("    (global.set $g (local.get $acc))\n")
			}
		}
		b.WriteString("    (local.get $acc)))\n")
		src := b.String()
		nat := tierInstance(t, src, 0)
		in := interpretedInstance(t, src)
		for _, grow := range []bool{false, true} {
			if grow {
				for _, inst := range []*Instance{nat, in} {
					if _, err := call(t, inst, "grow"); err != nil {
						t.Fatal(err)
					}
				}
			}
			end := uint64(65536)
			if grow {
				end = 131072
			}
			for range 24 {
				p := end - uint64(rng.IntN(80))
				q := end - uint64(rng.IntN(80))
				if rng.IntN(3) == 0 {
					q = uint64(rng.IntN(1000))
				}
				rn, en := call(t, nat, "run", p, q)
				ri, ei := call(t, in, "run", p, q)
				if !sameJITOutcome(rn, en, ri, ei) {
					t.Fatalf("%d: run(%d, %d): optimized %v %v, interpreted %v %v\n%s", iter, p, q, rn, en, ri, ei, src)
				}
				if en != nil {
					var tn, ti *Trap
					errors.As(en, &tn)
					errors.As(ei, &ti)
					if len(tn.Frames) == 0 || len(ti.Frames) == 0 || tn.Frames[0].Offset != ti.Frames[0].Offset {
						t.Fatalf("%d: run(%d, %d): optimized trapped at %v, interpreted at %v\n%s", iter, p, q, tn.Frames, ti.Frames, src)
					}
				}
				if string(nat.Memories[0].Bytes()) != string(in.Memories[0].Bytes()) {
					t.Fatalf("%d: run(%d, %d): memory differs\n%s", iter, p, q, src)
				}
				gn, _ := call(t, nat, "g")
				gi, _ := call(t, in, "g")
				if gn[0].N != gi[0].N {
					t.Fatalf("%d: run(%d, %d): global %d, interpreted %d\n%s", iter, p, q, gn[0].N, gi[0].N, src)
				}
			}
		}
		if !optimized(nat, "run") {
			t.Fatal("run not optimized")
		}
	}
}

// A function of many accesses of addresses apart, and divisions between
// them, each with its own trap site out of line, which the sites after it
// reach the code that traps by (the opt README's Lowering, trap sites):
// whichever access or division traps first, the optimized code traps with
// its code at its offset, as the interpreter does.
func TestOptTrapSites(t *testing.T) {
	const n = 48
	var b strings.Builder
	b.WriteString("(module\n  (memory 1)\n")
	b.WriteString("  (func (export \"run\") (param $p i32) (param $d i32) (param $k i32) (result i64)\n    (local $acc i64)\n")
	for i := range n {
		fmt.Fprintf(&b, "    (local.set $acc (i64.add (local.get $acc) (i64.load32_u offset=%d (i32.add (local.get $p) (i32.const %d)))))\n", i%3*8, 1000*i)
		if i%5 == 4 {
			fmt.Fprintf(&b, "    (local.set $acc (i64.add (local.get $acc) (i64.extend_i32_u (i32.div_u (i32.const %d) (i32.sub (local.get $d) (i32.const %d))))))\n", i, i)
		}
		if i%7 == 6 {
			fmt.Fprintf(&b, "    (i32.store offset=4 (i32.add (local.get $k) (i32.const %d)) (local.get $d))\n", 1000*i)
		}
	}
	b.WriteString("    (local.get $acc)))\n")
	src := b.String()
	nat := tierInstance(t, src, 0)
	in := interpretedInstance(t, src)
	for i := range n {
		for _, args := range [][3]uint64{
			// The i-th load is the first past the memory's end.
			{uint64(65536 - 1000*i - i%3*8 - 3), 1 << 20, 0},
			// The i-th division by zero, the accesses in bounds.
			{0, uint64(i), 0},
			// The i-th store past the end.
			{0, 1 << 20, uint64(65536 - 1000*i - 7)},
		} {
			rn, en := call(t, nat, "run", args[0], args[1], args[2])
			ri, ei := call(t, in, "run", args[0], args[1], args[2])
			if !sameJITOutcome(rn, en, ri, ei) {
				t.Fatalf("run%v: optimized %v %v, interpreted %v %v", args, rn, en, ri, ei)
			}
			if en != nil {
				var tn, ti *Trap
				errors.As(en, &tn)
				errors.As(ei, &ti)
				if len(tn.Frames) == 0 || len(ti.Frames) == 0 || tn.Frames[0].Offset != ti.Frames[0].Offset {
					t.Fatalf("run%v: optimized trapped at %v, interpreted at %v", args, tn.Frames, ti.Frames)
				}
			}
		}
	}
	if !optimized(nat, "run") {
		t.Fatal("run not optimized")
	}
}

// Random loops whose address is a phi of a constant -- the entry's -- and
// of addresses the loop accesses on some of its paths, as a Go program's
// dispatch loops' are: the optimizing tier leaves unchecked the accesses
// every path to them has made in bounds (the opt README's passes, bce),
// and traps where the interpreter does on the others.
func TestOptPhiChecks(t *testing.T) {
	rng := rand.New(rand.NewPCG(7, 8))
	for iter := range 60 {
		var b strings.Builder
		b.WriteString("(module\n  (memory 1 2)\n")
		b.WriteString("  (func (export \"run\") (param $p i32) (param $q i32) (param $n i32) (result i64)\n")
		b.WriteString("    (local $a i32) (local $b i64) (local $acc i64)\n")
		// The entry's constants, within the memory or near its end.
		init := func() int {
			if rng.IntN(4) == 0 {
				return 65536 - rng.IntN(64)
			}
			return rng.IntN(64)
		}
		fmt.Fprintf(&b, "    (local.set $a (i32.const %d))\n", init())
		fmt.Fprintf(&b, "    (local.set $b (i64.const %d))\n", init())
		b.WriteString("    (block $out (loop $top\n")
		access := func(addr string) {
			off := rng.IntN(48)
			switch rng.IntN(4) {
			case 0:
				fmt.Fprintf(&b, "      (i64.store offset=%d %s (local.get $acc))\n", off, addr)
			default:
				fmt.Fprintf(&b, "      (local.set $acc (i64.add (i64.rotl (local.get $acc) (i64.const 3)) (i64.load offset=%d %s)))\n", off, addr)
			}
		}
		for range 2 + rng.IntN(6) {
			switch rng.IntN(5) {
			case 0:
				access("(local.get $a)")
			case 1:
				access("(i32.wrap_i64 (local.get $b))")
			case 2:
				b.WriteString("      (if (i32.and (local.get $n) (i32.const 1)) (then\n")
				access("(local.get $p)")
				b.WriteString("      (local.set $a (local.get $p))))\n")
			case 3:
				b.WriteString("      (if (i32.and (local.get $n) (i32.const 2)) (then\n")
				access("(local.get $q)")
				b.WriteString("      (local.set $b (i64.extend_i32_u (local.get $q)))) (else\n")
				access("(local.get $p)")
				b.WriteString("      (local.set $b (i64.extend_i32_u (local.get $p)))))\n")
			default:
				access("(local.get $p)")
			}
		}
		b.WriteString("      (local.set $n (i32.sub (local.get $n) (i32.const 1)))\n")
		b.WriteString("      (br_if $top (i32.gt_s (local.get $n) (i32.const 0)))))\n")
		b.WriteString("    (local.get $acc)))\n")
		src := b.String()
		nat := tierInstance(t, src, 0)
		in := interpretedInstance(t, src)
		for range 24 {
			p := 65536 - uint64(rng.IntN(80))
			q := 65536 - uint64(rng.IntN(80))
			if rng.IntN(3) == 0 {
				p = uint64(rng.IntN(1000))
			}
			n := uint64(rng.IntN(6))
			rn, en := call(t, nat, "run", p, q, n)
			ri, ei := call(t, in, "run", p, q, n)
			if !sameJITOutcome(rn, en, ri, ei) {
				t.Fatalf("%d: run(%d, %d, %d): optimized %v %v, interpreted %v %v\n%s", iter, p, q, n, rn, en, ri, ei, src)
			}
			if en != nil {
				var tn, ti *Trap
				errors.As(en, &tn)
				errors.As(ei, &ti)
				if len(tn.Frames) == 0 || len(ti.Frames) == 0 || tn.Frames[0].Offset != ti.Frames[0].Offset {
					t.Fatalf("%d: run(%d, %d, %d): optimized trapped at %v, interpreted at %v\n%s", iter, p, q, n, tn.Frames, ti.Frames, src)
				}
			}
			if string(nat.Memories[0].Bytes()) != string(in.Memories[0].Bytes()) {
				t.Fatalf("%d: run(%d, %d, %d): memory differs\n%s", iter, p, q, n, src)
			}
		}
		if !optimized(nat, "run") {
			t.Fatal("run not optimized")
		}
	}
}

// The masks of a value's low byte and of an i64's low half, which the
// optimizing tier makes zero-extending moves on amd64, of values in
// registers and in slots, the mask either operand.
func TestOptZeroExtendMasks(t *testing.T) {
	var b strings.Builder
	b.WriteString("(module\n  (func (export \"run\") (param $x i64) (param $y i32) (result i64)\n")
	for k := range 12 {
		fmt.Fprintf(&b, "    (local $l%d i64)\n", k)
	}
	for k := range 12 {
		fmt.Fprintf(&b, "    (local.set $l%d (i64.mul (local.get $x) (i64.const %d)))\n", k, 2*k+3)
	}
	b.WriteString("    (i64.add (i64.and (local.get $x) (i64.const 0xffffffff))\n")
	b.WriteString("    (i64.add (i64.and (i64.const 0xff) (local.get $l3))\n")
	b.WriteString("    (i64.add (i64.extend_i32_u (i32.and (local.get $y) (i32.const 0xff)))\n")
	b.WriteString("    (i64.add (i64.extend_i32_u (i32.and (i32.const -1) (local.get $y)))\n")
	b.WriteString("             (i64.and (local.get $l7) (i64.const 0xffffffff))))))\n")
	for k := range 12 {
		fmt.Fprintf(&b, "    (local.get $l%d) (i64.and (i64.const 0xffffffff)) (i64.add)\n", k)
	}
	b.WriteString("  ))\n")
	var calls []jitCall
	for _, x := range []uint64{0, 1, 0xff, 0x1ff, 0xffffffff, 0x1_0000_0000, 0xdead_beef_cafe_f00d, ^uint64(0)} {
		calls = append(calls, jitCall{name: "run", args: []uint64{x, x >> 7}})
	}
	optSameAsInterpreter(t, b.String(), calls)
}

// A global.set another of the same global follows with nothing between
// that could see the global goes; the global holds the interpreter's
// value at every trap, a read between keeps the first.
func TestOptGlobalSetsOverwritten(t *testing.T) {
	const src = `(module
  (memory 1)
  (global $g (mut i32) (i32.const 0))
  (global $h (mut i64) (i64.const 0))
  (func (export "g") (result i32) (global.get $g))
  (func (export "h") (result i64) (global.get $h))
  (func (export "run") (param $p i32) (param $q i32)
    (global.set $g (i32.const 1))
    (global.set $h (i64.const 7))
    (global.set $g (i32.const 2))
    (drop (i32.load (local.get $p)))
    (global.set $g (i32.const 3))
    (global.set $g (i32.add (global.get $g) (i32.const 10)))
    (global.set $h (i64.extend_i32_u (local.get $q)))
    (global.set $h (i64.const 8))
    (drop (i32.load offset=4 (local.get $q)))
    (global.set $g (i32.const 5))
    (global.set $g (i32.const 6))))`
	nat := tierInstance(t, src, 0)
	in := interpretedInstance(t, src)
	for _, pq := range [][2]uint64{{0, 0}, {65535, 0}, {0, 65533}, {0, 65532}, {70000, 70000}} {
		_, en := call(t, nat, "run", pq[0], pq[1])
		_, ei := call(t, in, "run", pq[0], pq[1])
		if (en == nil) != (ei == nil) {
			t.Fatalf("run%v: optimized %v, interpreted %v", pq, en, ei)
		}
		for _, name := range []string{"g", "h"} {
			gn, _ := call(t, nat, name)
			gi, _ := call(t, in, name)
			if gn[0].N != gi[0].N {
				t.Fatalf("run%v: global %s %d, interpreted %d", pq, name, gn[0].N, gi[0].N)
			}
		}
	}
	if !optimized(nat, "run") {
		t.Fatal("run not optimized")
	}
}

// An eqz of an eqz is the value's comparison with zero, as a value and as
// a branch's condition, of i32s and i64s.
func TestOptEqzEqz(t *testing.T) {
	const src = `(module
  (func (export "v32") (param $x i32) (result i32) (i32.eqz (i32.eqz (local.get $x))))
  (func (export "v64") (param $x i64) (result i32) (i32.eqz (i64.eqz (local.get $x))))
  (func (export "both") (param $x i64) (result i32)
    (local $z i32)
    (local.set $z (i64.eqz (local.get $x)))
    (i32.add (local.get $z) (i32.eqz (local.get $z))))
  (func (export "br") (param $x i64) (param $y i32) (result i32)
    (if (result i32) (i32.eqz (i64.eqz (local.get $x)))
      (then (if (result i32) (i32.eqz (i32.eqz (local.get $y))) (then (i32.const 3)) (else (i32.const 2))))
      (else (i32.const 1)))))`
	var calls []jitCall
	for _, x := range []uint64{0, 1, 0xffffffff, 0x1_0000_0000, ^uint64(0)} {
		calls = append(calls,
			jitCall{name: "v32", args: []uint64{x}},
			jitCall{name: "v64", args: []uint64{x}},
			jitCall{name: "both", args: []uint64{x}},
			jitCall{name: "br", args: []uint64{x, x >> 32}},
			jitCall{name: "br", args: []uint64{x, x}})
	}
	optSameAsInterpreter(t, src, calls)
}
