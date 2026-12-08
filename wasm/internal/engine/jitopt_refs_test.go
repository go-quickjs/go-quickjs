//go:build quickjs_jit && !android && !ios && ((amd64 && (linux || windows)) || (arm64 && (darwin || linux)))

package engine

import (
	"context"
	"errors"
	"fmt"
	"math"
	"testing"

	"github.com/go-quickjs/go-quickjs/wasm/internal/module"
)

// optRefsWAT has references in every place the optimizing tier keeps them
// -- parameters, locals, results, the operand stack across blocks, loops,
// ifs and branches, globals, tables -- and calls and tail calls of every
// kind with them. $mk makes i31s, a GC instruction the tier refuses, so
// that its references come from baseline code.
const optRefsWAT = `(module
  (type $t (func (param i32) (result i32)))
  (type $r (func (param funcref i32) (result funcref i32)))
  (type $e (func (param eqref eqref) (result i32)))
  (import "m" "host" (func $host (type $t)))
  (table $tab 8 funcref)
  (table $tab64 i64 4 funcref)
  (elem (table $tab) (i32.const 0) func $add1 $mul3 $pass $host $refs $add1)
  (elem declare func $tdeep $rdeep $sel $ideep)
  (global $g (mut funcref) (ref.null func))
  (global $ge (mut eqref) (ref.null eq))
  (func $mk (param i32) (result eqref) (ref.i31 (local.get 0)))
  (func $add1 (type $t) (i32.add (local.get 0) (i32.const 1)))
  (func $mul3 (type $t) (i32.mul (local.get 0) (i32.const 3)))
  (func $refs (type $t) (local funcref)
    (if (result i32) (ref.is_null (local.get 1))
      (then (i32.sub (local.get 0) (i32.const 7)))
      (else (i32.const 0))))
  (func $pass (type $r) (local.get 0) (i32.add (local.get 1) (i32.const 1)))
  (func $calls (param $f funcref) (param $x i32) (result i32)
    (if (result i32) (ref.is_null (local.get $f))
      (then (i32.const -1))
      (else (call_ref $t (local.get $x) (ref.cast (ref $t) (local.get $f))))))
  (func $eq (type $e) (ref.eq (local.get 0) (local.get 1)))

  ;; Locals, globals, select and the null tests.
  (func (export "basic") (param $i i32) (result i32)
    (local $a funcref) (local $b funcref) (local $acc i32)
    (local.set $a (table.get $tab (local.get $i)))
    (local.set $b (select (result funcref) (local.get $a) (ref.func $mul3) (i32.and (local.get $i) (i32.const 1))))
    (global.set $g (local.get $b))
    (local.set $acc (i32.add (ref.is_null (local.get $a)) (i32.mul (ref.is_null (global.get $g)) (i32.const 2))))
    (local.set $acc (i32.add (local.get $acc) (i32.mul (call $calls (global.get $g) (local.get $i)) (i32.const 4))))
    (local.set $acc (i32.add (local.get $acc) (i32.mul (table.size $tab) (i32.const 1000))))
    (i32.add (local.get $acc) (i32.wrap_i64 (i64.mul (table.size $tab64) (i64.const 100000)))))

  ;; ref.eq of i31s made by baseline code, and through a call.
  (func (export "eq") (param $x i32) (param $y i32) (result i32)
    (local $a eqref)
    (local.set $a (call $mk (local.get $x)))
    (global.set $ge (call $mk (local.get $y)))
    (i32.add
      (i32.add (ref.eq (local.get $a) (global.get $ge)) (i32.mul (call $eq (local.get $a) (call $mk (local.get $x))) (i32.const 2)))
      (i32.mul (ref.eq (ref.null eq) (select (result eqref) (local.get $a) (ref.null eq) (local.get $y))) (i32.const 4))))

  ;; Branches with references: br_on_null, br_on_non_null, br_if, br_table
  ;; and a loop carrying one.
  (func (export "branches") (param $i i32) (param $n i32) (result i32)
    (local $f funcref) (local $k i32) (local $acc i32)
    (local.set $acc
      (block $b (result i32)
        (block $nn
          (local.set $f (br_on_null $nn (table.get $tab (local.get $i))))
          (br $b (i32.const 77)))
        (i32.const 5)))
    (local.set $acc (i32.add (local.get $acc) (i32.mul (ref.is_null (local.get $f)) (i32.const 10))))
    (local.set $acc (i32.add (local.get $acc)
      (block $got (result i32)
        (local.set $f
          (block $nul (result funcref)
            (br_on_non_null $nul (table.get $tab (local.get $i)))
            (br $got (i32.const 100))))
        (call $calls (local.get $f) (local.get $i)))))
    (local.set $f
      (block $out (result funcref)
        (drop (block $d0 (result funcref)
          (drop (block $d1 (result funcref)
            (ref.null func)
            (br_table $d0 $d1 $out (ref.func $add1) (local.get $i))))
          (br $out (ref.func $mul3))))
        (ref.null func)))
    (local.set $acc (i32.add (local.get $acc) (call $calls (local.get $f) (i32.const 9))))
    (table.get $tab (i32.const 0))
    (loop $l (param funcref) (result funcref)
      (local.set $k (i32.add (local.get $k) (i32.const 1)))
      (br_if $l
        (select (result funcref) (ref.func $mul3) (ref.func $add1) (i32.and (local.get $k) (i32.const 1)))
        (i32.lt_u (local.get $k) (local.get $n)))
      (drop))
    (local.set $f)
    (i32.add (local.get $acc) (call $calls (local.get $f) (i32.const 3))))

  ;; Calls with references: directly, through a table and by reference, and
  ;; one of several results; table.set traps past the end.
  (func (export "calls") (param $i i32) (result i32)
    (local $f funcref) (local $x i32)
    (call $pass (table.get $tab (local.get $i)) (local.get $i))
    (local.set $x)
    (local.set $f)
    (local.set $x (i32.add (local.get $x) (call $calls (local.get $f) (i32.const 11))))
    (call_indirect $tab (type $r) (local.get $f) (local.get $x) (i32.const 2))
    (local.set $x)
    (local.set $f)
    (local.set $x (i32.add (local.get $x) (call $calls (local.get $f) (i32.const 13))))
    (local.set $x (i32.add (local.get $x) (call_ref $t (local.get $x) (ref.func $add1))))
    (table.set $tab (local.get $i) (ref.func $mul3))
    (local.set $x (i32.add (local.get $x) (call_indirect $tab (type $t) (local.get $x) (local.get $i))))
    (table.set $tab (local.get $i) (table.get $tab (i32.const 5)))
    (local.get $x))

  ;; Tail calls of every kind, deep, natively and through Go.
  (func $tdeep (param $n i32) (param $f funcref) (result i32)
    (if (result i32) (i32.eqz (local.get $n))
      (then (call $calls (local.get $f) (i32.const 40)))
      (else (return_call $tdeep (i32.sub (local.get $n) (i32.const 1)) (local.get $f)))))
  (func $rdeep (type $t)
    (if (result i32) (i32.eqz (local.get 0))
      (then (i32.const 43))
      (else (return_call_ref $t (i32.sub (local.get 0) (i32.const 1)) (ref.func $rdeep)))))
  (func $ideep (type $t)
    (if (result i32) (i32.eqz (local.get 0))
      (then (i32.const 44))
      (else (return_call_indirect $tab (type $t) (i32.sub (local.get 0) (i32.const 1)) (i32.const 6)))))
  (func (export "tails") (param $n i32) (result i32)
    (table.set $tab (i32.const 6) (ref.func $ideep))
    (i32.add (call $tdeep (local.get $n) (ref.func $add1))
      (i32.add (call $rdeep (local.get $n)) (call $ideep (local.get $n)))))
  (func (export "tailhost") (param $x i32) (result i32)
    (return_call $host (local.get $x)))
  (func (export "tailtable") (param $i i32) (param $x i32) (result i32)
    (return_call_indirect $tab (type $t) (local.get $x) (local.get $i)))
  (func (export "tailref") (param $i i32) (param $x i32) (result i32)
    (return_call_ref $t (local.get $x)
      (select (result (ref null $t)) (ref.func $mul3) (ref.null $t) (i32.and (local.get $i) (i32.const 1)))))
  (func $sel (param $f funcref) (param $g funcref) (param $c i32) (result funcref)
    (select (result funcref) (local.get $f) (local.get $g) (local.get $c)))
  (func (export "tailrefs") (param $c i32) (result i32)
    (call $calls (call $tsel (ref.func $add1) (ref.func $mul3) (local.get $c)) (i32.const 6)))
  (func $tsel (param funcref funcref i32) (result funcref)
    (return_call $sel (local.get 1) (local.get 0) (local.get 2))))`

