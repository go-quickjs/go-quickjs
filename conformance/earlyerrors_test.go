package conformance_test

import (
	"bufio"
	"os"
	"strconv"
	"strings"
	"testing"

	"github.com/go-quickjs/go-quickjs/conformance"
	"github.com/go-quickjs/go-quickjs/internal/parser"
)

// walkEarlyError is an early error the compiler's walk reported for one of
// test262's parse-phase negative tests, before the parser reported it
// (testdata/walk_early_errors.tsv): its message and its position.
type walkEarlyError struct {
	line, col int
	msg       string
}

// parserEarlyErrors are the walk's early errors the parser reports now, by
// their messages' starts, and moduleEarlyErrors those of a module's top
// level, by their messages' starts or ends. Each kind moved from the walk to
// the parser joins a list.
var moduleEarlyErrors = []string{
	"duplicate export ",
	"cannot import as ",
	" is not declared in this module",
}

var parserEarlyErrors = []string{
	"a private name cannot be deleted: ",
	"invalid escape sequence in template literal",
	"an object literal may have only one __proto__ property",
	"private name ",
	"unsupported expression *ast.AssignPattern",
}

// test262's early errors are the parser's: the parser alone rejects every
// parse-phase negative test, and one the compiler's walk rejected before
// (testdata/walk_early_errors.tsv, recorded at the walk) with the walk's
// message at the walk's position. So a function whose body is not walked at
// load still has its early errors reported there.
func TestEarlyErrorsAreTheParsers(t *testing.T) {
	t.Parallel()
	suite, err := conformance.Open("")
	if err != nil {
		t.Fatalf("opening the suite: %v", err)
	}
	if suite == nil {
		t.Skip("no test262 checkout found; set TEST262_DIR to run it")
	}
	tests, err := suite.Load([]string{"language", "built-ins", "intl402", "annexB"})
	if err != nil {
		t.Fatal(err)
	}
	walked := readWalkEarlyErrors(t)
	moved := func(msg string, module bool) bool {
		for _, m := range parserEarlyErrors {
			if strings.HasPrefix(msg, m) {
				return true
			}
		}
		for _, m := range moduleEarlyErrors {
			if module && (strings.HasPrefix(msg, m) || strings.HasSuffix(msg, m)) {
				return true
			}
		}
		return false
	}
	checked := 0
	for _, tc := range tests {
		if tc.Meta.Negative == nil || tc.Meta.Negative.Phase != "parse" {
			continue
		}
		key := tc.Path + "\t" + strconv.FormatBool(tc.Strict)
		w, wasWalk := walked[key]
		if wasWalk && !moved(w.msg, tc.Meta.Flags["module"]) {
			continue
		}
		_, err := parser.Parse(tc.Body(), parser.Options{Module: tc.Meta.Flags["module"]})
		checked++
		pe, ok := err.(*parser.Error)
		switch {
		case err == nil:
			t.Errorf("%s: the parser accepts it", tc.Name())
		case !ok:
			t.Errorf("%s: %v", tc.Name(), err)
		case wasWalk && (pe.Msg != w.msg || pe.Line != w.line || pe.Col != w.col):
			t.Errorf("%s: the parser reports %q at %d:%d, the walk reported %q at %d:%d",
				tc.Name(), pe.Msg, pe.Line, pe.Col, w.msg, w.line, w.col)
		}
	}
	t.Logf("%d parse-phase negative variants checked", checked)
}

func readWalkEarlyErrors(t *testing.T) map[string]walkEarlyError {
	t.Helper()
	f, err := os.Open("testdata/walk_early_errors.tsv")
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	out := map[string]walkEarlyError{}
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		fs := strings.SplitN(sc.Text(), "\t", 5)
		if len(fs) != 5 {
			t.Fatalf("bad line %q", sc.Text())
		}
		line, _ := strconv.Atoi(fs[2])
		col, _ := strconv.Atoi(fs[3])
		out[fs[0]+"\t"+fs[1]] = walkEarlyError{line: line, col: col, msg: fs[4]}
	}
	if err := sc.Err(); err != nil {
		t.Fatal(err)
	}
	return out
}
