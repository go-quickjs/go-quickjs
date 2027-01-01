//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"runtime"
	"strings"
	"testing"

	"github.com/go-quickjs/go-quickjs/internal/heap"
)

// A string's replace by a template without a $, both ASCII, is made in one
// pass (regexpreplace.go) for native code's calls of replace too: run,
// compiled, replaces in its loop, with the collector idle and while it
// marks, and each answer is the interpreter's and Node's
// (replaceFlatTestWant).
func TestJITRegExpReplaceFlat(t *testing.T) {
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	setup := replaceFlatTestSrc[:strings.LastIndex(replaceFlatTestSrc, "table() +")]
	want := strings.Fields(replaceFlatTestWant)
	for _, marking := range []bool{false, true} {
		runtime.GC()
		release := holdCollectorNow(t)
		if marking {
			jitMarkingForTest(t)
		}
		r := jitAgreesForTest(t, setup, "run(500)", "others()", "run(2000)", "run(2000)", "table()")
		jitNativeForTest(t, r, "run")
		for _, c := range []struct{ src, want string }{
			{"run(500)", want[len(want)-2]}, {"run(2000)", want[len(want)-1]}, {"table()", want[0] + " " + want[1]},
			{"others()", strings.Join(want[2:len(want)-2], " ")},
		} {
			v, err := r.Run(compileForTest(t, "''+"+c.src))
			if err != nil {
				t.Fatal(err)
			}
			if got := r.strGo(v.String()); got != c.want {
				t.Errorf("marking %v: %s = %s, want Node's %s", marking, c.src, got, c.want)
			}
		}
		release()
	}
}

// The native routines prepare the subject before matching. A global
// literal can search its bytes without caching a second copy in UTF-16.
func TestJITRegExpWideLiteral(t *testing.T) {
	t.Parallel()
	const src = `
function replace(s, re, n) {
	var sum = 0;
	for (var i = 0; i < n; i++) sum += s.replace(re, "X").length;
	return sum;
}
function match(s, re, n) {
	var sum = 0;
	for (var i = 0; i < n; i++) sum += s.match(re).length;
	return sum;
}`
	regBothMarkingParallel(t, func(t *testing.T) {
		r := regNativeRuntimes(t, src)[0]
		r.SetJITReport(true)
		for _, name := range []string{"match", "replace"} {
			f, err := r.GetProp(Obj(r.Global()), r.Intern(name))
			if err != nil {
				t.Fatal(err)
			}
			for _, lit := range []string{"東京", "ab"} {
				re, err := r.newRegExp(lit, "g")
				if err != nil {
					t.Fatal(err)
				}
				run := func(s String, count, n int) {
					t.Helper()
					want := count * n
					if name == "replace" {
						want *= 3
					}
					v, err := r.Call(f, Undefined, []Value{Str(s), re, Int(n)})
					if err != nil || !v.IsNumber() || v.Number() != float64(want) {
						t.Fatalf("%s /%s/g: got %v, %v, want %d", name, lit, v, err, want)
					}
				}
				run(r.newString("😀"+lit), 1, 2000)
				jitNativeForTest(t, r, name)
				s := r.newString(strings.Repeat("😀"+lit, 10000))
				run(s, 10000, 2)
				if r.heap.CachedUnits16View(heap.Ref(s)) != nil {
					t.Fatalf("%s /%s/g cached the subject's UTF-16 units", name, lit)
				}
			}
		}
	})
}

// wideFormsSrc's forms replaces in subjects not all ASCII that lie in memory
// each way a string can: flat, a rope, a slice, a rope of a slice and a rope,
// a rope that is its own replacement, an ASCII one with a replacement that is
// not, and the text of ext; replacer's functions make a rope flat while the
// replace of another is under way.
const wideFormsSrc = `
var part = "東京=100、大阪=200、京都=300、奈良=400、";
var ext = "Größe=12、Straße=345、" + part + part;
var long = "前書き" + part + part + part + part + "後書き";
var re = /([\u0100-\uffffa-zA-Zß-ü]+)=(\d+)/g, one = /(?<city>大.)=(?<n>\d)/;
function forms(i, n) {
  var rope = part + "名古屋=" + (n + i) + "、" + part;
  switch (i % 7) {
  case 0: return part.replace(re, "【$1→$2】");
  case 1: return rope.replace(re, "<$2:$1>");
  case 2: return long.slice(3, long.length - 3 - i % 2).replace(re, "$2" + (n % 3) + "、→");
  case 3: return (long.slice(2, 80) + rope).replace(re, "$1");
  case 4: return rope.replace(one, rope);
  case 5: return ("Tokyo=1, Osaka=2, " + i + "x=3").replace(re, "「$1」" + part + "$$$2");
  case 6: return ext.replace(one, "$<n>/$<city>($&)[$\x60][$']");
  }
}
function replacer(i) {
  var rope = part + i + "=5、" + part, other = rope + "尾=" + i;
  return rope.replace(re, function (m, a, b) { return (other + a).slice(-3) + b.length }) + other.replace(re, "$2$1");
}
function run(n) {
  var h = 0, s = "";
  for (var i = 0; i < n; i++) { s = forms(i, n); for (var k = 0; k < s.length; k += 7) h = (h * 31 + s.charCodeAt(k)) | 0; h = (h + s.length) | 0 }
  return h + "|" + s;
}
function each() { var r = []; for (var i = 0; i < 7; i++) r.push(forms(i, 7)); return r.join("\n") + "\n" + replacer(1) }
`

