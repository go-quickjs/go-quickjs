package quickjs

import (
	"compress/gzip"
	"encoding/binary"
	"errors"
	"io"
	"math"
	"time"

	"github.com/go-quickjs/go-quickjs/internal/vm"
)

// WithHeapProfileRate samples what the runtime's scripts allocate, one sample in
// bytes bytes on average, for WriteHeapProfile: Go's own heap profile does not
// see JavaScript's objects, which lie outside of Go's heap. With 512 << 10, the
// rate of Go's profile, a script that does nothing but allocate takes 1% longer; a
// rate of 0 or less, the default, samples nothing.
//
// What the runtime makes for itself as New makes it is not sampled.
func WithHeapProfileRate(bytes int64) Option {
	return func(c *config) { c.heapProfileRate = max(bytes, 0) }
}

// errNoHeapProfile is WriteHeapProfile's without a rate.
var errNoHeapProfile = errors.New("quickjs: the runtime has no heap profile: make it with WithHeapProfileRate")

// WriteHeapProfile writes the runtime's heap profile to w, in the format of
// runtime/pprof's, for go tool pprof: how many objects each function of the
// scripts has allocated and their bytes, since New (alloc_objects, alloc_space),
// and how many of them are in use (inuse_objects, inuse_space, which pprof shows
// first). An object's memory outside of the engine's heap, a buffer's bytes or a
// map's table, counts as an object of its own. The figures are estimates from
// the samples, which come closer the more was allocated.
//
// What is in use is so as of the last collection, as in Go's heap profile: call
// GC before for what is in use now.
//
// In a runtime made without WithHeapProfileRate it returns an error that says so
// and writes nothing; a DevTools client that samples the runtime is no rate. It
// returns ErrClosed once the runtime is closed. Like every Runtime method, it is
// called on the runtime's goroutine.
func (r *Runtime) WriteHeapProfile(w io.Writer) error {
	p, err := r.heapProfile()
	if err != nil {
		return err
	}
	z := gzip.NewWriter(w)
	if _, err := z.Write(encodeHeapProfile(p, time.Now())); err != nil {
		return err
	}
	return z.Close()
}

func (r *Runtime) heapProfile() (p *vm.HeapProfile, err error) {
	if r == nil {
		return nil, ErrClosed
	}
	var g vm.EntryGuard
	ok := r.enterHost(true, &g)
	if !ok {
		return nil, r.closedOrInitErr()
	}
	defer g.ExitTo(&err)
	if r.heapSampler != nil {
		p = r.heapSampler.Profile(false)
	} else {
		err = errNoHeapProfile
	}
	g.Complete()
	return p, err
}

// encodeHeapProfile is p as pprof's profile.proto has it, uncompressed.
func encodeHeapProfile(p *vm.HeapProfile, now time.Time) []byte {
	texts, text := []string{""}, map[string]uint64{"": 0}
	str := func(s string) uint64 {
		at, ok := text[s]
		if !ok {
			at = uint64(len(texts))
			texts, text[s] = append(texts, s), at
		}
		return at
	}
	valueType := func(typ, unit string) []byte {
		return protoUint(protoUint(nil, 1, str(typ)), 2, str(unit))
	}
	var out []byte
	for _, t := range [...][2]string{{"alloc_objects", "count"}, {"alloc_space", "bytes"}, {"inuse_objects", "count"}, {"inuse_space", "bytes"}} {
		out = protoBytes(out, 1, valueType(t[0], t[1]))
	}

	// A location is a frame, with its line; a function is one by its name,
	// script and beginning.
	type function struct {
		name, script uint64
		line         int32
	}
	functions, located := map[function]uint64{}, map[uint32]bool{}
	var locations, functionList []byte
	locate := func(at uint32) uint64 {
		id := uint64(at) + 1
		if located[at] {
			return id
		}
		located[at] = true
		f := &p.Frames[at]
		name := f.Name
		if name == "" {
			name = "(anonymous)"
		} else if name[0] == '<' && name[len(name)-1] == '>' {
			// pprof leaves out what is in such brackets, for C++'s sake.
			name = "(" + name[1:len(name)-1] + ")"
		}
		fn := function{str(name), str(f.Script), f.StartLine}
		fnID, ok := functions[fn]
		if !ok {
			fnID = uint64(len(functions) + 1)
			functions[fn] = fnID
			b := protoUint(protoUint(protoUint(nil, 1, fnID), 2, fn.name), 3, fn.name)
			functionList = protoBytes(functionList, 5, protoUint(protoUint(b, 4, fn.script), 5, uint64(fn.line)))
		}
		line := protoUint(protoUint(protoUint(nil, 1, fnID), 2, uint64(f.Line)), 3, uint64(f.Column))
		locations = protoBytes(locations, 4, protoBytes(protoUint(nil, 1, id), 4, line))
		return id
	}
	for i := range p.Stacks {
		s := &p.Stacks[i]
		values := [...]uint64{round(s.AllocObjects), round(s.AllocBytes), round(s.InuseObjects), round(s.InuseBytes)}
		if values == [4]uint64{} {
			continue
		}
		var ids, sums []byte
		for _, at := range s.Stack {
			ids = binary.AppendUvarint(ids, locate(at))
		}
		for _, n := range values {
			sums = binary.AppendUvarint(sums, n)
		}
		out = protoBytes(out, 2, protoBytes(protoBytes(nil, 1, ids), 2, sums))
	}
	out = append(append(out, locations...), functionList...)
	out = protoUint(out, 9, uint64(now.UnixNano()))
	out = protoBytes(out, 11, valueType("space", "bytes"))
	out = protoUint(out, 12, p.Rate)
	out = protoUint(out, 14, str("inuse_space"))
	for _, s := range texts {
		out = protoBytes(out, 6, []byte(s))
	}
	return out
}

func round(f float64) uint64 { return uint64(math.Round(f)) }

// protoUint appends field n of a message of protocol buffers', a number; a 0 is
// what a field left out has.
func protoUint(b []byte, n, v uint64) []byte {
	if v == 0 {
		return b
	}
	return binary.AppendUvarint(binary.AppendUvarint(b, n<<3), v)
}

// protoBytes appends field n, of bytes: a text, a message or a list of numbers.
func protoBytes(b []byte, n uint64, v []byte) []byte {
	return append(binary.AppendUvarint(binary.AppendUvarint(b, n<<3|2), uint64(len(v))), v...)
}