// The optimizing tier keeps references in their frame slots, through the
// barrier while the collector marks, and makes calls and tail calls of
// every kind with them: its results, traps -- every frame's offset -- and
// tables are the interpreter's, and the functions are optimized.
func TestOptRefs(t *testing.T) {
	for _, mode := range []string{"idle", "marking", "clobbered"} {
		t.Run(mode, func(t *testing.T) {
			if mode != "idle" {
				jitMarkingForTest(t, mode == "clobbered")
			}
			testOptRefs(t)
		})
	}
}

func testOptRefs(t *testing.T) {
	ft := module.CanonicalFunc(&module.FuncType{Params: []module.ValueType{module.I32}, Results: []module.ValueType{module.I32}})
	host := NewHostFunction(ft, "host", func(_ context.Context, _ *Instance, args, res []Val) error {
		res[0] = Val{N: uint64(uint32(args[0].N) ^ 0x55)}
		return nil
	})
	imp := Extern{Kind: module.ExternFunc, Func: host}
	interp := thresholdInstance(t, optRefsWAT, math.MaxInt32, imp)
	inst := thresholdInstance(t, optRefsWAT, 0, imp)
	inst.Code.setOSRCalls(0)
	inst.Code.SetOptThreshold(0)
	inst.Code.SetOptBackground(false)
	same := func(name string, args ...uint64) {
		t.Helper()
		want, werr := call(t, interp, name, args...)
		got, gerr := call(t, inst, name, args...)
		if fmt.Sprint(werr) != fmt.Sprint(gerr) || fmt.Sprint(got) != fmt.Sprint(want) {
			t.Fatalf("%s%v = %v, %v; want %v, %v", name, args, got, gerr, want, werr)
		}
		var wt, gt *Trap
		if errors.As(werr, &wt) && errors.As(gerr, &gt) {
			if len(wt.Frames) != len(gt.Frames) {
				t.Fatalf("%s%v: trap frames %+v, want %+v", name, args, gt.Frames, wt.Frames)
			}
			for k := range wt.Frames {
				if wt.Frames[k].Func != gt.Frames[k].Func || wt.Frames[k].Offset != gt.Frames[k].Offset {
					t.Fatalf("%s%v: trap frames %+v, want %+v", name, args, gt.Frames, wt.Frames)
				}
			}
		}
	}
	for i := range uint64(10) {
		same("basic", i)
		same("eq", i, i&1)
		same("eq", i, i)
		for _, n := range []uint64{0, 1, 2, 7} {
			same("branches", i, n)
		}
		same("calls", i)
		same("tailtable", i, 5)
		same("tailref", i, 5)
	}
	same("basic", 0xffffffff)
	same("calls", 1<<31)
	same("tailhost", 9)
	same("tailrefs", 0)
	same("tailrefs", 1)
	for _, n := range []uint64{0, 1, 5, 100000} {
		same("tails", n)
	}
	for _, name := range []string{"basic", "eq", "branches", "calls", "tails", "tailhost", "tailtable", "tailref", "tailrefs"} {
		if !optimized(inst, name) {
			t.Fatalf("%s not optimized", name)
		}
	}
	if n := countExits(t, func() { call(t, inst, "tails", 100000) }); n > 1000 {
		t.Fatalf("%d exits in 300,000 tail calls", n)
	}
}

