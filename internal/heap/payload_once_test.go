package heap

import "testing"

type countedPayload struct{ minors, majors int }

func (p *countedPayload) TracePayload(v *Visitor) {
	if v.isMajor {
		p.majors++
	} else {
		p.minors++
	}
}

// TestPayloadTracedOnce: a collection goes through the payload of each object that is alive
// once, whichever kind the object is of and however the headers are read.
func TestPayloadTracedOnce(t *testing.T) {
	t.Parallel()
	for _, ahead := range []AheadMode{AheadNever, AheadAlways} {
		h, err := New(Config{Ahead: ahead})
		if err != nil {
			t.Fatal(err)
		}
		defer h.Close()
		var kinds []string
		var payloads []*countedPayload
		var roots []Value
		add := func(kind string, ref Ref, err error) {
			if err != nil {
				t.Fatal(err)
			}
			p := &countedPayload{}
			h.AttachExtern(ref, p, 8)
			kinds, payloads, roots = append(kinds, kind), append(payloads, p), append(roots, ObjectValue(ref))
		}
		h.TraceRoots = func(v *Visitor) {
			for _, r := range roots {
				v.VisitValue(r)
			}
		}
		ref, err := h.AllocExotic(KindExotic, 0, 2, 0)
		add("exotic object", ref, err)
		ref, err = h.AllocExotic(KindObject, 0, 2, ObjFlagHasExt)
		add("object", ref, err)
		ref, err = h.AllocFunction(0, 0, 0)
		add("function", ref, err)
		h.CollectMinor()
		for i, p := range payloads {
			if p.minors != 1 {
				t.Errorf("ahead %v, %s: a minor collection traced the payload %d times", ahead, kinds[i], p.minors)
			}
		}
		h.CollectMajor()
		for i, p := range payloads {
			if p.majors != 1 {
				t.Errorf("ahead %v, %s: a major collection traced the payload %d times", ahead, kinds[i], p.majors)
			}
		}
	}
}
