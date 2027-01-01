//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"fmt"
	"testing"
)

// updateStepSetup's functions step a property or an element that holds what
// v is, by every form of ++ and --, and add 1 to it: for its effect, as one
// operation, and for its value (val_), a postfix's the old number. acc's
// property is a getter and a setter.
const updateStepSetup = `
const o = { a: 0 }, x = [0, 0, 0];
let held;
const acc = { get a() { return held }, set a(v) { held = v } };
const forms = {
	inc(k, v) { x[k] = v; ++x[k]; return x[k] }, dec(k, v) { x[k] = v; --x[k]; return x[k] }, post(k, v) { x[k] = v; x[k]++; return x[k] },
	incK(k, v) { x[1] = v; ++x[1]; return x[1] }, decK(k, v) { x[1] = v; --x[1]; return x[1] }, postK(k, v) { x[1] = v; x[1]--; return x[1] },
	incP(k, v) { o.a = v; ++o.a; return o.a }, decP(k, v) { o.a = v; --o.a; return o.a }, postP(k, v) { o.a = v; o.a++; return o.a },
	incA(k, v) { acc.a = v; ++acc.a; return acc.a }, decA(k, v) { acc.a = v; acc.a--; return acc.a },
	val_inc(k, v) { x[k] = v; const u = ++x[k]; return tell(u, x[k], u) }, val_incP(k, v) { o.a = v; const u = ++o.a; return tell(u, o.a, u) },
	val_incA(k, v) { acc.a = v; const u = ++acc.a; return tell(u, held, u) }, val_incK(k, v) { x[1] = v; const u = ++x[1]; return tell(u, x[1], u) },
	val_post(k, v) { x[k] = v; const u = x[k]++; return tell(u, x[k], u + one(u)) }, val_postP(k, v) { o.a = v; const u = o.a++; return tell(u, o.a, u + one(u)) },
	val_postA(k, v) { acc.a = v; const u = acc.a++; return tell(u, held, u + one(u)) }, val_postK(k, v) { x[1] = v; const u = x[1]++; return tell(u, x[1], u + one(u)) },
	add(k, v) { x[k] = v; x[k] += 1; return x[k] }, addK(k, v) { x[1] = v; x[1] += 1; return x[1] }, addP(k, v) { o.a = v; o.a += 1; return o.a },
};
const one = u => typeof u == "bigint" ? 1n : 1;
// The value of the expression, where what was stored is what it says.
const tell = (value, stored, says) => Object.is(stored, says) ? value : "stored " + typeof stored + String(stored);
const values = ["7", "x", "", 5, -0, 0.5, null, undefined, true, " 7 ", "0x10", { valueOf() { return "3" } }, 1n, Symbol()];
function show(f, k, v) { try { v = f(k, v); return typeof v + (Object.is(v, -0) ? "-0" : v) } catch (e) { return e.name } }
function answers(f, turns, from, some) {
	const out = [];
	for (let i = 0; i < turns; i++) { const j = (from + i) % some; out[j] = show(f, i % 3, values[j]) }
	return out.join();
}`

// ++ and -- of a property or an element that holds a string step its
// number, in code that met strings as in the interpreter: native code had
// made them as an addition of 1, and from its first compile for a string
// ++o.a of "7" was "71".
func TestJITStepsOfStrings(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		names []string
		want  string
	}{
		{[]string{"inc", "incK", "incP", "incA", "post", "postP", "val_inc", "val_incK", "val_incP", "val_incA"},
			"number8,numberNaN,number1,number6,number1,number1.5,number1,numberNaN,number2,number8,number17,number4,bigint2,TypeError"},
		{[]string{"dec", "decK", "decP", "decA", "postK"},
			"number6,numberNaN,number-1,number4,number-1,number-0.5,number-1,numberNaN,number0,number6,number15,number2,bigint0,TypeError"},
		{[]string{"val_post", "val_postK", "val_postP", "val_postA"},
			"number7,numberNaN,number0,number5,number-0,number0.5,number0,numberNaN,number1,number7,number16,number3,bigint1,TypeError"},
		{[]string{"add", "addK", "addP"},
			"string71,stringx1,string1,number6,number1,number1.5,number1,numberNaN,number2,string 7 1,string0x101,string31,TypeError,TypeError"},
	} {
		for _, name := range c.names {
			for _, by := range []string{"own", "inlined"} {
				t.Run(by+"/"+name, func(t *testing.T) {
					t.Parallel()
					var rounds []string
					setup := fmt.Sprintf("%s\nconst own = forms.%s, inlined = (k, v) => own(k, v)", updateStepSetup, name)
					call := "answers(" + by + ", "
					// Strings alone, strings and numbers, all but what throws,
					// and everything.
					for _, some := range []string{"0, 3", "0, 9", "3, 11", "0, 14"} {
						for range 6 {
							rounds = append(rounds, call+"400, "+some+")")
						}
					}
					r := jitAgreesForTest(t, setup, rounds...)
					if r.RegNativeStats().Entries == 0 {
						t.Error("no native code ran")
					}
					v, err := r.Run(compileForTest(t, "''+"+call+"400, 0, 14)"))
					if err != nil {
						t.Fatal(err)
					}
					if got := r.strGo(v.String()); got != c.want {
						t.Errorf("%s of each value: %s\nwant %s", name, got, c.want)
					}
				})
			}
		}
	}
}