// optImportRefsWAT calls imports whose signatures mix references and
// numbers: a number after a reference, a reference result before a number,
// numbers of every width around a reference, a null reference, references
// and numbers on the operand stack below the call, a reference carried
// round a loop, an import called from a small function the tier may
// inline, and a tail call of one.
const optImportRefsWAT = `(module
  (import "m" "mk" (func $mk (param i32) (result externref)))
  (import "m" "mix" (func $mix (param externref i32 externref) (result externref i32)))
  (import "m" "nums" (func $nums (param i64 externref f64 externref) (result f64)))
  (import "m" "tag" (func $tag (param externref) (result i32)))

  (func (export "mixed") (param $x i32) (result i32)
    (local $a externref) (local $b externref) (local $r externref) (local $n i32)
    (local.set $a (call $mk (i32.add (local.get $x) (i32.const 1))))
    (local.set $b (call $mk (i32.add (local.get $x) (i32.const 2))))
    (call $mix (local.get $a) (local.get $x) (local.get $b))
    (local.set $n)
    (local.set $r)
    (i32.add (i32.mul (local.get $n) (i32.const 3))
      (i32.add (call $tag (local.get $r))
        (i32.mul (call $tag (local.get $a)) (i32.const 1000)))))

  ;; $mk's call is made with a reference and a number below it.
  (func (export "stacked") (param $x i32) (result i32)
    (local $a externref) (local $n i32)
    (local.set $a (call $mk (i32.const 7)))
    (call $mix (local.get $a) (local.get $x) (call $mk (local.get $x)))
    (local.set $n)
    (call $tag)
    (i32.add (local.get $n))
    (i32.add (call $tag (local.get $a))))

  (func (export "nums") (param $x i64) (param $y f64) (result f64)
    (f64.add (local.get $y)
      (call $nums (local.get $x) (call $mk (i32.wrap_i64 (local.get $x)))
        (local.get $y) (call $mk (i32.const 5)))))

  (func (export "loop") (param $k i32) (result i32)
    (local $a externref) (local $b externref) (local $i i32) (local $sum i32)
    (local.set $a (call $mk (i32.const 1)))
    (local.set $b (call $mk (i32.const 2)))
    (block $done
      (loop $l
        (br_if $done (i32.ge_u (local.get $i) (local.get $k)))
        (call $mix (local.get $a) (local.get $i) (local.get $b))
        (local.set $sum (i32.add (local.get $sum)))
        (local.set $a)
        (local.set $i (i32.add (local.get $i) (i32.const 1)))
        (br $l)))
    (i32.add (local.get $sum) (call $tag (local.get $a))))

  (func $wrap (param $r externref) (param $k i32) (result i32)
    (i32.add (local.get $k) (call $tag (local.get $r))))
  (func (export "wrapped") (param $x i32) (result i32)
    (i32.mul (local.get $x) (call $wrap (call $mk (local.get $x)) (i32.const 3))))

  (func $tailtag (param externref) (result i32)
    (return_call $tag (local.get 0)))
  (func (export "tail") (param $x i32) (result i32)
    (i32.add (local.get $x) (call $tailtag (call $mk (local.get $x))))))`

