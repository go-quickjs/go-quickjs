package vm

import (
	"math"
	"testing"
	"unicode/utf16"
	"unsafe"

	"github.com/go-quickjs/go-intl/date"
)

// TestDateObjects pins Date objects made with their date in the same
// allocation: each form of the constructor, a copy that is
// then changed apart from its original, a subclass, a prototype from
// Reflect.construct, coercion, an invalid date, and the function called
// rather than constructed. The answers are Node's, in any time zone.
func TestDateObjects(t *testing.T) {
	t.Parallel()
	const src = `function f() {
  var out = [];
  var a = new Date(0), b = new Date(a), c = new Date("1970-01-02T00:00:00Z"), d = new Date(Date.UTC(2020, 1, 29, 12)), e = new Date(NaN);
  out.push(a.getTime(), b.getTime(), c.getTime(), d.toISOString(), String(e.getTime()), e.toString());
  b.setUTCFullYear(2001); out.push(a.getTime(), b.toISOString(), Object.prototype.toString.call(b), b instanceof Date);
  var g = new Date(2020, 0, 1, 10, 20, 30, 400); out.push(g.getFullYear(), g.getMonth(), g.getHours(), g.getMilliseconds());
  class D extends Date { tag() { return "D" + this.getUTCDate(); } }
  var h = new D(86400000 * 3); out.push(h.tag(), h instanceof D, Object.getPrototypeOf(h) === D.prototype);
  var p = new Date({ valueOf: function () { return 5; } }); out.push(p.getTime(), new Date(8.64e15 + 1).getTime(), new Date(true).getTime());
  var q = Reflect.construct(Date, [7], Object); out.push(Object.getPrototypeOf(q) === Object.prototype, Date.prototype.getTime.call(q));
  out.push(typeof Date(), Object.keys(a).length, JSON.stringify({ a: a }));
  return out.join("|");
}
f()`
	const want = `0|0|86400000|2020-02-29T12:00:00.000Z|NaN|Invalid Date|0|2001-01-01T00:00:00.000Z|[object Date]|true|2020|0|10|400|D4|true|true|5|NaN|1|true|7|string|0|{"a":"1970-01-01T00:00:00.000Z"}`
	fn := compileForTest(t, src)
	r := newTestRuntime(t, Config{})
	v, err := r.Run(fn)
	if err != nil {
		r.Close()
		t.Fatal(err)
	}
	got, err := r.ToString(v)
	if err != nil || r.strGo(got) != want {
		t.Errorf("got %v, %v; want %s", got, err, want)
	}
	r.Close()
}

// toUTCString's text is go-intl's, in a String of its own bytes, and
// Date.parse reads an ASCII string as it reads the same text in UTF-16.
func TestDateTextFromBytes(t *testing.T) {
	t.Parallel()
	r := newTestRuntime(t, Config{})
	defer r.Close()
	for _, ms := range []float64{math.NaN(), -8.64e15, -62167219200001, 0, 1710054000000, 253402300799999, 8.64e15} {
		s := utcDateString[struct{}](r, ms)
		if want := date.UTCString(ms); r.strGo(s) != want || !r.strASCII(s) || r.strLen(s) != len(want) {
			t.Fatalf("toUTCString of %v: %q, want %q", ms, r.strGo(s), want)
		}
		text := date.UTCString(ms)
		got, want := r.parseDate(r.newString(text)), r.dateEnv().Parse(utf16.Encode([]rune(text)))
		if math.Float64bits(got) != math.Float64bits(want) && !(math.IsNaN(got) && math.IsNaN(want)) {
			t.Fatalf("Date.parse(%q): %v from bytes, %v from code units", text, got, want)
		}
	}
}

// TestDateMadeAtOnce: a Date and its state are made in one step, and are what
// the object and then its state came to: the same header, of a prototype of
// any realm or none, the same state, charged the same.
func TestDateMadeAtOnce(t *testing.T) {
	t.Parallel()
	r := newTestRuntime(t, Config{})
	defer r.Close()
	for name, proto := range map[string]Object{"Date's": r.proto.date, "another's": r.proto.object, "none": 0} {
		at, d := r.newDateObject(proto)
		two := r.newObj(proto, ClassDate)
		charge := payloadSize(d)
		r.objSetData(two, &date.Date{})
		if got, _ := r.objData(at).(*date.Date); got != d || d == nil {
			t.Fatalf("%s: the Date's state is %p, its maker says %p", name, got, d)
		}
		if a, b := r.head(at), r.head(two); a.Kind != b.Kind || a.Aux16 != b.Aux16 || a.Aux32 != b.Aux32 || a.Flags != b.Flags {
			t.Errorf("%s: the header is %+v, made in two steps %+v", name, a.Header, b.Header)
		}
		if charge != uint64(unsafe.Sizeof(*d)) || r.objProto(at) != proto {
			t.Errorf("%s: a state of %d bytes is charged %d; the prototype is %d, want %d", name, unsafe.Sizeof(*d), charge, r.objProto(at), proto)
		}
	}
}
