package quickjs_test

import (
	"errors"
	"fmt"
	"log"
	"net/http"
	"net/http/httptest"

	quickjs "github.com/go-quickjs/go-quickjs"
)

// One call with a result, whose conversion may run script too: an object's
// Float calls its valueOf.
func ExampleRuntime_Try() {
	rt := quickjs.New()
	defer rt.Close()
	price, err := rt.Eval(`(function (count, currency) { return count * (currency === "EUR" ? 2.5 : 3) })`)
	if err != nil {
		log.Fatal(err)
	}
	var total float64
	err = rt.Try(func() error {
		v, err := price.Call(3, "EUR")
		if err != nil {
			return err
		}
		total = v.Float()
		return nil
	})
	fmt.Println(total, err)
	// Output: 7.5 <nil>
}

// One guard around several calls that belong together.
func ExampleRuntime_Try_severalCalls() {
	rt := quickjs.New()
	defer rt.Close()
	newPage, err := rt.Eval(`(class {
		constructor(title) { this.title = title }
		render() { return "<h1>" + this.title + ", " + this.user + "</h1>" }
	})`)
	if err != nil {
		log.Fatal(err)
	}
	var html string
	err = rt.Try(func() error {
		page, err := newPage.New("Welcome")
		if err != nil {
			return err
		}
		if err := page.Set("user", "Ana"); err != nil {
			return err
		}
		render, err := page.Get("render")
		if err != nil {
			return err
		}
		out, err := render.CallWithThis(page)
		if err != nil {
			return err
		}
		html = out.String()
		return nil
	})
	fmt.Println(html, err)
	// Output: <h1>Welcome, Ana</h1> <nil>
}

// A request handler that takes its runtimes from a pool: one that a panic
// has closed does not go back.
func ExampleRuntime_Try_handler() {
	newRuntime := func() *quickjs.Runtime {
		rt := quickjs.New()
		// A Go function with a bug in it, for the script to call.
		rt.Set("lookup", func(path string) string { return map[string][]string{"/": {"home"}}[path][0] })
		_, err := rt.Eval(`function handle(path) {
			if (path === "/throw") throw new Error("no such page");
			return "page " + lookup(path);
		}`)
		if err != nil {
			log.Fatal(err)
		}
		return rt
	}
	pool := make(chan *quickjs.Runtime, 1)
	pool <- newRuntime()

	handler := func(w http.ResponseWriter, req *http.Request) {
		rt := <-pool
		var body string
		err := rt.Try(func() error {
			handle, err := rt.Get("handle")
			if err != nil {
				return err
			}
			out, err := handle.Call(req.URL.Path)
			if err != nil {
				return err
			}
			body = out.String()
			return nil
		})
		if errors.Is(err, quickjs.ErrInternal) {
			// A server logs err, which has the panic and its stack.
			rt.Close()
			pool <- newRuntime()
			http.Error(w, "internal error", http.StatusInternalServerError)
			return
		}
		pool <- rt
		if err != nil { // the script threw
			http.Error(w, err.Error(), http.StatusBadGateway)
			return
		}
		fmt.Fprint(w, body)
	}

	for _, path := range []string{"/", "/throw", "/bug", "/"} {
		w := httptest.NewRecorder()
		handler(w, httptest.NewRequest("GET", path, nil))
		fmt.Println(path, w.Code)
	}
	(<-pool).Close()
	// Output:
	// / 200
	// /throw 502
	// /bug 500
	// / 200
}

// A loop over an array's elements: Len, Index, Get and String call no
// function, and can all run script -- a proxy's trap, a getter, a toString.
func ExampleRuntime_Try_loop() {
	rt := quickjs.New()
	defer rt.Close()
	rt.Set("bug", func() { panic("a bug in a Go function") })
	names := func(list quickjs.Value) (names []string, err error) {
		err = rt.Try(func() error {
			for i := range list.Len() {
				item, err := list.Index(i)
				if err != nil {
					return err
				}
				name, err := item.Get("name")
				if err != nil {
					return err
				}
				names = append(names, name.String())
			}
			return nil
		})
		return names, err
	}
	for _, src := range []string{
		`[{ name: "Ana" }, { name: { toString: () => "Bo" } }]`,
		`[{ name: "Ana" }, { get name() { bug() } }]`,
	} {
		list, err := rt.Eval(src)
		if err != nil {
			log.Fatal(err)
		}
		got, err := names(list)
		fmt.Println(got, errors.Is(err, quickjs.ErrInternal))
	}
	// Output:
	// [Ana Bo] false
	// [Ana] true
}
