package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// The events written are the tests' begins and ends and, of those skipped,
// what they said last: none of a package's own, nor another output.
func TestEventsWritten(t *testing.T) {
	t.Parallel()
	const in = `{"Action":"start","Package":"p"}
{"Action":"run","Package":"p","Test":"TestA"}
{"Action":"output","Package":"p","Test":"TestA","Output":"=== RUN   TestA\\n"}
{"Action":"output","Package":"p","Test":"TestA","Output":"    a_test.go:3: a log\\n"}
{"Action":"run","Package":"p","Test":"TestB"}
{"Action":"output","Package":"p","Test":"TestB","Output":"    b_test.go:4: first\\n"}
{"Action":"output","Package":"p","Test":"TestB","Output":"    b_test.go:5: no such CPU\\n"}
{"Action":"output","Package":"p","Test":"TestB","Output":"--- SKIP: TestB (0.00s)\\n"}
{"Action":"pass","Package":"p","Test":"TestA","Elapsed":1}
{"Action":"skip","Package":"p","Test":"TestB","Elapsed":0}
{"Action":"run","Package":"p","Test":"TestC"}
not an event
{"Action":"output","Package":"p","Output":"PASS\\n"}
{"Action":"pass","Package":"p","Elapsed":1}
`
	lines := strings.Split(in, "\n")
	want := strings.Join([]string{lines[1], lines[4], lines[8], lines[6], lines[9], lines[10], ""}, "\n")
	dir := filepath.Join(t.TempDir(), "events")
	r := report{title: "the VM's tests, plain (x/y)", events: dir}
	for range 2 {
		if _, err := r.relay(strings.NewReader(in), new(strings.Builder)); err != nil {
			t.Fatal(err)
		}
	}
	files, err := filepath.Glob(filepath.Join(dir, "the-VM-s-tests-plain-x-y.*.json"))
	if err != nil || len(files) != 2 {
		t.Fatalf("files %q, %v; want one a run", files, err)
	}
	for _, f := range files {
		got, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		if string(got) != want {
			t.Errorf("%s:\n%s\nwant\n%s", f, got, want)
		}
	}
	// None asked for: none written, and the rest goes on.
	if results, err := (report{}).relay(strings.NewReader(in), new(strings.Builder)); err != nil || len(results) != 2 {
		t.Errorf("without a directory: %v, %v", results, err)
	}
}
