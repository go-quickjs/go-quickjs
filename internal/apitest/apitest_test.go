package apitest

import (
	"os"
	"path/filepath"
	"slices"
	"testing"
)

// TestFilesOfANewerGo leaves out the files only a newer Go builds, whatever
// their language, reads those of every other platform and tag, and refuses
// one it cannot parse.
func TestFilesOfANewerGo(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	write := func(name, src string) {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(src), 0o666); err != nil {
			t.Fatal(err)
		}
	}
	for name, constraint := range map[string]string{
		"Newer": "go1.9999", "NewerTagged": "sometag && go1.9999", "NewerNot": "!(windows || !go1.9999)",
	} {
		write(name+".go", "//go:build "+constraint+"\n\npackage p\n\nfunc "+name+"[ words of a later language\n")
	}
	want := []string{"Always", "Old", "Older", "Other", "Tagged"}
	for name, constraint := range map[string]string{
		"Old": "go1.21", "Older": "!go1.9999", "Other": "plan9 || go1.9999", "Tagged": "sometag && !linux",
	} {
		write(name+".go", "// Text.\n\n//go:build "+constraint+"\n\npackage p\n\nfunc "+name+"() {}\n")
	}
	write("Always.go", "package p\n\n//go:build go1.9999\nfunc Always() {}\n")
	write("p_test.go", "package p\n\nfunc Tested() {}\n")
	got := Calls(t, dir)
	slices.Sort(got)
	if !slices.Equal(got, want) {
		t.Errorf("got %v; want %v", got, want)
	}
	write("broken.go", "package p\n\nfunc Broken[ words\n")
	if _, err := parseFiles(dir); err == nil {
		t.Error("a file no constraint leaves out does not parse, and nothing said so")
	}
}
