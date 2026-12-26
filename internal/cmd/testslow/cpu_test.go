package main

import "testing"

func TestModelIn(t *testing.T) {
	t.Parallel()
	for _, c := range []struct{ info, want string }{
		{"processor\t: 0\nmodel\t\t: 1\nmodel name\t: AMD EPYC 7763 64-Core Processor\n\nprocessor\t: 1\nmodel name\t: other\n", "AMD EPYC 7763 64-Core Processor"},
		{"processor\t: 0\nCPU implementer\t: 0x41\nCPU part\t: 0xd49\n", "implementer 0x41 part 0xd49"},
		{"processor\t: 0\n", ""},
		{"", ""},
	} {
		if got := modelIn(c.info); got != c.want {
			t.Errorf("modelIn(%q) = %q, want %q", c.info, got, c.want)
		}
	}
}
