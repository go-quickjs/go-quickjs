//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"fmt"
	"testing"
)

// A tokenizer's src.slice(i) matched by a sticky pattern (lexSource) in
// native code, whose match asks Go for a subject's missing code units
// (jitRxRefillPrepSubj), shares the source's as the interpreter's does,
// idle and while the collector marks.
func TestJITLexerCutsShareUnits(t *testing.T) {
	t.Parallel()
	for _, marking := range jitMarkingModes() {
		for _, start := range lexStarts {
			t.Run(fmt.Sprintf("marking=%v/from=%d", marking, start), func(t *testing.T) {
				t.Parallel()
				if marking {
					jitMarkingForTest(t)
				}
				lex := func(k int) string { return fmt.Sprintf("lex(source(%d), %d).length", k, start) }
				r := jitAgreesForTestWith(t, jitStressConfig{threshold: true}, lexSource, lex(1), lex(2), lex(3))
				if _, err := r.Run(compileForTest(t, fmt.Sprintf(`var src = source(4), chunks = lex(src, %d)`, start))); err != nil {
					t.Fatal(err)
				}
				native := false
				for _, re := range r.regexpCache {
					native = native || re.HasNativeUTF16()
				}
				cl := r.objFn(r.objGetOwn(r.global, r.atoms.intern("lex")).value().Object()).closure
				if !native || jitFunctionCodeForTest(r, cl) == nil {
					t.Fatalf("the lexer compiled %v, its pattern native for UTF-16 %v", jitFunctionCodeForTest(r, cl) != nil, native)
				}
				lexChunksShareUnits(t, r)
			})
		}
	}
}
