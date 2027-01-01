//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"fmt"
	"testing"
)

func TestJITAddConversionOnOperands(t *testing.T) {
	// Serial: the write-barrier flag (jitMarkingForTest).
	for _, marking := range jitMarkingModes() {
		t.Run(fmt.Sprintf("marking=%v", marking), func(t *testing.T) {
			if marking {
				jitMarkingForTest(t)
			}
			r := jitRuntimeForTest(t, Config{JIT: true})
			r.SetJITReport(true)
			v, err := r.Run(compileForTest(t, `
				function plus(a,b) { return a+b; }
				let calls = 0, sum = 0;
				const o = { valueOf() {
					calls++;
					if (calls === 20001) throw 17;
					return 2;
				}};
				function drive(n) {
					for (let i=0; i<n; i++) sum += plus(o,i&1);
				}
				for (let i=0; i<64; i++) plus(i,1);
				let thrown;
				try { drive(20002); } catch (e) { thrown = e; }
				[sum,calls,thrown,plus(o,"x"),plus({ valueOf(){return 3n;} },4n)].join("|")
			`))
			if err != nil {
				t.Fatal(err)
			}
			if got := r.strGo(v.String()); got != "50000|20001|17|2x|7" {
				t.Fatalf("coerced additions: %s", got)
			}
			if r.RegNativeStats().GoCallOps["whole add"] == 0 {
				t.Fatal("no native addition called Go")
			}
		})
	}
}
