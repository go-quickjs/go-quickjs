//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64))

package vm

import (
	"strings"
	"testing"
)

// TestJITCPUVariants runs the micro suite (microSuiteSrc) with the
// optimizing tier compiling each function at its first run, on amd64,
// as code made for a CPU the host need not be: with its hot jumps padded
// off 32-byte boundaries, as on CPUs with Intel's JCC erratum (abi.CPU's
// PadJCC), on any host, so that the padding's layout of every function
// the suite compiles runs where CI's machines are AMD's; and, on a host
// with AVX, without it, the two-operand SSE2 arithmetic that hosts
// without AVX run. Every answer is the interpreter's, both runs of which
// agree, and the code was compiled.
func TestJITCPUVariants(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	src, names := microSuiteSrc(t)
	want, r := microSuiteRun(t, src, Config{})
	r.Close()
	again, r := microSuiteRun(t, src, Config{})
	r.Close()
	wants, agains := strings.Split(want, "\x01"), strings.Split(again, "\x01")
	if len(wants) != len(names) || len(agains) != len(names) {
		t.Fatalf("%d answers for %d tests", len(wants), len(names))
	}
	variants := []struct {
		name string
		set  func(*jitTestConfig)
	}{
		{"padjcc", func(jc *jitTestConfig) { jc.padJCC = switchOn }},
		{"noavx", func(jc *jitTestConfig) { jc.avx = switchOff }},
	}
	for _, v := range variants {
		t.Run(v.name, func(t *testing.T) {
			t.Parallel()
			if v.name == "noavx" && !jitEncoding.AVX {
				t.Skip("the host has no AVX: every compile is made without it")
			}
			jitTestSwitch(t, v.set)
			r := newTestRuntime(t, microSuiteSeeded(Config{JIT: true}))
			defer r.Close()
			r.jitStress = jitStressConfig{threshold: true}
			res, err := r.Run(compileForTest(t, src))
			if err != nil {
				t.Fatal(err)
			}
			if v.name == "padjcc" && !r.jit.enc.PadJCC || v.name == "noavx" && r.jit.enc.AVX {
				t.Fatalf("the runtime's encoding is not the variant's: %+v", r.jit.enc.CPU)
			}
			got := strings.Split(r.strGo(res.String()), "\x01")
			if len(got) != len(names) {
				t.Fatalf("%d answers for %d tests", len(got), len(names))
			}
			for i, name := range names {
				if wants[i] == agains[i] && got[i] != wants[i] {
					t.Errorf("%s: %s, want %s", name, got[i], wants[i])
				}
			}
			if r.JITStats().Compiled == 0 {
				t.Error("nothing compiled")
			}
		})
	}
}
