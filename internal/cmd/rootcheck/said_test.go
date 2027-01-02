package main

import (
	"maps"
	"path/filepath"
	"testing"
)

// TestSilentCache reads a package of which go printed nothing, as it does where its build
// cache has the package and no longer what the compiler said of it: the package is compiled
// again, and what is read of it is what would have been. Silence is no answer.
func TestSilentCache(t *testing.T) {
	t.Parallel()
	dir := filepath.Join("testdata", "elems")
	c, err := compile(here(""), dir)
	if err != nil {
		t.Fatal(err)
	}
	want, err := c.read(nil, dir)
	if err != nil {
		t.Fatal(err)
	}
	clear(c.said)
	p, err := c.read(nil, dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(p.heapAt) == 0 || !maps.Equal(p.heapAt, want.heapAt) || !maps.Equal(p.movedAt, want.movedAt) || !maps.Equal(p.stackAt, want.stackAt) {
		t.Errorf("asked again the compiler puts on the heap %v, %v and not %v; want %v, %v and %v", p.heapAt, p.movedAt, p.stackAt, want.heapAt, want.movedAt, want.stackAt)
	}
	c.again = func(string) ([]string, error) { return nil, nil }
	if _, err := c.read(nil, dir); err == nil {
		t.Error("a package nothing is said of was read")
	}
}
