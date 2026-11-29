//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"fmt"
	"testing"
)

// argsPastSrc reads arguments[2] of calls given one argument: past the
// arguments, where the arguments object, made, would have no element and
// a read goes up its chain. past is called from Go (pastGo's loop of
// one-argument calls) and natively by drive.
const argsPastSrc = `
function past(a) { var v = arguments[2]; return v === undefined ? a : v }
function drive(n) { var s = 0; for (var i = 0; i < n; i++) s += past(i); return s }
function protoPast(a) { var p = {2: 40}; Object.setPrototypeOf(arguments, p); return arguments[2] + a }
function protoDrive(n) { var s = 0; for (var i = 0; i < n; i++) s += protoPast(i); return s }
`

// TestJITArgumentsPastTheirCount has native code read an index past a
// call's arguments, entered by Go and called natively, and checks that it
// reads undefined without leaving native code (jitArgumentOf): no host
// exit at args_index, and drive's native calls of past stay native, past
// never found not to pay as a native callee. As V8 loads an index past an
// object's elements, the chain checked at each read: an element put on
// Object.prototype before the first call, or once the code is warm, is
// read; one on a prototype the arguments object was given is read too.
// Each answer is the interpreter's, with the native handlers and the Go
// table, the collector idle and marking.
func TestJITArgumentsPastTheirCount(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	type step struct{ src, want string }
	cases := []struct {
		name string
		// pre runs before the first call; warm, each round, before the
		// steps, which run once.
		pre, warm string
		steps     []step
		// native says past's code must read the index natively, its
		// args_index never left at.
		native bool
	}{
		{"absent", "", "drive(200)", []step{{"''+drive(200)", "19900"}, {"''+past(5)", "5"}}, true},
		{"proto before", "Object.prototype[2] = 7", "drive(200)", []step{{"''+drive(200)", "1400"}, {"''+past(5)", "7"}}, false},
		{"proto after", "", "drive(200)", []step{{"Object.prototype[2] = 7; ''+drive(200)", "1400"}, {"''+past(5)", "7"}}, false},
		{"own proto", "", "protoDrive(200)", []step{{"''+protoDrive(200)", "27900"}}, false},
	}
	for _, native := range []bool{true, false} {
		t.Run(fmt.Sprintf("native=%v", native), func(t *testing.T) {
			nativeForTest(t, native)
			regBothMarking(t, func(t *testing.T) {
				for _, tc := range cases {
					t.Run(tc.name, func(t *testing.T) {
						rts := regNativeRuntimes(t, argsPastSrc)
						r := rts[0]
						run := func(rt *Runtime, src string) {
							if _, err := rt.Run(compileForTest(t, src)); err != nil {
								t.Fatal(err)
							}
						}
						for _, rt := range rts {
							if tc.pre != "" {
								run(rt, tc.pre)
							}
							f, _ := rt.GetProp(Obj(rt.Global()), rt.Intern("past"))
							for range 400 {
								if _, err := rt.Call(f, Undefined, []Value{Int(1)}); err != nil {
									t.Fatal(err)
								}
							}
							for range 30 {
								run(rt, tc.warm)
							}
						}
						before := r.RegNativeStats().HostOps["args_index"]
						for _, s := range tc.steps {
							var got [2]string
							for i, rt := range rts {
								v, err := rt.Run(compileForTest(t, s.src))
								got[i] = regNativeShow(rt, v, err)
							}
							if got[0] != got[1] || got[0] != s.want {
								t.Fatalf("%s: with the JIT %q, without %q, want %q", s.src, got[0], got[1], s.want)
							}
						}
						if !tc.native {
							return
						}
						if n := r.RegNativeStats().HostOps["args_index"] - before; n != 0 {
							t.Errorf("%d host exits at args_index once warm, want 0", n)
						}
						_, e := regProfitEntry(t, r, "past")
						_, d := regProfitEntry(t, r, "drive")
						if e.life.notNative || d.life.entrySlow {
							t.Errorf("drive's native calls of past not native: past notNative %v, drive judged slow %v", e.life.notNative, d.life.entrySlow)
						}
					})
				}
			})
		})
	}
}
