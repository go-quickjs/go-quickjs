package vm

import "testing"

// TestDeadZoneReads runs testdata/dead_zone.js: a binding read before it is
// made is a ReferenceError, whichever way the binding comes to be and
// whichever way it is read, a closure's and a direct eval's reads among them.
// TestJITDeadZoneReads runs it in the JIT's tiers.
func TestDeadZoneReads(t *testing.T) {
	t.Parallel()
	interpreterAnswers(t, "dead_zone", "deadZones()")
}
