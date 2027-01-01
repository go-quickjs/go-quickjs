// Makes one or more of each kind of value the heap lays out, empty ones among
// them, which have nothing where another has its values or its text.
const out = [];
const say = (...values) => out.push(values.map(String).join(' '));

function add(a, b) { return a + b }
function sum(n) { let s = 0; for (let i = 0; i < n; i++) s = add(s, i); return s }
for (let k = 0; k < 40; k++) sum(600);
say('calls', sum(600), (function () { return arguments.length })());

const empty = [];
say('empty', empty.length, empty.concat([]).length, Object.keys(empty).length,
  JSON.stringify(empty), [...empty].length, empty.slice().length, empty.join().length);
empty.push(1); empty.length = 0; empty.push(2);
const room = new Array(50);
say('room', empty[0], room.length, room.indexOf(1), (room[3] = 'x', room.join('').length));
say('arrays', [1, 2, 3].map(x => x * 2), [3, 1, 2].sort(), Array.from({ length: 300 }, (_, i) => i).reduce(add));

let text = '';
for (let i = 0; i < 300; i++) text += String.fromCharCode(97 + i % 26);
say('strings', text.length, text.slice(3, 9).toUpperCase(), text.split('a').length,
  ('é' + text).length, 'ü€😀'.length, ''.concat('').length, [].join('').length);

const map = new Map(), set = new Set();
say('no entries', map.size, map.get(1), [...map].length, set.has(1), [...set].length);
for (let i = 0; i < 200; i++) { map.set('k' + i, { i }); set.add(i) }
map.delete('k3');
say('entries', map.size, map.get('k199').i, [...set].length, (map.clear(), map.size));

say('regexps', 'ab-12 c-'.replace(/(\w+)-(\d*)/g, '$2$1'), /(\w)-/.exec('x-9')[1], 'zz'.match(/a/),
  /(?<n>b)?c/.exec('c').groups.n);

for (const T of [Int8Array, Uint8Array, Float64Array, BigInt64Array]) {
  const none = new T(0), some = new T(20);
  say(T.name, none.length, none.slice().length, some.length, some.subarray(1, 3).length, some[19]);
}

class A { #p = 1; static none = []; constructor(...rest) { this.rest = rest } get p() { return this.#p } }
class B extends A { }
function* g() { yield* []; yield 1 }
const { a = 1, ...others } = {};
say('objects', new B().rest.length, new B(1, 2).p, [...g()].length, a, Object.keys(others).length,
  Object.entries({}).length, 12345678901234567890n * 3n);

// Garbage is made until a collection has let go of what only weak references
// hold: of one at least, since a word on the stack may look like another. A
// turn that asks a weak reference holds what it answers until the turn ends,
// so the garbage is made in a turn of its own.
const weak = [];
(() => { for (let i = 0; i < 100; i++) weak.push(new WeakRef({ i, s: 'n' + i, n: [i] })) })();
function litter() { const made = []; for (let i = 0; i < 20000; i++) made.push({ i, n: [i], s: 'n' + i }); return made.length }
const turn = () => new Promise(done => setTimeout(done));
(async () => {
  let turns = 0;
  do {
    if (++turns > 1000) throw new Error('nothing was collected');
    await turn();
    litter();
    await turn();
  } while (weak.every(w => w.deref()));
  say('collected', (await Promise.all([])).length);
  console.log(out.join('\n'));
})();
