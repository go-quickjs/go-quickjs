package quickjs_test

import (
	"strings"
	"testing"

	"github.com/go-quickjs/go-quickjs"
)

type shoutedKey string

func (k shoutedKey) String() string { return strings.ToUpper(string(k)) }

type namedKey string

// A map's keys are what fmt.Sprint writes of them, whatever makes that of each type.
func TestEncodeMapKeys(t *testing.T) {
	t.Parallel()
	rt := quickjs.New()
	defer rt.Close()
	for _, c := range []struct {
		m    any
		want string
	}{
		{map[string]int{"a": 1, "": 2}, `{"":2,"a":1}`},
		{map[namedKey]int{"a": 1}, `{"a":1}`},
		{map[shoutedKey]int{"a": 1}, `{"A":1}`},
		{map[int]string{7: "x"}, `{"7":"x"}`},
		{map[any]int{"a": 1, 2.5: 2, true: 3}, `{"2.5":2,"a":1,"true":3}`},
		{map[string]map[string]bool{"a": {"b": true}}, `{"a":{"b":true}}`},
	} {
		if err := rt.Set("m", c.m); err != nil {
			t.Fatal(err)
		}
		got := mustEval(t, rt, `JSON.stringify(m, (k, v) => typeof v === "object" ? Object.fromEntries(Object.entries(v).sort()) : v)`)
		if got.String() != c.want {
			t.Errorf("%T is %s, want %s", c.m, got, c.want)
		}
	}
}
