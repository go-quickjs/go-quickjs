package quickjs_test

import (
	"bytes"
	"compress/gzip"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
	"testing"

	quickjs "github.com/go-quickjs/go-quickjs"
)

// pprofProfile is a profile read back: each sample's values under its stack, the
// innermost function first, as "name file:line:column".
type pprofProfile struct {
	types       []string
	defaultType string
	period      uint64
	periodType  string
	samples     map[string][]uint64 // by the stack's functions and lines
	places      []string            // the stacks with their columns
}

// protoFields calls f with each field of a message.
func protoFields(t *testing.T, b []byte, f func(n, v uint64, sub []byte)) {
	t.Helper()
	next := func() uint64 {
		v, n := binary.Uvarint(b)
		if n <= 0 {
			t.Fatal("the profile is cut")
		}
		b = b[n:]
		return v
	}
	for len(b) != 0 {
		switch key := next(); key & 7 {
		case 0:
			f(key>>3, next(), nil)
		case 2:
			n := next()
			if n > uint64(len(b)) {
				t.Fatal("the profile is cut")
			}
			f(key>>3, 0, b[:n])
			b = b[n:]
		default:
			t.Fatalf("a field of wire type %d", key&7)
		}
	}
}

func readHeapProfile(t *testing.T, z []byte) *pprofProfile {
	t.Helper()
	gz, err := gzip.NewReader(bytes.NewReader(z))
	if err != nil {
		t.Fatal(err)
	}
	raw, err := io.ReadAll(gz)
	if err != nil {
		t.Fatal(err)
	}
	var texts []string
	type sample struct{ at, values []uint64 }
	var samples []sample
	type location struct{ fn, line, column uint64 }
	type function struct{ name, file, start uint64 }
	locations, functions := map[uint64]location{}, map[uint64]function{}
	var types [][2]uint64
	pair := func(b []byte) (p [2]uint64) {
		protoFields(t, b, func(n, v uint64, _ []byte) { p[n-1] = v })
		return p
	}
	list := func(b []byte) (l []uint64) {
		for len(b) != 0 {
			v, n := binary.Uvarint(b)
			l, b = append(l, v), b[n:]
		}
		return l
	}
	p := &pprofProfile{samples: map[string][]uint64{}}
	var defaultType uint64
	var periodType [2]uint64
	protoFields(t, raw, func(n, v uint64, sub []byte) {
		switch n {
		case 1:
			types = append(types, pair(sub))
		case 2:
			var s sample
			protoFields(t, sub, func(n, _ uint64, sub []byte) {
				if n == 1 {
					s.at = list(sub)
				} else {
					s.values = list(sub)
				}
			})
			samples = append(samples, s)
		case 4:
			var id uint64
			var l location
			protoFields(t, sub, func(n, v uint64, sub []byte) {
				if n == 1 {
					id = v
					return
				}
				protoFields(t, sub, func(n, v uint64, _ []byte) {
					*[]*uint64{&l.fn, &l.line, &l.column}[n-1] = v
				})
			})
			locations[id] = l
		case 5:
			var id, system uint64
			var f function
			protoFields(t, sub, func(n, v uint64, _ []byte) {
				*[]*uint64{&id, &f.name, &system, &f.file, &f.start}[n-1] = v
			})
			functions[id] = f
		case 6:
			texts = append(texts, string(sub))
		case 11:
			periodType = pair(sub)
		case 12:
			p.period = v
		case 14:
			defaultType = v
		}
	})
	if len(texts) == 0 || texts[0] != "" {
		t.Fatal("the first string is not empty")
	}
	name := func(v [2]uint64) string { return texts[v[0]] + "/" + texts[v[1]] }
	for _, v := range types {
		p.types = append(p.types, name(v))
	}
	p.defaultType, p.periodType = texts[defaultType], name(periodType)
	seen := map[string]bool{}
	for _, s := range samples {
		var stack, places []string
		for _, at := range s.at {
			l, ok := locations[at]
			f, ok2 := functions[l.fn]
			if !ok || !ok2 {
				t.Fatalf("location %d is none", at)
			}
			stack = append(stack, fmt.Sprintf("%s %s:%d", texts[f.name], texts[f.file], l.line))
			places = append(places, fmt.Sprintf("%s:%d", stack[len(stack)-1], l.column))
		}
		// What is allocated at two places of a line is two stacks, whose locations
		// differ in the column. pprof adds them up by the line, as is done here.
		place := strings.Join(places, " < ")
		if seen[place] || len(s.values) != 4 {
			t.Fatalf("%s is twice in the profile, or with %d values", place, len(s.values))
		}
		seen[place] = true
		p.places = append(p.places, place)
		key := strings.Join(stack, " < ")
		sum := p.samples[key]
		if sum == nil {
			sum = make([]uint64, 4)
			p.samples[key] = sum
		}
		for i, v := range s.values {
			sum[i] += v
		}
	}
	return p
}

