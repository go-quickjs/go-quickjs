package vm

import (
	"strings"
	"testing"
)

// roomMark is what the room past an array's length is filled with: a number
// no program of lengthRoomPrograms makes.
const roomMark = 987654321.25

// lengthRoomPrograms are functions of an array that raise its length, or
// read at or past it, every way a script has. f makes the array and dirty
// fills the room its elements have past the length.
var lengthRoomPrograms = []struct{ name, src string }{
	{"length", `const a = f(); dirty(a); a.length += 3; return show(a)`},
	{"length twice", `const a = f(); dirty(a); a.length++; dirty(a); a.length++; return show(a)`},
	{"length of a shortened", `const a = f(); a.length = 2; dirty(a); a.length = 6; return show(a)`},
	{"length shortened in a loop", `const a = f(); for (let i = a.length; i-- > 1;) a.length = i; dirty(a); a.length = 5; return show(a)`},
	{"write past", `const a = f(); dirty(a); a[a.length + 2] = 1; return show(a)`},
	{"write at", `const a = f(); dirty(a); a[a.length] = 1; return show(a)`},
	{"write object past", `const a = f(); dirty(a); a[a.length + 1] = {}; return show(a)`},
	{"defineProperty", `const a = f(); dirty(a); Object.defineProperty(a, a.length + 1, { value: 1, writable: true, enumerable: true, configurable: true }); return show(a)`},
	{"define length", `const a = f(); dirty(a); Object.defineProperty(a, 'length', { value: a.length + 2 }); return show(a)`},
	{"Reflect.set", `const a = f(); dirty(a); Reflect.set(a, 'length', a.length + 2); return show(a)`},
	{"read past", `const a = f(); dirty(a); let s = ''; for (let i = 0; i < 9; i++) s += a[i] + ','; return s`},
	{"read at", `const a = f(); dirty(a); return a[a.length] + ',' + a.at(-1) + ',' + a.at(a.length) + ',' + (a.length in a) + ',' + Object.hasOwn(a, a.length)`},
	{"holes of a read", `const a = f(); delete a[1]; dirty(a); let s = ''; for (let i = 0; i < 9; i++) s += a[i] + ','; return s`},
	{"push", `const a = f(); dirty(a); a.push(1); a.push(2, 3); return show(a)`},
	{"push nothing", `const a = f(); dirty(a); a.push(); return show(a)`},
	{"pop and grow", `const a = f(); a.pop(); a.pop(); dirty(a); a.length += 2; return show(a)`},
	{"pop only", `const a = f(); a.pop(); a.length += 1; dirty(a); return show(a)`},
	{"shift and grow", `const a = f(); a.shift(); dirty(a); a.length += 2; return show(a)`},
	{"unshift", `const a = f(); dirty(a); a.unshift(1, 2); return show(a)`},
	{"splice in", `const a = f(); dirty(a); a.splice(1, 0, 7, 8, 9); return show(a)`},
	{"splice out and grow", `const a = f(); const b = a.splice(1, 2); dirty(a); dirty(b); a.length += 3; b.length += 3; return show(a) + show(b)`},
	{"copyWithin", `const a = f(); dirty(a); a.copyWithin(0, 1); a.length++; return show(a)`},
	{"fill", `const a = f(); dirty(a); a.length += 2; a.fill(5, 0, 2); return show(a)`},
	{"slice", `const a = f(); dirty(a); const b = a.slice(0, 99); dirty(b); b.length++; return show(b)`},
	{"concat", `const a = f(); dirty(a); const b = a.concat(a, [1]); dirty(b); b.length += 2; return show(b)`},
	{"concat a grown", `const a = f(); dirty(a); a.length += 2; return show(a.concat(a))`},
	{"spread", `const a = f(); dirty(a); a.length++; const b = [...a, ...a]; dirty(b); b.length++; return show(b)`},
	{"spread call", `const a = f(); dirty(a); a.length++; return (function () { return arguments.length + ',' + arguments[a.length - 1] + ',' + arguments[a.length] })(...a)`},
	{"apply", `const a = f(); dirty(a); a.length++; return (function (...r) { dirty(r); r.length++; return show(r) }).apply(null, a)`},
	{"rest", `const a = f(); dirty(a); const [x, ...r] = a; dirty(r); r.length += 2; return x + show(r)`},
	{"destructure past", `const a = f(); dirty(a); const [p, q, r, s, t, u] = a; return [p, q, r, s, t, u].map(String).join()`},
	{"destructure by key past", `const a = f(); dirty(a); const { 0: p, 4: q, 5: r } = a; return String(p) + q + r`},
	{"grown in a callback", `const a = f(); let n = 0; a.forEach((x, i) => { if (!i) { dirty(a); a.length += 2 } n++ }); return n + show(a)`},
	{"shortened in a callback", `const a = f(); return a.map((x, i) => { if (!i) { a.length = 1; dirty(a) } return x === undefined ? 'u' : typeof x }).length + show(a)`},
	{"shortened in reduce", `const a = f(); return a.reduceRight((s, x, i) => { if (i === a.length - 1) { a.length = 1; dirty(a) } return s + '/' + x }, '') + show(a)`},
	{"shortened in find", `const a = f(); let s = ''; a.find((x, i) => { if (!i) { a.length = 1; dirty(a) } s += x + ','; return false }); return s`},
	{"shortened in for-of", `const a = f(); let s = ''; for (const x of a) { s += x + ','; if (a.length > 2) { a.length = 2; dirty(a) } } return s`},
	{"shortened in includes", `const a = f(); return a.includes(` + "987654321.25" + `, { valueOf() { a.length = 1; dirty(a); return 0 } }) + ',' + a.length`},
	{"shortened in indexOf", `const a = f(); return a.indexOf(` + "987654321.25" + `, { valueOf() { a.length = 1; dirty(a); return 0 } }) + ',' + a.length`},
	{"shortened in slice", `const a = f(); return show(a.slice({ valueOf() { a.length = 1; dirty(a); return 0 } }))`},
	{"shortened in splice", `const a = f(); return show(a.splice(0, { valueOf() { a.length = 1; dirty(a); return 3 } }))`},
	{"shortened in fill", `const a = f(); a.fill({ valueOf: 0 }, { valueOf() { a.length = 1; dirty(a); return 2 } }); return a.length + ',' + a[1]`},
	{"shortened in copyWithin", `const a = f(); a.copyWithin(0, { valueOf() { a.length = 1; dirty(a); return 1 } }); return show(a)`},
	{"shortened in join", `const a = [{ toString() { a.length = 1; dirty(a); return 'x' } }, 1, 2]; a.push(3); return a.join()`},
	{"shortened in sort", `const a = f(); a.sort((x, y) => { a.length = 1; dirty(a); return x - y }); return show(a)`},
	{"shortened in concat", `const a = f(); Object.defineProperty(a, Symbol.isConcatSpreadable, { get() { a.length = 1; dirty(a); return true } }); return show([].concat(a))`},
	{"shortened in JSON", `const a = [{ toJSON() { a.length = 1; dirty(a); return 0 } }, 1, 2]; a.push(3); return JSON.stringify(a)`},
	{"shortened in a loop's body", `const a = f(); let s = ''; for (let i = 0, n = a.length; i < n; i++) { s += a[i] + ','; if (!i) { a.length = 1; dirty(a) } } return s`},
	{"sort", `const a = f(); a.push(-1); dirty(a); a.sort(); a.length += 2; return show(a)`},
	{"reverse", `const a = f(); dirty(a); a.length++; a.reverse(); a.length++; return show(a)`},
	{"toSorted", `const a = f(); dirty(a); const b = a.toSorted(); dirty(b); b.length++; return show(b)`},
	{"toSpliced", `const a = f(); dirty(a); const b = a.toSpliced(1, 1, 5, 6); dirty(b); b.length++; return show(b)`},
	{"with", `const a = f(); dirty(a); const b = a.with(0, 4); dirty(b); b.length++; return show(b)`},
	{"flat", `const a = f(); dirty(a); const b = [a, a].flat(); dirty(b); b.length++; return show(b)`},
	{"filter", `const a = f(); dirty(a); const b = a.filter(x => x); dirty(b); b.length++; return show(b)`},
	{"from", `const a = f(); dirty(a); a.length++; const b = Array.from(a); dirty(b); b.length++; return show(b)`},
	{"keys", `const a = f(); dirty(a); a.length += 2; let s = ''; for (const k in a) s += k; return s + Object.keys(a) + Object.values(a).length + Object.entries(a).length`},
	{"entries", `const a = f(); dirty(a); a.length += 2; let s = ''; for (const [i, x] of a.entries()) s += i + ':' + x + ' '; return s`},
	{"new Array", `const a = new Array(4); a.length = 1; dirty(a); a.length = 9; return show(a)`},
	{"new Array grown", `const a = new Array(4); a[0] = 1; a.length = 2; dirty(a); a[6] = 1; return show(a)`},
	{"literal's room", `const a = [1, , 3]; a.length = 2; dirty(a); a.length = 6; return show(a)`},
	{"split", `const a = 'a,b,c'.split(','); a.pop(); dirty(a); a.length += 2; return show(a)`},
	{"match", `const a = 'abcabc'.match(/b/g); a.pop(); dirty(a); a.length += 2; return show(a)`},
	{"exec", `const a = /(b)(x)?/.exec('abc'); a.length = 2; dirty(a); a.length += 2; return show(a)`},
	{"arguments", `return (function () { arguments.length = 6; return Array.prototype.slice.call(arguments).map(String).join() })(1, 2)`},
	{"typed from", `const a = f(); dirty(a); a.length++; return Float64Array.from(a).join()`},
	{"seal and grow", `const a = f(); dirty(a); Object.preventExtensions(a); a.length += 2; return show(a)`},
	{"clone", `const a = f(); dirty(a); const b = clone(a); dirty(b); b.length++; return show(b)`},
	{"clone a grown", `const a = f(); a.length = 1; dirty(a); a.length = 4; return show(clone(a))`},
}

