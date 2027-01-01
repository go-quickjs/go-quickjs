package vm

import (
	"testing"

	"github.com/go-quickjs/go-quickjs/internal/heap"
)

// TestRealmWrittenFromAnotherKeepsYoung has a realm that is old given its
// functions' caller accessors while another realm is current. Every minor
// collection looks into the current realm; the other told the collector
// nothing, and the next one freed the accessors, which the realm gave its
// next function.
func TestRealmWrittenFromAnotherKeepsYoung(t *testing.T) {
	t.Parallel()
	r := newTestRuntime(t, Config{})
	// Each step on a goroutine of its own, whose stack then names nothing.
	apart := func(f func()) {
		done := make(chan struct{})
		go func() { defer close(done); clearStack(); f() }()
		<-done
	}
	var missing []heap.Ref
	r.heap.OnMinorVerify = func(refs []heap.Ref) { missing = refs }
	minor := func() { r.heap.CollectMinor(); r.heap.VerifyMinor() }

	var re *Realm
	apart(func() {
		re = r.NewRealm()
		r.objSetOwnRaw(r.global, r.atoms.intern("other"), Obj(re.global), propDefault)
	})
	apart(minor)
	apart(func() { r.legacyCallerAccessors(re) })
	apart(minor)
	if len(missing) != 0 {
		t.Errorf("a minor collection freed %d objects still held", len(missing))
	}
}
