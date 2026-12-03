//go:build (arm64 && !quickjs_blgen_amd64) || quickjs_blgen_arm64

package baseline

import (
	"bytes"
	"math/rand"
	"testing"
)

// stampLayout is a layout of plausible offsets for the stamps' tests,
// whose code is compared and never run.
var stampLayout = &Layout{
	CacheSize: 48, CacheOwnShape: 8, CacheIdx: 16, ObjValp: 24, ObjShape: 8, CtxObjBits: 40,
}

// stampCase is a stamped sequence and its operands' bounds, of its forms.
type stampCase struct {
	name  string
	slot  *stampSlot
	seg   func(*Compiler, []int64, []Label)
	max   []int64
	nlabs int
}

func stampCases(l *Layout) []stampCase {
	return []stampCase{
		{"getPropOwn", &getPropStamp, (*Compiler).segGetPropOwn, []int64{2046, 2046, int64(4095 / int(l.CacheSize))}, 5},
	}
}

// TestStampsAsEmitted holds each stamp, copied with operands of its forms,
// to the code its sequence emits with them: the same words, branches and
// labels, the code finished with its labels bound after it.
func TestStampsAsEmitted(t *testing.T) {
	r := rand.New(rand.NewSource(1))
	for _, sc := range stampCases(stampLayout) {
		emit := func(stamped bool, ops []int64) []byte {
			c := &Compiler{l: stampLayout}
			c.a.Unpooled = true
			labels := make([]Label, sc.nlabs)
			for i := range labels {
				labels[i] = c.a.NewLabel()
			}
			// A label bound before the sequence, branched back to.
			if len(labels) > 0 {
				c.a.Bind(labels[0])
				c.a.Word(0xD503201F)
			}
			if stamped {
				s := c.stampOf(sc.slot, sc.seg, len(ops), len(labels))
				if s == nil {
					t.Fatalf("%s: no stamp", sc.name)
				}
				c.a.Stamp(s, ops, labels)
			} else {
				sc.seg(c, ops, labels)
			}
			for _, l := range labels {
				if c.a.Offset(l) < 0 {
					c.a.Bind(l)
					c.a.Word(0xD503201F)
				}
			}
			b, err := c.a.Finish()
			if err != nil {
				t.Fatalf("%s: %v", sc.name, err)
			}
			return b
		}
		for i := range 2000 {
			ops := make([]int64, len(sc.max))
			for j, m := range sc.max {
				switch i {
				case 0:
				case 1:
					ops[j] = m
				default:
					ops[j] = r.Int63n(m + 1)
				}
			}
			want, got := emit(false, ops), emit(true, ops)
			if !bytes.Equal(got, want) {
				t.Fatalf("%s %v: the stamp's code\n%x\nthe sequence's\n%x", sc.name, ops, got, want)
			}
		}
	}
}