// lengthRoomSetup's makers give arrays of numbers, of objects, with holes and
// of doubles; show reads all an array holds, by index, by key and natively.
const lengthRoomSetup = `
	function show(a) {
		let s = a.length + ':';
		for (let i = 0; i < a.length; i++) s += (i in a) + '=' + (typeof a[i] === 'object' ? 'o' : a[i]) + ' ';
		return s + Object.keys(a).join() + JSON.stringify(a.map(x => typeof x)) + a.join();
	}
	class Num { constructor(i) { this.i = i } valueOf() { return this.i } }
	const makers = [
		() => { const a = []; for (let i = 0; i < 4; i++) a.push(i + 1); return a },
		() => { const a = []; for (let i = 0; i < 4; i++) a[i] = i + 0.5; return a },
		() => { const a = []; for (let i = 0; i < 4; i++) a.push(new Num(i)); return a },
		() => { const a = [1, 2, 3]; a[5] = 6; a.length = 4; return a },
		() => [1, 2, 3, 4],
	];
`

// roomRanNatively reports whether r's function name ran native code, in a
// build with the JIT.
var roomRanNatively func(r *Runtime, name string) bool

// TestLengthRaisedOverRoom shows that what an array's elements hold past its
// length, which nothing clears where nothing was ever written there, is no
// script's to see: with that room full of a number, each way of raising the
// length, of writing or reading at or past it, and of shortening the array
// under a built-in or a loop that has read the longer length, does what it
// does with the room as it was made. The interpreter's and, with the JIT,
// native code's: each program runs often enough to be compiled.
func TestLengthRaisedOverRoom(t *testing.T) {
	t.Parallel()
	for _, jit := range []bool{false, true} {
		native, rounds := 0, "20"
		if jit {
			rounds = "400"
		}
		run := func(dirty bool) (*Runtime, *int) {
			r := newTestRuntime(t, Config{JIT: jit})
			jitDecidedForTest(r)
			filled := new(int)
			def := func(name string, fn func(*Runtime, Value, []Value) (Value, error)) {
				r.objSetOwnRaw(r.global, r.atoms.intern(name), Obj(r.newNativeFunc(name, 1, fn)), propDefault)
			}
			def("dirty", func(r *Runtime, _ Value, args []Value) (Value, error) {
				if dirty && args[0].IsObject() {
					e := r.objElemsRoom(args[0].Object())
					room := e[len(e):cap(e)]
					for i := range room {
						room[i] = Float(roomMark)
					}
					*filled += len(room)
				}
				return Undefined, nil
			})
			def("clone", func(r *Runtime, _ Value, args []Value) (Value, error) {
				s, err := r.Serialize(args[0], nil, nil)
				if err != nil {
					return Undefined, err
				}
				return r.Deserialize(s, nil)
			})
			if _, err := r.Run(compileForTest(t, lengthRoomSetup)); err != nil {
				t.Fatal(err)
			}
			return r, filled
		}
		clean, _ := run(false)
		full, filled := run(true)
		for i, p := range lengthRoomPrograms {
			fn := "room" + strings.Repeat("x", i)
			src := "function " + fn + "(f) { " + p.src + " }\n" + `(function () {
				let out = [], rounds = ` + rounds + `;
				for (const f of makers) {
					let last;
					for (let i = 0; i < rounds; i++) { const s = ` + fn + `(f); if (i && s !== last) return 'round ' + i + ': ' + s + ' after ' + last; last = s }
					out.push(last);
				}
				return out.join('\n');
			})()`
			ask := func(r *Runtime) string {
				v, err := r.Run(compileForTest(t, src))
				if err != nil {
					t.Fatalf("%s: %v", p.name, err)
				}
				return r.strGo(v.String())
			}
			*filled = 0
			want, got := ask(clean), ask(full)
			if got != want {
				t.Errorf("jit %v: %s with the room full:\n%s\nwant\n%s", jit, p.name, got, want)
			}
			if strings.Contains(want+got, "987654321.25") {
				t.Errorf("jit %v: %s shows the room: %s", jit, p.name, got)
			}
			if *filled == 0 && p.name != "arguments" {
				t.Errorf("jit %v: %s: no array had room to fill", jit, p.name)
			}
			if roomRanNatively != nil && roomRanNatively(full, fn) {
				native++
			}
		}
		if roomRanNatively != nil && jit && native < len(lengthRoomPrograms)*3/4 {
			t.Errorf("%d of %d programs ran natively", native, len(lengthRoomPrograms))
		}
	}
}
