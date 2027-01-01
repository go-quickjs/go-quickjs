package vm

import (
	"errors"
	"fmt"
	"testing"
)

// TestArrayLikeListRoom: the list an array-like is read into, for apply and its
// relatives, is made once with room for as many as the array-like says it has, and
// for no more than 1024 before an element has been read, whatever that is.
func TestArrayLikeListRoom(t *testing.T) {
	t.Parallel()
	r := newTestRuntime(t, Config{})
	room := -1
	look := r.NewFunction("look", 0, func(r *Runtime, _ Value, _ []Value) (Value, error) {
		room = cap(r.held[len(r.held)-1].values)
		return Undefined, nil
	})
	if err := r.DefineProp(r.Global(), r.Intern("look"), look); err != nil {
		t.Fatal(err)
	}
	like := func(n int, zero string) Value {
		t.Helper()
		v, err := r.Run(compileForTest(t, fmt.Sprintf(`(() => {
			const o = { length: %d, get 0() { look(); %s } };
			for (let i = 1; i < %[1]d; i++) o[i] = i;
			return o;
		})()`, n, zero)))
		if err != nil {
			t.Fatal(err)
		}
		return v
	}
	for _, n := range []int{0, 1, 3, 5, 100, 1024, 1025, 3000} {
		room = 0
		list, err := r.argumentList(like(n, "return 0"))
		if err != nil || len(list) != n {
			t.Fatalf("%d elements: read %d, %v", n, len(list), err)
		}
		if want := min(n, 1024); room != want {
			t.Errorf("%d elements: room for %d as the first is read, want %d", n, room, want)
		}
		if n <= 1024 && cap(list) != n {
			t.Errorf("%d elements: a list of capacity %d", n, cap(list))
		}
		for i, v := range list {
			if !v.IsNumber() || v.Number() != float64(i) {
				t.Fatalf("%d elements: the one at %d is %v", n, i, v)
			}
		}
	}

	// A length that is no count of anything: nothing is made for it.
	lying := func(length string) Value {
		t.Helper()
		v, err := r.Run(compileForTest(t, `({ length: `+length+`, get 0() { look(); throw "read" } })`))
		if err != nil {
			t.Fatal(err)
		}
		return v
	}
	for _, length := range []string{"2 ** 31", "2 ** 40", "2 ** 53 - 1", "Infinity"} {
		room = -1
		_, err := r.arrayToSlice(lying(length))
		var thrown *Thrown
		if !errors.As(err, &thrown) || !thrown.Value.IsString() || r.strGo(thrown.Value.String()) != "read" {
			t.Errorf("length %s: %v, want what the first element's getter throws", length, err)
		}
		if room != 1024 {
			t.Errorf("length %s: room for %d as the first is read, want 1024", length, room)
		}
	}
	// And a list of arguments is refused by its length, no element read.
	for length, want := range map[string]string{
		fmt.Sprint(r.stackMax + 1): "RangeError: maximum call stack size exceeded",
		"2 ** 53 - 1":              "RangeError: Invalid array length",
	} {
		room = -1
		if _, err := r.argumentList(lying(length)); err == nil || err.Error() != want {
			t.Errorf("length %s: %v, want %s", length, err, want)
		}
		if room != -1 {
			t.Errorf("length %s: an element was read", length)
		}
	}
}

// TestArrayLikeListMemoryLimit: the list grows past the room it was made with only as
// far as the memory limit lets it.
func TestArrayLikeListMemoryLimit(t *testing.T) {
	t.Parallel()
	r := newTestRuntime(t, Config{MemoryLimit: 8 << 20})
	_, err := r.Run(compileForTest(t, `var read = 0; Reflect.ownKeys(new Proxy({}, { ownKeys: () => ({
		length: 3e6, get 2000() { read = 1 }, get 2000000() { read = 2 } }) }))`))
	if !errors.Is(err, ErrMemoryLimit) {
		t.Errorf("a list of 24 MB under a limit of 8 MB: %v, want ErrMemoryLimit", err)
	}
	if v := r.objGetOwn(r.global, r.atoms.intern("read")).value(); !v.IsNumber() || v.Number() != 1 {
		t.Errorf("stopped once it had read to the getter %v, want the first of two, the second at 16 MB", v.Number())
	}
}
