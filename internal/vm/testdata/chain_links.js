// What each reader of a prototype chain finds once an object in the middle of
// the chain, C, is given a prototype, P, after the chain was read, and P then
// changes: O1 and O2 -> A -> B -> C -> P. Each form reads the chain until its
// site is warm, before C has P and after, changes P and tells what it finds.
var F = {}, O1, O2
function two(f) { return f(O1) + "," + f(O2) }
function link(P, warm) {
	const C = { m: 1 }, B = Object.create(C), A = Object.create(B)
	const o = Object.create(A), o2 = Object.create(A); o.a = 1; o2.a = 2
	const all = () => { for (let i = 0; i < 60; i++) warm(i & 1 ? o : o2, i) }
	all(); Object.setPrototypeOf(C, P); all()
	O1 = o; O2 = o2
	return o
}
F.delete = () => { const P = { x: 1 }, f = o => o.x, o = link(P, f); delete P.x; return two(f) }
F.getter = () => { const P = { x: 1 }, f = o => o.x, o = link(P, f); Object.defineProperty(P, "x", { get() { return 4 } }); return two(f) }
F.replaced = () => { const P = { x: 1, y: 2 }, f = o => o.y, o = link(P, f); delete P.x; delete P.y; P.z = 7; P.y = 8; return two(f) }
F.added = () => { const P = {}, f = o => o.x, o = link(P, f); P.x = 5; return two(f) }
F.above = () => { const Q = {}, P = Object.create(Q), f = o => o.x, o = link(P, f); Q.x = 6; const r = two(f); Object.setPrototypeOf(P, { x: 7 }); return r + "," + two(f) }
F.computed = () => { const P = { x: 1 }, k = "x", f = o => o[k], o = link(P, f); delete P.x; return two(f) }
F.setter = () => { const P = {}, add = (q, i) => { q.x = i; return q }, mk = o => Object.create(Object.getPrototypeOf(o)), o = link(P, (o, i) => { add({ ["z" + i % 3]: 1 }, i); add(mk(o), i) }); let set = 0; Object.defineProperty(P, "x", { set(v) { set += v } }); return Object.keys(add(mk(o), 9)) + "/" + Object.keys(add(mk(o), 8)) + "/" + set }
F.construct = () => { const P = {}, add = (q, i) => { q.x = i }; function K(i) { this.a = 1; add(this, i) } function J(i) { this["z" + i % 3] = 1; add(this, i) } const o = link(P, (o, i) => { K.prototype = Object.getPrototypeOf(o); new J(i); new K(i) }); let set = 0; Object.defineProperty(P, "x", { set(v) { set += v } }); return Object.keys(new K(9)) + "/" + Object.keys(new K(8)) + "/" + set }
F.readonly = () => { const P = {}, add = (q, i) => { q.x = i }, mk = o => Object.create(Object.getPrototypeOf(o)), o = link(P, (o, i) => { add({ ["z" + i % 3]: 1 }, i); add(mk(o), i) }); Object.defineProperty(P, "x", { value: 1 }); const q = mk(o); add(q, 5); return Object.keys(q) + "/" + q.x }
F.in = () => { const P = {}, f = o => "x" in o, o = link(P, f); const r = [two(f)]; P.x = 1; r.push(two(f)); delete P.x; r.push(two(f)); return r.join() }
F.forin = () => { const P = {}, f = o => { let s = ""; for (const k in o) s += k; return s }, C0 = f, o = link(P, f); P.x = 1; return two(f) }
F.forinNone = () => { const P = {}; const C = {}, B = Object.create(C), A = Object.create(B), o = Object.create(A); o.a = 1; const f = o => { let s = ""; for (const k in o) s += k; return s }; const all = () => { for (let i = 0; i < 60; i++) f(o) }; all(); Object.setPrototypeOf(C, P); all(); P.x = 1; return f(o) }
F.json = () => { const P = {}, f = o => JSON.stringify([o, { b: o }]), o = link(P, f); P.toJSON = () => "P"; return two(f) }
F.arrayIter = () => {
	const AI = Object.getPrototypeOf([][Symbol.iterator]()), IT = Object.getPrototypeOf(AI), was = Object.getPrototypeOf(IT), P = Object.create(was)
	let closed = 0; const f = () => { for (const v of [1, 2, 3]) if (v === 2) break; const [a] = [4, 5]; return closed }
	for (let i = 0; i < 60; i++) f(); Object.setPrototypeOf(IT, P); for (let i = 0; i < 60; i++) f()
	P.return = function () { closed++; return {} }; const r = f(); delete P.return; Object.setPrototypeOf(IT, was); return r + "," + f()
}
F.classes = () => { class A { } class B { get id() { return 1 } } class C extends B { } const c = new C, f = o => o.hook, all = () => { for (let i = 0; i < 60; i++) f(c) }; all(); Object.setPrototypeOf(B.prototype, A.prototype); all(); A.prototype.hook = "added"; return f(c) }
F.statics = () => { class A { } class B { static s() { } } class C extends B { } class D extends C { } const f = o => o.hook, all = () => { for (let i = 0; i < 60; i++) f(D) }; all(); Object.setPrototypeOf(B, A); all(); A.hook = "added"; return f(D) }
F.instanceof = () => { const P = {}, f = o => { class T { } return o.x }, o = link(P, f); function T() { } T.prototype = P; const r = o instanceof T; T.prototype = {}; return r + "," + (o instanceof T) }
F.loop = () => { const P = { x: 1 }, f = o => o.x, o = link(P, f); let s = 0; const g = n => { for (let i = 0; i < n; i++) { if (i === n >> 1) delete P.x; const v = O2.x; s += v === undefined ? 0 : v === 1 ? 1 : 1e6 } return s }; return g(4000) }
F.swap = () => { const A = { a: 1 }, B = { b: 1 }, f = o => o.x, w = p => { const q = Object.create(Object.create(p)); for (let i = 0; i < 60; i++) f(q); return q }; Object.setPrototypeOf(A, B); w(A); Object.setPrototypeOf(A, null); Object.setPrototypeOf(B, A); const q = w(B); A.x = 5; const r = f(q); B.x = 6; return r + "," + f(q) }
F.back = () => { const P = {}, Q = {}, C = { m: 1 }, o = Object.create(Object.create(Object.create(C))), f = o => o.x, r = []; for (let k = 0; k < 9; k++) { Object.setPrototypeOf(C, k & 1 ? Q : P); for (let i = 0; i < 20; i++) f(o); P.x = "P" + k; r.push(f(o)); Q.x = "Q" + k; r.push(f(o)); delete P.x; r.push(f(o)); delete Q.x; r.push(f(o)) } return r.join() }
function chainLinks() {
	const out = []
	for (const k in F) { let r; try { r = String(F[k]()) } catch (e) { r = e.name } out.push(k + ": " + r) }
	return out.join("\n")
}
