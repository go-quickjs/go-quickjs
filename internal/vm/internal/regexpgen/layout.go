package regexpgen

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"runtime"
	"sort"
	"strings"

	"github.com/go-quickjs/go-quickjs/internal/vm/internal/layoutcheck"
)

// Layout is what regexpgen/cmd/layout prints from vm.RegExpLayout().
type Layout struct {
	Offsets map[string]uintptr
	Sizes   map[string]uintptr
	Consts  map[string]uint64

	// read is what the emitters read of it, for the check of a build's layout,
	// or nil.
	read *layoutcheck.Reads
}

const layoutHelper = "github.com/go-quickjs/go-quickjs/internal/vm/internal/regexpgen/cmd/layout"

// ReadLayout runs the layout helper with quickjs_nativelayout and tags.
func ReadLayout(tags []string) (*Layout, error) {
	gotool, err := exec.LookPath("go")
	if err != nil {
		return nil, err
	}
	all := append([]string{"quickjs_nativelayout"}, tags...)
	cmd := exec.Command(gotool, "run", "-tags", strings.Join(all, ","), layoutHelper)
	cmd.Env = append(os.Environ(), "GOARCH="+runtime.GOARCH) // this program's, whatever the go command's own is
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		return nil, fmt.Errorf("regexpgen: reading layout (tags %q): %v\n%s", tags, err, stderr.Bytes())
	}
	l := new(Layout)
	if err := json.Unmarshal(out, l); err != nil {
		return nil, fmt.Errorf("regexpgen: decoding layout (tags %q): %v", tags, err)
	}
	return l, nil
}

type reader struct {
	l      *Layout
	failed []string
	seen   map[string]bool
}

func newReader(l *Layout) *reader {
	return &reader{l: l, seen: map[string]bool{}}
}

func (r *reader) miss(kind, name string) {
	k := kind + " " + name
	if !r.seen[k] {
		r.seen[k] = true
		r.failed = append(r.failed, k)
	}
}

func (r *reader) off(name string) int32 {
	v, ok := r.l.Offsets[name]
	if !ok {
		r.miss("offset", name)
		return 0
	}
	r.l.read.Note(name, int64(v), false)
	return int32(v)
}

func (r *reader) size(name string) int32 {
	v, ok := r.l.Sizes[name]
	if !ok {
		r.miss("size", name)
		return 0
	}
	r.l.read.Note(name, int64(v), true)
	return int32(v)
}

func (r *reader) konst(name string) uint64 {
	v, ok := r.l.Consts[name]
	if !ok {
		r.miss("const", name)
		return 0
	}
	return v
}

func (r *reader) err() error {
	if len(r.failed) == 0 {
		return nil
	}
	sort.Strings(r.failed)
	return fmt.Errorf("regexpgen: missing layout entries: %s", strings.Join(r.failed, ", "))
}
