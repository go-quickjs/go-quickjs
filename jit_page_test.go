package quickjs_test

import (
	"os"
	"testing"

	quickjs "github.com/go-quickjs/go-quickjs"
	"github.com/go-quickjs/go-quickjs/internal/vm"
)

// pageSrc is a page of a server: classes, objects of a few layouts, a template
// string for each, and at last the objects themselves, so that a write that
// went to another property shows.
const pageSrc = `(function () {
class Item {
	constructor(id, tags) { this.id = id; this.tags = tags; this.seen = 0 }
	price() { return this.id * 3 + this.tags.length }
}
class Offer extends Item {
	constructor(id, tags, cut) { super(id, tags); this.cut = cut }
	price() { return super.price() - this.cut }
}
function row(item) {
	item.seen++;
	return '<li id="' + item.id + '">' + item.tags.map(t => t.toUpperCase()).join(',') + ': ' + item.price() + '</li>';
}
function page(n) {
	const items = [];
	for (let i = 0; i < 40; i++) {
		const item = i % 3 ? new Item(n + i, ['a', 'b' + i % 5]) : new Offer(n + i, ['c'], i % 7);
		if (i % 4 == 0) item['at' + i % 8] = i;
		items.push(item);
	}
	const by = new Map();
	for (const it of items) by.set(it.id % 9, (by.get(it.id % 9) ?? 0) + it.price());
	return items.map(row).join('') + JSON.stringify([...by].sort((a, b) => a[0] - b[0])) + JSON.stringify(items);
}
return page(request) })()`

// TestPagesAreTheInterpreters runs a page as a server does, one Program again and
// again in a runtime whose compiles are made in the background, and compares
// each answer with the interpreter's. When a compile is over and when the heap
// is collected depends on the machine, so that it is many runtimes, each new.
func TestPagesAreTheInterpreters(t *testing.T) {
	t.Parallel()
	const requests = 60
	runtimes := 120
	if steps := os.Getenv("QJS_GC_STEPS"); os.Getenv("QJS_GC_STRESS") != "" || steps != "" && steps != "0" {
		// Each safepoint is a collection's or a step of a mark's, and a runtime takes ten
		// times as long and more. Without the JIT it is the interpreter that is compared with itself.
		if runtimes = 40; vm.HostJITEnabled == nil {
			runtimes = 2
		}
	}
	pages := func(n int, opts ...quickjs.Option) (got [requests]string) {
		// Compiled for each runtime, as by a server that has just started.
		page, err := quickjs.Compile("page.js", pageSrc)
		if err != nil {
			t.Fatal(err)
		}
		rt := quickjs.New(opts...)
		defer rt.Close()
		for i := range got {
			if err := rt.Set("request", 1000000+i); err != nil {
				t.Fatal(err)
			}
			v, err := rt.RunProgram(page)
			if err != nil {
				t.Fatalf("runtime %d, request %d: %v", n, i, err)
			}
			got[i] = v.String()
		}
		return got
	}
	want := pages(-1)
	for n := range runtimes {
		for i, got := range pages(n, quickjs.WithJIT(), quickjs.WithJITBackground(true)) {
			if got != want[i] {
				t.Fatalf("runtime %d, request %d: the page is\n%s\nwant\n%s", n, i, got, want[i])
			}
		}
	}
}
