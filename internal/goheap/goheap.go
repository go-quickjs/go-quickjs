// Package goheap reads what Go's own heap has in it, for the tests that look for a pointer
// where none may be: every object, the ones that died since the last sweep too, the
// program's variables and the frames of all goroutines, as debug.WriteHeapDump writes them.
package goheap

import (
	"bufio"
	"encoding/binary"
	"fmt"
	"io"
	"os"
	"runtime"
	"runtime/debug"
	"slices"
	"sync"
)

// Word is a word that Go's collector takes for a pointer.
type Word struct {
	In     string // "object", "data", "bss" or "frame"
	At     uint64 // the address of the object, segment or frame
	Size   int    // and how long it is
	Off    uint64 // where in it the word is
	Value  uint64
	Func   string // the frame's function
	Bucket uint64 // the object's, where it was sampled (runtime.MemProfileRate)
}

// Dump is a heap's.
type Dump struct {
	Words []Word
	Alloc map[uint64][]string // the stack that allocated a sampled object, by its bucket, where there are Words
}

// room is what a dump is read with, kept for the next: made anew it would be in that one, of
// a test that holds the collector, and each would take longer than the one before.
var room struct {
	sync.Mutex
	in  *bufio.Reader
	buf []byte
}

// Read dumps the heap and returns the words of it that keep holds for. The world stands
// still meanwhile. The dump is written to a file in dir.
func Read(dir string, keep func(value uint64) bool) (d *Dump, err error) {
	f, err := os.CreateTemp(dir, "heap")
	if err != nil {
		return nil, err
	}
	defer os.Remove(f.Name())
	defer f.Close()
	debug.WriteHeapDump(f.Fd())
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		return nil, err
	}
	room.Lock()
	defer room.Unlock()
	if room.in == nil {
		room.in = bufio.NewReaderSize(f, 1<<20)
	}
	room.in.Reset(f)
	r := reader{Reader: room.in, ptr: 4 << (^uintptr(0) >> 63), keep: keep, buf: room.buf}
	defer func() {
		room.in.Reset(nil)
		room.buf = r.buf
		if p := recover(); p != nil {
			d, err = nil, fmt.Errorf("goheap: a dump that is not as %s's is taken to be: %v", runtime.Version(), p)
		}
	}()
	return r.dump(), nil
}

type reader struct {
	*bufio.Reader
	ptr  int
	keep func(uint64) bool
	buf  []byte
	// frame is a frame's memory, which its function's name comes after.
	frame []byte
	d     Dump
}

func (r *reader) int() uint64 {
	v, err := binary.ReadUvarint(r.Reader)
	if err != nil {
		panic(err)
	}
	return v
}

func (r *reader) ints(n int) {
	for range n {
		r.int()
	}
}

// bytes are what they are until the next are read.
func (r *reader) bytes() []byte {
	n := int(r.int())
	r.buf = slices.Grow(r.buf[:0], n)[:n]
	if _, err := io.ReadFull(r.Reader, r.buf); err != nil {
		panic(err)
	}
	return r.buf
}

// skip passes over what bytes would read.
func (r *reader) skip() {
	if _, err := r.Discard(int(r.int())); err != nil {
		panic(err)
	}
}

// fields are where the pointers are in mem.
func (r *reader) fields(w Word, mem []byte) {
	for r.int() != 0 {
		w.Off = r.int()
		if w.Off+uint64(r.ptr) > uint64(len(mem)) {
			continue
		}
		if r.ptr == 8 {
			w.Value = binary.NativeEndian.Uint64(mem[w.Off:])
		} else {
			w.Value = uint64(binary.NativeEndian.Uint32(mem[w.Off:]))
		}
		if r.keep(w.Value) {
			w.Size = len(mem)
			r.d.Words = append(r.d.Words, w)
		}
	}
}

func (r *reader) dump() *Dump {
	if s, err := r.ReadString('\n'); err != nil || s != "go1.7 heap dump\n" {
		panic(fmt.Sprintf("it begins with %q", s))
	}
	r.d.Alloc = map[uint64][]string{}
	for {
		switch tag := r.int(); tag {
		case 0:
			return &r.d
		case 1: // an object
			at := r.int()
			r.fields(Word{In: "object", At: at}, r.bytes())
		case 2: // another root
			r.bytes()
			r.int()
		case 3: // a type
			r.ints(2)
			r.bytes()
			r.int()
		case 4: // a goroutine
			r.ints(8)
			r.bytes()
			r.ints(4)
		case 5: // a frame
			at := r.int()
			r.ints(2)
			r.frame = append(r.frame[:0], r.bytes()...)
			r.ints(3)
			name := string(r.bytes())
			r.fields(Word{In: "frame", At: at, Func: name}, r.frame)
		case 6: // the parameters
			r.ints(4)
			r.bytes()
			r.bytes()
			r.int()
		case 7, 11: // a finalizer
			r.ints(5)
		case 8: // an itab
			r.ints(2)
		case 9: // a thread
			r.ints(3)
		case 10: // the statistics
			r.ints(24 + 256 + 1)
		case 12, 13: // the program's variables
			at := r.int()
			r.fields(Word{In: map[uint64]string{12: "data", 13: "bss"}[tag], At: at}, r.bytes())
		case 14: // a deferred call
			r.ints(7)
		case 15: // a panic
			r.ints(6)
		case 16: // a stack that has allocated
			at := r.int()
			r.int()
			if len(r.d.Words) == 0 { // the objects have all been
				for range r.int() {
					r.skip()
					r.skip()
					r.int()
				}
				r.ints(2)
				continue
			}
			var stack []string
			for range r.int() {
				f := string(r.bytes())
				r.bytes()
				stack = append(stack, fmt.Sprintf("%s:%d", f, r.int()))
			}
			r.ints(2)
			r.d.Alloc[at] = stack
		case 17: // an object it has
			at, b := r.int(), r.int()
			for i := range r.d.Words {
				if w := &r.d.Words[i]; w.In == "object" && at-w.At < uint64(w.Size) && w.Bucket == 0 { // 8 bytes of a large one are Go's
					w.Bucket = b
				}
			}
		default:
			panic(fmt.Sprintf("a record of the kind %d", tag))
		}
	}
}
