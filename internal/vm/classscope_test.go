package vm

import "testing"

// TestClassScopeAfterThrow holds each evaluation of a class in a loop to
// bindings of its own -- its name's, its computed keys', its private
// names' -- where the evaluation before threw before the class was made: a
// closure it left keeps its name in its dead zone, and its private name.
func TestClassScopeAfterThrow(t *testing.T) {
	t.Parallel()
	const run = `var kept = [], keep = f => kept.push(f), read = f => { try { return typeof f() } catch (e) { return e.name } };
		function loop(turn) { kept = []; turn(); return kept.map(read).join() }`
	for _, tt := range []struct{ src, want string }{
		{"for (let i = 0; i < 3; i++) try { (class X extends (keep(() => X), i & 1 ? null.x : Object) {}) } catch {}", "function,ReferenceError,function"},
		{"for (let i = 0; i < 2; i++) try { (class X { [(keep(() => X), 'k')] = 1; [i ? 'z' : null.x] = 1 }) } catch {}", "ReferenceError,function"},
		{"var i = 0; do try { (class X { [(keep(() => X), i ? 'k' : null.x)] = 1 }) } catch {} while (++i < 2)", "ReferenceError,function"},
		{"var i = 0; out: while (i < 2) try { (class X extends (keep(() => X), i++ ? Object : null.x) {}) } catch { continue out }", "ReferenceError,function"},
		{"let made; for (const i of [0, 1]) try { (class X { #a; static has = keep(o => { if (#a in made !== (i === 1)) throw new RangeError }); static x = made = new X; static y = i ? 1 : null.x }) } catch {}", "undefined,undefined"},
	} {
		for _, native := range []bool{true, false} {
			r := newTestRuntime(t, Config{}.withNative(native))
			v, err := r.Run(compileForTest(t, run+"; loop(function() { "+tt.src+" })"))
			if err != nil {
				t.Fatalf("%s: %v", tt.src, err)
			}
			if got := r.strGo(v.String()); got != tt.want {
				t.Errorf("%s: got %s, want %s", tt.src, got, tt.want)
			}
			r.Close()
		}
	}
}

// TestClassScopeOnce holds a class outside a loop to one evaluation in a
// call of its function, whichever way the code goes to it and on from it:
// what a closure of an evaluation that threw keeps is no other binding's
// afterwards, a let's, a const's or another class's.
func TestClassScopeOnce(t *testing.T) {
	t.Parallel()
	const setup = `var kept = [], keep = f => kept.push(f), read = f => { try { return typeof f() } catch (e) { return e.name } };
		function next(f) { const it = f(); let r; do r = it.next(); while (!r.done) }
		function thrown(f) { const it = f(); it.next(); it.throw(1); it.next() }
		function returned(f) { const it = f(); it.next(); it.return(1) }`
	const (
		class = "try { (class X extends (keep(() => X), null.x) {}) } catch {} "
		after = "{ let y = 5; keep(() => y) } { const z = '6'; keep(() => z) } (class W { static { keep(() => W) } }); "
		want  = "ReferenceError,number,string,function"
	)
	for _, src := range []string{
		"(function() { " + class + after + "})()",
		"next(function*() { try { (class X extends (keep(() => X), yield, null.x) {}) } catch {} yield; " + after + "yield })",
		"next(function*() { try { (class X extends (keep(() => X), yield* [1, 2], null.x) {}) } catch {} " + after + "yield })",
		"thrown(function*() { try { (class X extends (keep(() => X), yield) {}) } catch {} " + after + "yield })",
		"returned(function*() { try { (class X extends (keep(() => X), yield) {}) } finally { " + after + "} })",
		"(async function() { try { (class X extends (keep(() => X), await 1, null.x) {}) } catch {} await 2; " + after + "})()",
		"(async function() { try { (class X extends (keep(() => X), await Promise.reject(1)) {}) } catch {} " + after + "})()",
		"(function() { try { } finally { " + class + after + "} })()",
		"(function() { try { return } finally { " + class + after + "} })()",
		"(function() { try { try { null.x } finally { " + class + after + "} } catch {} })()",
		"(function() { out: { try { break out } finally { " + class + after + "} } })()",
		"(function() { out: { try { try { break out } finally { " + class + "} } finally { " + after + "} } })()",
		"(function() { try { try { return } finally { (class X extends (keep(() => X), null.x) {}) } } catch {} finally { " + after + "} })()",
		"(function() { switch (1) { case 1: " + class + "case 2: " + after + "default: } })()",
		"(function() { switch (1) { default: " + class + "break; case 2: } " + after + "})()",
		"(function() { out: { inner: { " + class + "break inner } " + after + "break out } })()",
		"(function() { out: { try { (class X extends (keep(() => X), null.x) {}) } catch { break out } } " + after + "})()",
	} {
		for _, native := range []bool{true, false} {
			r := newTestRuntime(t, Config{}.withNative(native))
			_, err := r.Run(compileForTest(t, setup+"; "+src))
			if err == nil {
				err = r.DrainJobs()
			}
			if err != nil {
				t.Fatalf("%s: %v", src, err)
			}
			v, err := r.Run(compileForTest(t, "kept.map(read).join()"))
			if err != nil {
				t.Fatalf("%s: %v", src, err)
			}
			if got := r.strGo(v.String()); got != want {
				t.Errorf("%s: got %s, want %s", src, got, want)
			}
			r.Close()
		}
	}
}
