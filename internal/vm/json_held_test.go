package vm

import (
	"strconv"
	"testing"
)

// TestJSONEncoderHoldsNothing: the encoder a runtime keeps between calls of
// JSON.stringify names no object of a call that is over, however it ended, nor
// one it has left while a call goes on. Such an object may have died, and the
// walk of the heap that counts a runtime's memory comes upon what is there.
func TestJSONEncoderHoldsNothing(t *testing.T) {
	t.Parallel()
	r := newTestRuntime(t, Config{})
	r.SetEvaluator(captureEvaluator)
	looks := 0
	check := func(when string, enc *jsonEncoder, writing int) {
		looks++
		for i, o := range enc.stack {
			if (o != 0) != (i < writing) {
				t.Errorf("%s: place %d of the encoder's stack holds %#x, %d objects being written", when, i, uint32(o), writing)
			}
		}
	}
	r.objSetOwnRaw(r.global, r.atoms.intern("look"), Obj(r.newNativeFunc("look", 1, func(r *Runtime, _ Value, args []Value) (Value, error) {
		for i := range r.held {
			if enc, ok := r.held[i].refs.(*jsonEncoder); ok {
				check("in a call", enc, int(args[0].Number()))
			}
		}
		return Float(1), nil
	})), propWritable|propConfigurable)
	for _, c := range []struct{ src, want string }{
		{"JSON.stringify({ a: { b: { c: 1 } }, get g() { return look(1) }, d: [{}, { get h() { return look(3) } }, look] })", `{"a":{"b":{"c":1}},"g":1,"d":[{},{"h":1},null]}`},
		{"var o = { a: { b: {} } }; o.a.b.c = o; try { JSON.stringify(o) } catch (e) { e.name }", "TypeError"},
		{"try { JSON.stringify([[{ a: { get b() { throw look(4) } } }]]) } catch (e) { String(e) }", "1"},
		{"var o = {}; for (var i = 0; i < 300; i++) o = { o: o }; JSON.stringify(o).length", "1802"},
		{"o = { get g() { throw 2 } }; for (var i = 0; i < 300; i++) o = { o: o }; try { JSON.stringify(o) } catch (e) { e }", "2"},
	} {
		if got := stressRun(t, r, "String((0, eval)("+strconv.Quote(c.src)+"))"); got != c.want {
			t.Errorf("%s = %s, want %s", c.src, got, c.want)
		}
		check(c.src, r.json.enc, 0)
	}
	if looks != 8 {
		t.Errorf("%d looks, want 8", looks)
	}
}
