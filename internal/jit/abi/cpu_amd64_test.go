//go:build amd64

package abi

import "testing"

// TestJCCErratumModels holds detectJCCErratum to Intel's table of the
// cores the JCC erratum affects: a signature of each listed model and
// stepping, and ones the table leaves out -- a later stepping, Cannon
// Lake, Ice Lake, Tiger Lake, Alder Lake, another family.
func TestJCCErratumModels(t *testing.T) {
	t.Parallel()
	sig := func(family, model, stepping uint32) uint32 {
		return (model>>4)<<16 | family<<8 | (model&0xf)<<4 | stepping
	}
	for _, c := range []struct {
		name                    string
		family, model, stepping uint32
		want                    bool
	}{
		{"Skylake S", 6, 0x5E, 3, true},
		{"Skylake U", 6, 0x4E, 3, true},
		{"Skylake server", 6, 0x55, 4, true},
		{"Cascade Lake", 6, 0x55, 7, true},
		{"Cooper Lake", 6, 0x55, 0xB, false},
		{"Kaby Lake U", 6, 0x8E, 9, true},
		{"Comet Lake U42", 6, 0x8E, 0xC, true},
		{"Coffee Lake S", 6, 0x9E, 0xA, true},
		{"Coffee Lake S 8+2", 6, 0x9E, 0xD, true},
		{"Coffee Lake S 8+2, P0 (Core i9-9900K)", 6, 0x9E, 0xC, true},
		{"0x9E stepping E", 6, 0x9E, 0xE, false},
		{"Comet Lake S", 6, 0xA5, 5, true},
		{"Comet Lake U62", 6, 0xA6, 0, true},
		{"Kaby Lake Refresh U", 6, 0xAE, 0xA, true},
		{"Cannon Lake", 6, 0x66, 3, false},
		{"Ice Lake client", 6, 0x7E, 5, false},
		{"Ice Lake server", 6, 0x6A, 6, false},
		{"Tiger Lake", 6, 0x8C, 1, false},
		{"Alder Lake", 6, 0x97, 2, false},
		{"family 15", 0xf, 0x06, 5, false},
	} {
		if got := jccErratum(sig(c.family, c.model, c.stepping)); got != c.want {
			t.Errorf("%s (family %d model %#x stepping %d): %v, want %v", c.name, c.family, c.model, c.stepping, got, c.want)
		}
	}
}
