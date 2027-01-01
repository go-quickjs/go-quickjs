package vm

import "testing"

// TestPadStringEnds pads strings of every kind of end with every cut of
// fillers of every kind of end, and checks the result and what it makes with
// half of a surrogate pair at either side against the same units written one by
// one: a string whose flags do not say that an end of it is half of a pair
// joins it with no other half.
func TestPadStringEnds(t *testing.T) {
	t.Parallel()
	r := newTestRuntime(t, Config{})
	defer r.Close()
	v, err := r.Run(compileForTest(t, `
		function plain(s) {
			var u = [];
			for (var i = 0; i < s.length; i++)
				u.push(s.charCodeAt(i));
			return u;
		}
		var strings = ["", "x", "é", "x\ud83d", "\ude00x", "\ude00", "\ud83d", "\ude00x\ud83d"];
		var fillers = [" ", "ab", "é", "é😀", "😀", "\ude00\ud83d", "\ude00ab", "ab\ud83d", "é\ud83d", "\ude00é", "é😀".repeat(20)];
		var bad = [], n = 0;
		for (var s of strings) for (var f of fillers) for (var more = 0; more < 40; more++) for (var start of [true, false]) {
			var got = start ? s.padStart(s.length + more, f) : s.padEnd(s.length + more, f);
			var fill = [], fu = plain(f);
			for (var i = 0; i < more; i++)
				fill.push(fu[i % fu.length]);
			var want = String.fromCharCode.apply(null, start ? fill.concat(plain(s)) : plain(s).concat(fill));
			n++;
			if (got !== want || got + "\ude00" !== want + "\ude00" || "\ud83d" + got !== "\ud83d" + want ||
				got + "\ud83d" !== want + "\ud83d" || "\ude00" + got !== "\ude00" + want)
				bad.push(JSON.stringify([s, f, more, start, got, want]));
		}
		n + ":" + bad.length + " " + bad.slice(0, 3).join(" ");
	`))
	if err != nil {
		t.Fatal(err)
	}
	if got, want := r.strGo(v.String()), "7040:0 "; got != want {
		t.Errorf("got %s, want %s", got, want)
	}
}
