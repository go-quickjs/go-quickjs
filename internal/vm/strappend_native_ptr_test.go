package vm

import "testing"

// TestNativePrefixRopeOfAnothersHead asks isPrefixRope of a rope made alone
// whose left child is the head of a prefix rope's allocation, which it is
// not made with. A String fills its size class, so under checkptr -- which
// CI runs this package's tests of native code with, by their names -- an
// address made just past it is an error.
func TestNativePrefixRopeOfAnothersHead(t *testing.T) {
	t.Parallel()
	own := newPrefixString(NewString("a prefix"), NewString("and the rest"), 64)
	if !isPrefixRope(own) {
		t.Error("a rope made with its head is not a prefix rope")
	}
	others := make([]*String, 100)
	for i := range others {
		others[i] = &String{left: own.left, aux: own.aux, length: own.length, ascii: true}
	}
	for _, other := range others {
		if isPrefixRope(other) {
			t.Fatal("a rope made apart from its head is taken for one made with it")
		}
	}
}
