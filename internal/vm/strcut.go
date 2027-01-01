package vm

import (
	"strings"

	"github.com/go-quickjs/go-quickjs/internal/bytecode"
	"github.com/go-quickjs/go-quickjs/internal/heap"
)

// kept ensures a substring cut from s obeys retention limits under a memory
// limit. On the engine heap, AllocSliceString already copies small slices
// (< 64 B or parent > 4x slice); under a memory meter we also copy slices
// smaller than half their parent.
func (r *Runtime) kept(s, v String) String {
	if r.meter == nil || v == 0 || v == s {
		return v
	}
	return r.keptSlow(v)
}

func (r *Runtime) keptSlow(v String) String {
	if parent, isSlice := r.heap.StringSliceParent(heap.Ref(v)); isSlice {
		_, vb, _ := r.heap.StringMeta(heap.Ref(v))
		_, pb, _ := r.heap.StringMeta(parent)
		if int64(vb)*2 < int64(pb) {
			return r.newString(r.strCopyGo(v))
		}
	}
	return v
}

// ownText clones text when a memory limit is active so it does not pin a
// larger source string.
func (r *Runtime) ownText(text string) string {
	if r.meter != nil {
		return strings.Clone(text)
	}
	return text
}

// parseJSONOf is JSON.parse's parse of s, which is its document under a limit.
// When records is false, s is pinned in a HandleScope and parsed zero-copy
// directly from the non-moving engine heap (every key is copied on atom miss
// via internCopy, and string values are allocated on Runtime.heap).
//
//go:noinline
func parseJSONOf[_ any](r *Runtime, s String, records bool) (Value, *jsonRecord, error) {
	var doc String
	if r.meter != nil {
		doc = s
	}
	if !records {
		sc := r.heap.OpenHandleScope()
		defer r.heap.CloseHandleScope(sc)
		r.heap.PinValue(Str(s).HeapValue())
		var from String
		if doc == 0 && r.strASCII(s) {
			from = s
		}
		return r.parseJSON(r.strFlatView(s), false, doc, from)
	}
	return r.parseJSON(r.strGo(s), true, doc, 0)
}

// ownString is newString of text that may be a slice of something larger.
//
//go:noinline
func ownString[_ any](r *Runtime, text string) String {
	return r.newString(r.ownText(text))
}

// ownGo is s's text, copied from the engine heap.
//
//go:noinline
func ownGo[_ any](r *Runtime, s String) string {
	return r.ownText(r.strGo(s))
}

// jsonKept returns a string value of the JSON document.
func jsonKept[_ any](p *jsonParser, s string) Value {
	return Str(p.rt.newString(s))
}

// ownEvaluator is fn for a runtime with a limit.
func ownEvaluator[_ any](fn Evaluator) Evaluator {
	return func(source string, req EvalRequest) (*bytecode.Function, error) {
		f, err := fn(source, req)
		if err == nil {
			ownCode[struct{}](f)
		}
		return f, err
	}
}

// ownCode copies what f and the functions in it keep of their source.
func ownCode[_ any](f *bytecode.Function) {
	f.Name = strings.Clone(f.Name)
	f.TraceName = strings.Clone(f.TraceName)
	own := func(names []string) {
		for i, n := range names {
			names[i] = strings.Clone(n)
		}
	}
	own(f.Names)
	consts := f.Pool()
	for i := range consts {
		c := &consts[i]
		c.Str = strings.Clone(c.Str)
		c.Flags = strings.Clone(c.Flags)
		if c.Fn != nil {
			ownCode[struct{}](c.Fn)
		}
	}
	for i := range f.Templates {
		own(f.Templates[i].Cooked)
		own(f.Templates[i].Raw)
	}
}
