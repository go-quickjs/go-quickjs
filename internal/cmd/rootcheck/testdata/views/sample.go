// Package views has each way a view of a string's text goes to memory that is
// kept, on the lines that end in "want", and beside them what is in order.
package views

import (
	"fmt"
	"slices"
	"strings"
)

type Runtime struct {
	text  string
	last  string
	names map[string]int
	in    chan string
	memo  memo
	call  func(string) int
}

type memo struct{ key string }

type part struct{ s string }

// carrier is passed by address, and is its maker's variable.
type carrier struct{ text string }

type teller interface{ Tell(string) }

var last string

func (r *Runtime) view() string { return r.text }

func (r *Runtime) flat() (string, bool) { return r.view(), true }

func (r *Runtime) formats(f string, args ...any) error { return fmt.Errorf(f, args...) }

func (c *carrier) read(r *Runtime) { c.text = r.view() }

func (r *Runtime) keep(s string) { r.last = s }

func (r *Runtime) keepTail(s string) { r.keep(s[1:]) }

func first(s string) string { return s[:1] }

func (r *Runtime) fields() {
	r.last = r.view()            // want
	r.memo.key = first(r.view()) // want
	last = r.view()              // want
	r.names[r.view()] = 1        // want
	r.in <- r.view()             // want
	r.keepTail(r.view())         // want
	r.last = strings.Clone(r.view())
	r.last = "<" + r.view()
	r.last = "" + r.view()             // want
	r.last = strings.ToUpper(r.view()) // want
	r.names["a"] = len(r.view())
	s, ok := r.flat()
	if ok {
		r.last = s // want
	}
}

func (r *Runtime) literals(t teller) (p *part, l []string) {
	p = &part{s: r.view()}  // want
	l = append(l, r.view()) // want
	b := append([]byte(nil), r.view()...)
	r.last = string(b)
	q := part{s: r.view()}
	if q.s == "a" {
		r.last = q.s // want
	}
	t.Tell(r.view()) // want
	r.call(r.view()) // want
	_ = r.formats("%s", r.view())
	return p, l
}

func (r *Runtime) closures() func() int {
	s, u := r.view(), r.view()
	n := func(t string) int { return len(s) + len(t) }(u)
	each := func(t string) { r.last = t } // want
	each(s)
	return func() int { return n + len(s) } // want
}

func (r *Runtime) carried() int {
	var c carrier
	c.read(r)
	r.last = c.text // want
	d := new(carrier)
	r.keepCarrier(d)
	d.read(r) // want
	return len(c.text)
}

var carriers []*carrier

func (r *Runtime) keepCarrier(c *carrier) { carriers = append(carriers, c) }

func (r *Runtime) reads() (n int) {
	s := r.view()
	for _, p := range strings.Split("a,b", ",") {
		n += strings.Index(s, p)
	}
	head, tail, _ := strings.Cut(s, ",")
	c := slices.Clone([]byte(s))
	switch strings.TrimSpace(head) {
	case "a":
		r.last = tail // want
	case "b":
		r.last = string(c)
	}
	return n + len(tail)
}
