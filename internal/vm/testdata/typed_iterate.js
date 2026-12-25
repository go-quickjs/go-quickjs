// Programs that iterate typed arrays whose length property is not how many
// elements they have (TestTypedIterate): an array iterator goes by the
// elements and never reads the property. typedIterate() is the results,
// which testdata/typed_iterate.want has of Node:
//
//   node -e "$(cat typed_iterate.js); console.log(typedIterate())" > typed_iterate.want

function typedIterate() {
    const out = [];
    const givers = {
        none: o => o,
        longer: o => Object.defineProperty(o, "length", { value: 5 }),
        shorter: o => Object.defineProperty(o, "length", { value: 1 }),
        getter: o => Object.defineProperty(o, "length", { get() { out.push("asked"); return 5 } }),
        inherited: o => Object.setPrototypeOf(o, Object.create(Uint8Array.prototype, { length: { value: 7 } })),
        array: o => Object.setPrototypeOf(o, Array.prototype),
    };
    const ways = {
        forOf: o => { let s = ""; for (const x of o) s += x + ","; return s },
        spread: o => [...o].length,
        args: o => Math.max(...o),
        from: o => Uint8Array.from(o).join(),
        arrayFrom: o => Array.from(o).length,
        keys: o => [...Array.prototype.keys.call(o)].join(),
        entries: o => [...Array.prototype.entries.call(o)].join(";"),
        values: o => [...Array.prototype.values.call(o)].join(),
        set: o => new Set(o).size,
        pattern: o => { const [a, b, c, d] = o; return [a, b, c, d].join() },
        rest: o => { const [a, ...r] = o; return r.length },
        delegate: o => [...(function* () { yield* o })()].length,
        next: o => { const it = o[Symbol.iterator](); let n = 0; while (!it.next().done) n++; return n },
        detached: o => { let s = ""; for (const x of o) { s += x; o.buffer.transfer() } return s },
    };
    for (const g in givers) {
        for (const w in ways) {
            const seen = new Set();
            for (let i = 0; i < 40; i++) {
                const o = new Uint8Array([1, 2, 3]);
                givers[g](o);
                try { seen.add(ways[w](o)) } catch (e) { seen.add(e.name) }
            }
            out.push(g + " " + w + "\t" + [...seen].join("/"));
        }
    }
    return out.join("\n");
}
