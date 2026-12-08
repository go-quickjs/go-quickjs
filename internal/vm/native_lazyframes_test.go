//go:build amd64 || arm64

package vm

import "testing"

// TestRegNativeLazyFramesBelowConstruction runs constructions and literals
// whose callers' Go frames the native calls left to Go (nativeMake): the
// construction's frame, made whole by its call, above frames Go has not
// made, a throw in it and a stack read in it, and a frame that keeps its
// arguments between. Every frame is in the stack, in order, natively and
// by the Go table alike.
func TestRegNativeLazyFramesBelowConstruction(t *testing.T) {
	t.Parallel()
	src := `
function C(x) { if (x > 2000) throw new Error("e" + x); this.x = x; this.y = [x]; this.z = {a: x}; }
function f(i) { var o = {k: i}; var a = []; return new C(i); }
function g(i) { return f(i) || 1; }
function kept() { return g(arguments[0]); }
var s = 0, out = [];
try { for (var i = 0; i < 3000; i++) s += kept(i).x; } catch (e) { out.push(e.stack); }
function D() { this.v = h(); }
function h() { return new Error("in ctor").stack; }
function k() { return new D(); }
for (var j = 0; j < 2000; j++) k();
out.push(k().v, s);
out.join("\n")`
	want := nativeRunSrc(t, src, false)
	got := nativeRunSrc(t, src, true)
	if got != want {
		t.Fatalf("native:\n%s\nwant\n%s", got, want)
	}
	const exact = `Error: e2001
    at new C (test:2:37)
    at f (test:3:52)
    at g (test:4:24)
    at kept (test:5:26)
    at test:7:43
Error: in ctor
    at h (test:9:23)
    at new D (test:8:25)
    at k (test:10:23)
    at test:12:10
2001000`
	if got != exact {
		t.Fatalf("got:\n%s\nwant\n%s", got, exact)
	}
}
