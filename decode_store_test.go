package quickjs_test

import (
	"fmt"
	"reflect"
	"regexp"
	"strings"
	"testing"

	"github.com/go-quickjs/go-quickjs"
	"github.com/go-quickjs/go-quickjs/internal/apitest"
	"github.com/go-quickjs/go-quickjs/internal/heap"
)

// What converting one element of a list runs may take the list's storage from under
// Decode. Each script changes the list as its first element is converted, and has the
// collector run with what died overwritten. The length is what it was as the list's
// turn came, each element is what the list has there when its own comes, and one that
// is gone by then keeps the zero value.
//
// The list is old as Decode begins, and its elements are made by the change, so that they
// are young, whose collection knows of an old storage only by what was stored in it. A
// long list's storage is looked at in parts.
func TestDecodeOfAListThatItsScriptChanges(t *testing.T) {
	t.Parallel()
	changes := []struct{ name, change, want string }{
		{"emptied", `l.length = 0`, "[1 _ _ _]"},
		{"emptied and filled", `l.length = 0; for (let i = 0; i < 100; i++) l.push(made(50 + i))`, "[1 51 52 53]"},
		{"grown", `for (let i = 0; i < 1000; i++) l.push(made(50 + i))`, "[1 2 3 4]"},
		{"grown and written", `for (let i = 0; i < 1000; i++) l.push(made(9)); for (let i = 1; i < 4; i++) l[i] = made(70 + i)`, "[1 71 72 73]"},
		{"written in place", `l[2] = made(8)`, "[1 2 8 4]"},
		{"shortened", `l.length = 3; l[1] = made(7)`, "[1 7 3 _]"},
		{"shifted", `l.shift(); l.shift()`, "[1 4 _ _]"},
		{"spliced", `l.splice(1, 2)`, "[1 4 _ _]"},
		{"made sparse", `l.length = 0; l[1e6] = made(5); l[1] = made(6)`, "[1 6 _ _]"},
		{"given a getter", `Object.defineProperty(l, 1, { get: () => made(6) })`, "[1 _ 3 4]"},
		{"written, grown and emptied", `l[2] = made(8); for (let i = 0; i < 1000; i++) l.push(made(9)); l.length = 0`, "[1 _ _ _]"},
		{"written, grown and written", `l[2] = made(8); l[3] = made(9); for (let i = 0; i < 1000; i++) l.push(0); l[2] = made(10)`, "[1 2 10 9]"},
		{"long, written, grown and emptied", `l[2] = made(8); for (let i = 0; i < 9000; i++) l.push(0); l.length = 0`, "[1 _ _ _]"},
		{"long, written, grown and written", `l[2] = made(8); l[3] = made(9); for (let i = 0; i < 9000; i++) l.push(0); l[2] = made(10)`, "[1 2 10 9]"},
	}
	// The first element, which changes the list, and another of n; what is given where
	// there is none, and what for n.
	kinds := []struct {
		name, first, made, zero, given string
		decode                         func(v quickjs.Value) (any, error)
	}{
		{"[]int", `{ valueOf() { change(); return 1 } }`, `({ valueOf: () => n })`, "0", "$0",
			func(v quickjs.Value) (any, error) { var l []int; err := v.Decode(&l); return l, err }},
		{"[]string", `{ toString() { change(); return "1" } }`, `({ toString: () => String(n) })`, "", "$0",
			func(v quickjs.Value) (any, error) { var l []string; err := v.Decode(&l); return l, err }},
		{"[]string of strings", `{ toString() { change(); return "string number 1" } }`, `"string number " + n`, "", "string number $0",
			func(v quickjs.Value) (any, error) { var l []string; err := v.Decode(&l); return l, err }},
		{"any", `{ get n() { change(); return 1 } }`, `({ n })`, "<nil>", "map[n:$0]",
			func(v quickjs.Value) (any, error) { var l any; err := v.Decode(&l); return l, err }},
		{"a field", `{ get n() { change(); return 1 } }`, `({ n })`, "{0}", "{$0}",
			func(v quickjs.Value) (any, error) {
				var s struct {
					In []struct {
						N int `json:"n"`
					}
				}
				err := v.Decode(&s)
				return s.In, err
			}},
	}
	number := regexp.MustCompile(`\d+`)
	for _, k := range kinds {
		for _, c := range changes {
			for _, major := range []bool{true, false} {
				t.Run(fmt.Sprintf("%s/%s/major=%v", k.name, c.name, major), func(t *testing.T) {
					t.Parallel()
					rt := quickjs.New()
					defer rt.Close()
					h := apitest.Heap(rt)
					h.SetChecks(heap.Checks{Poison: true})
					if err := rt.Set("collect", func() {
						if major {
							h.CollectMajor()
						} else {
							h.CollectMinor()
						}
					}); err != nil {
						t.Fatal(err)
					}
					mustEval(t, rt, `var l; function made(n) { return `+k.made+` }
						function churn() { let a; for (let i = 0; i < 200; i++) a = [{ i }, "s" + i, [i, i, i, i]]; return a.length }
						function change() { `+c.change+`; for (let i = 0; i < 3; i++) { churn(); collect() } churn() }`)
					v := mustEval(t, rt, `l = [`+k.first+`, made(2), made(3), made(4)]`)
					if strings.HasPrefix(c.name, "long") {
						mustEval(t, rt, `for (let i = 0; i < 9000; i++) l.push(made(3))`)
					}
					if k.name == "a field" {
						v = mustEval(t, rt, `({ get In() { return l } })`)
					}
					h.CollectMajor()
					was := h.MemoryStats()
					got, err := k.decode(v)
					if err != nil {
						t.Fatal(err)
					}
					is := h.MemoryStats()
					if majors, minors := is.MajorGCs-was.MajorGCs, is.MinorGCs-was.MinorGCs; major && majors < 3 || !major && (minors < 3 || majors != 0) {
						t.Errorf("%d major and %d minor collections, want three of the kind", majors, minors)
					}
					want := strings.ReplaceAll(number.ReplaceAllString(c.want, k.given), "_", k.zero)
					if s := fmt.Sprint(reflect.ValueOf(got).Slice(0, 4)); s != want {
						t.Errorf("gives %s, want %s", s, want)
					}
				})
			}
		}
	}
}
