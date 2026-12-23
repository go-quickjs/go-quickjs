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
			if got := v.String().Go(); got != tt.want {
				t.Errorf("%s: got %s, want %s", tt.src, got, tt.want)
			}
			r.Close()
		}
	}
}