func TestWriteHeapProfile(t *testing.T) {
	t.Parallel()
	rt := quickjs.New(quickjs.WithHeapProfileRate(1))
	defer rt.Close()
	if _, err := rt.EvalFile("app.js", `var kept = [];
function make(i) { return { i, j: i }; }

// A blank, so that run has its lines.
function run(n) {
  for (let i = 0; i < n; i++) {
    if (i % 4) make(i);
    else kept.push(make(i));
  }
}
(function () { run(1000); })();
new ArrayBuffer(1 << 20);
`); err != nil {
		t.Fatal(err)
	}
	rt.GC()
	var buf bytes.Buffer
	if err := rt.WriteHeapProfile(&buf); err != nil {
		t.Fatal(err)
	}
	p := readHeapProfile(t, buf.Bytes())
	if want := []string{"alloc_objects/count", "alloc_space/bytes", "inuse_objects/count", "inuse_space/bytes"}; !slices.Equal(p.types, want) {
		t.Errorf("the values are %q", p.types)
	}
	if p.defaultType != "inuse_space" || p.period != 1 || p.periodType != "space/bytes" {
		t.Errorf("shown first is %q, one sample in %d %s", p.defaultType, p.period, p.periodType)
	}
	// At one sample a byte every object is taken and stands for itself.
	stack := "make app.js:2 < run app.js:7 < (anonymous) app.js:11 < (main) app.js:11"
	kept := "make app.js:2 < run app.js:8 < (anonymous) app.js:11 < (main) app.js:11"
	// The array of the first line is found at its own place.
	if array := "(main) app.js:1:12"; !slices.Contains(p.places, array) {
		t.Errorf("%s is not among %q", array, p.places)
	}
	dropped, live := p.samples[stack], p.samples[kept]
	if len(dropped) != 4 || len(live) != 4 {
		t.Fatalf("the stacks are not among %q", slices.Collect(func(yield func(string) bool) {
			for k := range p.samples {
				if !yield(k) {
					return
				}
			}
		}))
	}
	if dropped[0] != 750 || dropped[2] != 0 || dropped[3] != 0 || live[0] != 250 || live[2] != 250 || live[1] != live[3] || dropped[1] != 3*live[1] {
		t.Errorf("made and dropped %d, made and kept %d", dropped, live)
	}
	buffer := uint64(0)
	for k, v := range p.samples {
		if strings.HasSuffix(k, "(main) app.js:12") {
			buffer += v[1]
		}
	}
	if buffer < 1<<20 || buffer > 1<<20+4096 {
		t.Errorf("the buffer's line allocated %d bytes", buffer)
	}
}

// Without a rate there is no profile, which is said, rather than an empty one
// written that a tool would show as such.
func TestWriteHeapProfileNone(t *testing.T) {
	t.Parallel()
	const text = "quickjs: the runtime has no heap profile: make it with WithHeapProfileRate"
	for _, opts := range [][]quickjs.Option{nil, {quickjs.WithHeapProfileRate(0)}, {quickjs.WithHeapProfileRate(-1)}} {
		rt := quickjs.New(opts...)
		var buf bytes.Buffer
		if err := rt.WriteHeapProfile(&buf); err == nil || err.Error() != text || buf.Len() != 0 {
			t.Errorf("%d bytes were written, and the error is %v", buf.Len(), err)
		}
		rt.Close()
		if err := rt.WriteHeapProfile(&buf); !errors.Is(err, quickjs.ErrClosed) || buf.Len() != 0 {
			t.Errorf("closed, %d bytes were written, and the error is %v", buf.Len(), err)
		}
	}
	rt := quickjs.New(quickjs.WithHeapProfileRate(1024))
	rt.Close()
	if err := rt.WriteHeapProfile(io.Discard); !errors.Is(err, quickjs.ErrClosed) {
		t.Errorf("a closed runtime's error is %v", err)
	}
	rt = nil
	if err := rt.WriteHeapProfile(io.Discard); !errors.Is(err, quickjs.ErrClosed) {
		t.Errorf("no runtime's error is %v", err)
	}
}

type failingWriter struct{ err error }

func (w failingWriter) Write([]byte) (int, error) { return 0, w.err }

func TestWriteHeapProfileError(t *testing.T) {
	t.Parallel()
	rt := quickjs.New(quickjs.WithHeapProfileRate(1024))
	defer rt.Close()
	w := failingWriter{errors.New("the disk is full")}
	if err := rt.WriteHeapProfile(w); err != w.err {
		t.Errorf("the error is %v", err)
	}
}

// A profile is taken and written while the runtime is collected on other
// goroutines, whose sweeps tell it which samples are dead.
func TestHeapProfileBesideACollection(t *testing.T) {
	t.Parallel()
	rt := quickjs.New(quickjs.WithHeapProfileRate(1))
	defer rt.Close()
	collectedAllTheWhile(rt)
	for range 200 {
		if _, err := rt.Eval("var kept = []; for (let i = 0; i < 200; i++) kept.push({i, s: 'x'.repeat(i)}); kept.length"); err != nil {
			t.Fatal(err)
		}
		if err := rt.WriteHeapProfile(io.Discard); err != nil {
			t.Fatal(err)
		}
	}
}
