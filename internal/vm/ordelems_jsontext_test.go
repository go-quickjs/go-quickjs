package vm

import (
	"fmt"
	"testing"
)

// JSON.stringify writes a record of one word's keys from the text its
// layout keeps for the last indices it wrote: objects of one layout with
// the same indices, with others, alternating, with a toJSON that deletes
// an index ahead of the walk, with a replacer and with an indent each
// write what Get and the keys' order say.
func TestJSONStringifyRecordText(t *testing.T) {
	t.Parallel()
	const want = `[{"0":1,"2":2,"5":3,"a":4},{"0":5,"2":6,"5":7,"a":8},{"1":9,"40":10,"a":11},{"0":12,"2":13,"5":14,"a":15}]` +
		`|{"0":{"v":1},"2":"x","a":2}` +
		`|{"0":1,"5":3,"a":4}` +
		`|{"0":1,"2":2,"5":3,"a":4}` +
		"|{\n \"0\": 1,\n \"2\": 2,\n \"5\": 3,\n \"a\": 4\n}"
	for _, native := range []bool{false, true} {
		t.Run(fmt.Sprintf("native=%v", native), func(t *testing.T) {
			t.Parallel()
			r := newTestRuntime(t, nativeConfig(native))
			defer r.Close()
			v, err := r.Run(compileForTest(t, `
				function mk(a, b, c, d) { var o = {}; o.a = d; o[0] = a; o[2] = b; o[5] = c; return o }
				function other(a, b, d) { var o = {}; o.a = d; o[1] = a; o[40] = b; return o }
				var list = [mk(1, 2, 3, 4), mk(5, 6, 7, 8), other(9, 10, 11), mk(12, 13, 14, 15)];
				var out = [JSON.stringify(list)];
				var del = {}; del.a = 2; del[0] = {v: 1, toJSON: function () { delete del[5]; return {v: 1} }}; del[2] = "x"; del[5] = 3;
				out.push(JSON.stringify(del));
				out.push(JSON.stringify(mk(1, 2, 3, 4), function (k, v) { return k === "2" ? undefined : v }));
				out.push(JSON.stringify(mk(1, 2, 3, 4)));
				out.push(JSON.stringify(mk(1, 2, 3, 4), null, 1));
				out.join("|")`))
			if err != nil {
				t.Fatal(err)
			}
			if got := r.strGo(v.String()); got != want {
				t.Fatalf("got\n%s\nwant\n%s", got, want)
			}
		})
	}
}
