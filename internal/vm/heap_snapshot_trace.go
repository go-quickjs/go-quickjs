package vm

import "github.com/go-quickjs/go-quickjs/internal/heap"

// hsTrace is a snapshot's tree of the stacks that made its objects, as V8's
// allocation tracker has it.
type hsTrace struct {
	_           [0]func()
	frames      []HeapFrame
	tree        *HeapTree
	count, size []float64         // by a node of the tree
	infos       []int             // the functions: a frame of each, -1 for the root's
	info        []int             // by a node of the tree, its function
	of          map[uint32]uint32 // by a node of the graph, the one of the tree, from 1
}

func (g *heapGraph) newTrace(s *HeapSampler) *hsTrace {
	p := s.Profile(false)
	t := &hsTrace{frames: p.Frames, tree: p.Tree(), of: make(map[uint32]uint32)}
	t.count, t.size = make([]float64, len(t.tree.Nodes)), make([]float64, len(t.tree.Nodes))
	type function struct {
		name, script string
		debug        *DebugScript
		line, column int32
	}
	functions := make(map[function]int)
	for _, n := range t.tree.Nodes {
		var fn function
		if n.Frame >= 0 {
			f := &p.Frames[n.Frame]
			fn = function{f.Name, f.Script, f.Debug, f.StartLine, f.StartColumn}
		}
		at, ok := functions[fn]
		if !ok || n.Frame < 0 {
			at = len(t.infos)
			t.infos = append(t.infos, n.Frame)
			if n.Frame >= 0 {
				functions[fn] = at
			}
		}
		t.info = append(t.info, at)
	}
	byTag := make(map[uint32]int)
	for i := range p.Stacks {
		at := t.tree.Of[i]
		byTag[p.Stacks[i].tag] = at
		t.count[at] += p.Stacks[i].AllocObjects
		t.size[at] += p.Stacks[i].AllocBytes
	}
	s.p.Objects(func(ref heap.Ref, tag uint32) {
		if n := g.nodeOf(ref); n != 0 {
			t.of[n] = uint32(byTag[tag]) + 1
		}
	})
	return t
}

// functions is how many functions the text lists.
func (t *hsTrace) functions() int {
	if t == nil {
		return 0
	}
	return len(t.infos)
}

func (t *hsTrace) writeJSON(g *heapGraph, w *hsWriter) {
	w.text("\"trace_function_infos\":[")
	if t != nil {
		w.numbers(true, 0, uint64(g.str("(root)")), uint64(g.str("")), 0, 0, 0)
		for i, frame := range t.infos[1:] {
			f := &t.frames[frame]
			script := uint64(0)
			if f.Debug != nil {
				script = uint64(f.Debug.ID)
			}
			w.numbers(false, uint64(i+1), uint64(g.str(f.Name)), uint64(g.str(f.Script)), script,
				uint64(f.StartLine), uint64(f.StartColumn))
		}
	}
	w.text("],\n\"trace_tree\":[")
	if t != nil {
		t.writeNode(w, 0)
	}
	w.text("],\n")
}

func (t *hsTrace) writeNode(w *hsWriter, at int) {
	w.numbers(true, uint64(at+1), uint64(t.info[at]), uint64(t.count[at]+0.5), uint64(t.size[at]+0.5))
	w.text(",[")
	for i, c := range t.tree.Nodes[at].Children {
		if i != 0 {
			w.text(",")
		}
		t.writeNode(w, c)
	}
	w.text("]")
}