// The optimizing tier calls an import whose signature mixes references
// and numbers through Go with each operand where Go reads it -- a number
// at its place among the parameters, a reference in its position's
// reference slot -- and takes the results back from theirs.
func TestOptImportRefs(t *testing.T) {
	t.Parallel()
	for _, mode := range []string{"idle", "marking", "clobbered"} {
		t.Run(mode, func(t *testing.T) {
			t.Parallel()
			if mode != "idle" {
				jitMarkingForTest(t, mode == "clobbered")
			}
			testOptImportRefs(t)
		})
	}
}

func testOptImportRefs(t *testing.T) {
	type tagged struct{ n int32 }
	refOf := func(n int32) Ref {
		if n == 0 {
			return Null
		}
		return HostRef(&tagged{n})
	}
	// tagOf is a reference's number, -1 for null; anything else fails the
	// test, as a reference read from the wrong slot would.
	tagOf := func(r Ref) int32 {
		if r.IsNull() {
			return -1
		}
		v, ok := r.Host()
		if tg, isTag := v.(*tagged); ok && isTag {
			return tg.n
		}
		t.Errorf("a reference to %T %v, not one the imports made", v, v)
		return -2
	}
	ref, i32, i64, f64 := module.ExternRef, module.I32, module.I64, module.F64
	sig := func(params, results []module.ValueType) module.CanonicalIndex {
		return module.CanonicalFunc(&module.FuncType{Params: params, Results: results})
	}
	vt := func(ts ...module.ValueType) []module.ValueType { return ts }
	host := func(name string, s module.CanonicalIndex, fn func(args, res []Val)) Extern {
		return Extern{Kind: module.ExternFunc, Func: NewHostFunction(s, name, func(_ context.Context, _ *Instance, args, res []Val) error {
			fn(args, res)
			return nil
		})}
	}
	imports := []Extern{
		host("mk", sig(vt(i32), vt(ref)), func(args, res []Val) {
			res[0] = Val{R: refOf(int32(args[0].N))}
		}),
		host("mix", sig(vt(ref, i32, ref), vt(ref, i32)), func(args, res []Val) {
			a, n, b := tagOf(args[0].R), int32(args[1].N), tagOf(args[2].R)
			res[0] = Val{R: refOf(a + 2*b + n)}
			res[1] = Val{N: uint64(uint32(a*100000 + n*100 + b))}
		}),
		host("nums", sig(vt(i64, ref, f64, ref), vt(f64)), func(args, res []Val) {
			v := float64(int64(args[0].N))*3 + math.Float64frombits(args[2].N)*5 +
				float64(tagOf(args[1].R))*7 + float64(tagOf(args[3].R))*11
			res[0] = Val{N: math.Float64bits(v)}
		}),
		host("tag", sig(vt(ref), vt(i32)), func(args, res []Val) {
			res[0] = Val{N: uint64(uint32(tagOf(args[0].R)))}
		}),
	}
	interp := thresholdInstance(t, optImportRefsWAT, math.MaxInt32, imports...)
	inst := thresholdInstance(t, optImportRefsWAT, 0, imports...)
	inst.Code.setOSRCalls(0)
	inst.Code.SetOptThreshold(0)
	inst.Code.SetOptBackground(false)
	same := func(name string, args ...uint64) {
		t.Helper()
		want, werr := call(t, interp, name, args...)
		got, gerr := call(t, inst, name, args...)
		if werr != nil || gerr != nil || fmt.Sprint(got) != fmt.Sprint(want) {
			t.Fatalf("%s%v = %v, %v; want %v, %v", name, args, got, gerr, want, werr)
		}
	}
	for _, x := range []uint64{0, 1, 2, 9, 0xffffffff} {
		same("mixed", x)
		same("stacked", x)
		same("wrapped", x)
		same("tail", x)
		same("nums", x, math.Float64bits(1.25))
		same("loop", x&15)
	}
	for _, name := range []string{"mixed", "stacked", "nums", "loop", "wrapped", "tail"} {
		if !optimized(inst, name) {
			t.Fatalf("%s not optimized", name)
		}
	}
}
