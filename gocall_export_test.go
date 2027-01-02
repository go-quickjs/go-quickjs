package quickjs

import (
	"reflect"

	"github.com/go-quickjs/go-quickjs/internal/vm"
)

// GoFunction is fn for a script, called by reflection if reflected, and otherwise as Set
// has it. It tells whether fn's signature is called without.
func GoFunction(r *Runtime, fn any, reflected bool) (_ Value, listed bool, err error) {
	var g vm.EntryGuard
	if !r.enterHost(true, &g) {
		return Value{}, false, r.closedOrInitErr()
	}
	defer g.ExitTo(&err)
	fv := reflect.ValueOf(fn)
	call := goCallOf(fv)
	listed = call != nil
	if reflected {
		call = nil
	}
	v, err := wrapGoFunc(r.rt, fv, call)
	g.Complete()
	return wrapValue(r.rt, v), listed, err
}