// The native replace finds the bytes of a subject not all ASCII once for the
// slices of it that a replacement takes: each answer is the interpreter's and
// Node's, however the subject lies in memory -- outside the heap too, ext
// given such a string -- with the collector idle and while it marks.
func TestJITRegExpReplaceWideForms(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	regBothMarkingParallel(t, func(t *testing.T) {
		r := jitAgreesForTest(t, wideFormsSrc, "run(700)", "each()", "run(700)", "run(700)", "each()")
		jitNativeForTest(t, r, "forms")
		check := func(where string) {
			t.Helper()
			for _, c := range []struct{ src, want string }{{"run(700)", wideFormsRun}, {"each()", wideFormsEach}} {
				v, err := r.Run(compileForTest(t, "''+"+c.src))
				if err != nil {
					t.Fatal(err)
				}
				if got := r.strGo(v.String()); got != c.want {
					t.Errorf("%s: %s = %s\nwant Node's %s", where, c.src, got, c.want)
				}
			}
		}
		check("in the heap")
		g, k := Obj(r.Global()), r.Intern("ext")
		v, err := r.GetProp(g, k)
		if err != nil {
			t.Fatal(err)
		}
		text := strings.Clone(r.strGo(v.String()))
		ref, err := r.heap.AllocExternString(text, uint32(r.strLen(v.String())))
		if err != nil {
			t.Fatal(err)
		}
		if err := r.SetProp(g, k, Str(String(ref))); err != nil {
			t.Fatal(err)
		}
		check("outside the heap")
	})
}

const wideFormsRun = `1493404575|Größe=12、Straße=345、東京=100、2/大阪(大阪=2)[Größe=12、Straße=345、東京=100、][00、京都=300、奈良=400、東京=100、大阪=200、京都=300、奈良=400、]00、京都=300、奈良=400、東京=100、大阪=200、京都=300、奈良=400、`

const wideFormsEach = `【東京→100】【、大阪→200】【、京都→300】【、奈良→400】、
<100:東京><200:、大阪><300:、京都><400:、奈良><8:、名古屋><100:、東京><200:、大阪><300:、京都><400:、奈良>、
1001、→2001、→3001、→4001、→1001、→2001、→3001、→4001、→1001、→2001、→3001、→4001、→1001、→2001、→3001、→4001、→、
き東京、大阪、京都、奈良、東京、大阪、京都、奈良、東京、大阪、京都、東京、大阪、京都、奈良、名古屋、東京、大阪、京都、奈良、
東京=100、東京=100、大阪=200、京都=300、奈良=400、名古屋=11、東京=100、大阪=200、京都=300、奈良=400、00、京都=300、奈良=400、名古屋=11、東京=100、大阪=200、京都=300、奈良=400、
「Tokyo」東京=100、大阪=200、京都=300、奈良=400、$1, 「Osaka」東京=100、大阪=200、京都=300、奈良=400、$2, 5「x」東京=100、大阪=200、京都=300、奈良=400、$3
Größe=12、Straße=345、東京=100、2/大阪(大阪=2)[Größe=12、Straße=345、東京=100、][00、京都=300、奈良=400、東京=100、大阪=200、京都=300、奈良=400、]00、京都=300、奈良=400、東京=100、大阪=200、京都=300、奈良=400、
1東京3、大阪3、京都3、奈良3、1=5、東京3、大阪3、京都3、奈良3、100東京200、大阪300、京都400、奈良、1=5100、東京200、大阪300、京都400、奈良1、尾`
