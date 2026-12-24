//go:build quickjs_jit && !android && !ios && ((amd64 && (linux || windows)) || (arm64 && (darwin || linux)))

package engine

import (
	"reflect"
	"runtime"
	"testing"
	"unsafe"

	wjit "github.com/go-quickjs/go-quickjs/wasm/internal/jit"
)

// processAddresses are the process's own variables whose addresses native
// code is made with, by the field that has each, with what the code does
// with it. It writes to none of them: a word every module's code writes is
// one cache line all their threads take from each other.
var processAddresses = map[string]string{
	"Request.WriteBarrier": "read: the Go runtime's flag, which it alone writes, the world stopped",
	"Layout.I31Mark":       "compared, and stored as a reference's pointer: never followed",
}

// TestNativeCodeWritesNoProcessWord compares the requests two modules'
// functions are compiled with, in both tiers: the only addresses of data
// they have in common are processAddresses'. The one word a request names
// for the code to write, TierCounter, is its module's.
func TestNativeCodeWritesNoProcessWord(t *testing.T) {
	t.Parallel()
	const src = `(module (func (export "f") (param i32) (result i32) (local.get 0)))`
	var at [2]map[uint64]string
	var kept []*Code // what the addresses are of: none is used again
	for i := range at {
		at[i] = map[uint64]string{}
		c := budgetCode(t, src, NewJITBudget(1<<20))
		kept = append(kept, c)
		cj, cd := c.jit.Load(), c.get(0)
		counter := uint64(uintptr(unsafe.Pointer(&cj.counters[0])))
		for _, req := range []*wjit.Request{request(c, 0, cd, counter), optRequest(c, cj, 0, cd)} {
			for name, v := range map[string]reflect.Value{"Request": reflect.ValueOf(*req), "Layout": reflect.ValueOf(*req.Layout)} {
				for k := range v.NumField() {
					f := v.Field(k)
					if f.Kind() != reflect.Uint64 && f.Kind() != reflect.Uintptr {
						continue
					}
					// In the range of addresses, and no function's.
					if a := f.Uint(); a >= 1<<22 && a < 1<<47 && runtime.FuncForPC(uintptr(a)) == nil {
						at[i][a] = name + "." + v.Type().Field(k).Name
					}
				}
			}
		}
	}
	seen := map[string]bool{}
	for a, field := range at[0] {
		if at[1][a] == "" {
			continue
		}
		seen[field] = true
		if processAddresses[field] == "" {
			t.Errorf("two modules' code is made with the same address, %s's %#x: if it writes there, all their threads write one cache line; if it does not, list it in processAddresses", field, a)
		}
	}
	for field := range processAddresses {
		if !seen[field] {
			t.Errorf("processAddresses lists %s, which is not the same address in both", field)
		}
	}
	runtime.KeepAlive(kept)
}
