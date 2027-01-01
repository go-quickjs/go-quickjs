package v8bench

import (
	"fmt"
	"strings"
	"testing"

	quickjs "github.com/go-quickjs/go-quickjs"
)

// scripts is a Runtime of a runtime of the public package's.
type scripts struct{ rt *quickjs.Runtime }

func (s scripts) Run(name, src string) error {
	_, err := s.rt.EvalFile(name, src)
	return err
}

func (s scripts) EvalString(src string) (string, error) {
	v, err := s.rt.Eval(src)
	if err != nil {
		return "", err
	}
	return v.String(), nil
}

// The driver of the micro mode runs its tests in an async function, whose error no call
// gives: a test that throws, after others or after it has waited, and one whose promise
// nobody settles, fail the run all the same.
func TestMicroTestThatFails(t *testing.T) {
	t.Parallel()
	for _, c := range []struct{ name, body, want string }{
		{"ends", "return n", ""},
		{"ends later", "return Promise.resolve(n)", ""},
		{"throws", "throw new TypeError('no')", "a test threw TypeError: no"},
		{"throws later", "return Promise.reject(new RangeError('late'))", "a test threw RangeError: late"},
		{"throws undefined", "throw undefined", "a test threw undefined"},
		{"never ends", "return new Promise(() => {})", "a test's promise was never settled"},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			rt := quickjs.New()
			defer rt.Close()
			s := scripts{rt}
			src := `var printed = "", console = { log(s) { printed += s + "\n" } };
function pad(s) { return s + " " } function pad_left(s) { return s + " " } function get_clock() { return 0 }
function before(n) { return n } function tested(n) { ` + c.body + ` }` +
				fmt.Sprintf(microLoop, `[["before", 1], ["tested", 2]]`, "[]", 1)
			if err := s.Run("driver.js", src); err != nil {
				t.Fatal(err)
			}
			got := ""
			if err := microEnded(s); err != nil {
				got = err.Error()
			}
			if got != c.want {
				t.Errorf("the run failed with %q, want %q", got, c.want)
			}
			if printed, err := s.EvalString("printed"); err != nil || !strings.Contains(printed, "before") || strings.Contains(printed, "tested") != (c.want == "") {
				t.Errorf("it printed %q, %v", printed, err)
			}
		})
	}
}

// A name of -suite that is nothing's fails the run, and so does a -want nothing asks.
func TestNamesOfNothing(t *testing.T) {
	t.Parallel()
	for only, want := range map[string]string{
		"":                       "",
		"empty_loop":             "",
		"empty_":                 "",
		"empty_loop$,bigint":     "",
		"empty_loo$":             `-suite: no test "empty_loo$"`,
		"empty_loop,emtpy_loop,": `-suite: no test "emtpy_loop"`,
	} {
		got := ""
		if err := checkMicroNames(only); err != nil {
			got = err.Error()
		}
		if got != want {
			t.Errorf("-mode micro -suite %q: %q, want %q", only, got, want)
		}
	}
	ran := map[string]bool{"acorn": true, "babel": true}
	if err := checkNames("acorn,babel", ran); err != nil {
		t.Error(err)
	}
	if err := checkNames("acorn,bable", ran); err == nil || err.Error() != `-suite: no benchmark "bable"` {
		t.Errorf("a tool there is none of: %v", err)
	}

	if err := checkHashing(suiteNamed("v8"), "fixed", 5, false); err != nil {
		t.Errorf("with no -want: %v", err)
	}
	for _, c := range []struct {
		suite, mode string
		n           int
		ok          bool
	}{{"webtooling", "fixed", 1, true}, {"webtooling", "fixed", 0, false}, {"webtooling", "score", 1, false}, {"octane", "fixed", 1, false}, {"v8", "micro", 1, false}} {
		if err := checkHashing(suiteNamed(c.suite), c.mode, c.n, true); (err == nil) != c.ok {
			t.Errorf("-want with -bench %s -mode %s -n %d: %v", c.suite, c.mode, c.n, err)
		}
	}
}
