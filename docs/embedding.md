# Embedding the engine

## Calling Go from JavaScript

Set an ordinary Go function as a global. Arguments and results are converted
automatically.

```go
rt.Set("add", func(a, b int) int { return a + b })
rt.Eval(`add(1, 2)`) // 3
```

A function may return an `error`, which becomes a thrown JavaScript exception:

```go
rt.Set("mustBePositive", func(n int) (int, error) {
    if n < 0 {
        return 0, errors.New("negative")
    }
    return n, nil
})
rt.Eval(`try { mustBePositive(-1) } catch (e) { e.message }`) // "negative"
```

That exception is an `Error`. To throw one of the other kinds, return what
`ThrowTypeError`, `ThrowRangeError`, `ThrowReferenceError`,
`ThrowSyntaxError`, `ThrowEvalError` or `ThrowURIError` makes, each
formatting its message as `fmt.Errorf` does (`ThrowError` makes an `Error`):

```go
rt.Set("setVolume", func(n int) error {
    if n < 0 || n > 11 {
        return rt.ThrowRangeError("volume must be between 0 and 11, not %d", n)
    }
    return nil
})
rt.Eval(`try { setVolume(12) } catch (e) { e instanceof RangeError }`) // true
```

Taking a `*quickjs.Runtime` as the first parameter lets a Go function call back
into the engine:

```go
rt.Set("applyTwice", func(r *quickjs.Runtime, fn quickjs.Value, v int) (int, error) {
    once, err := fn.Call(v)
    if err != nil {
        return 0, err
    }
    twice, err := fn.Call(once.Int())
    return twice.Int(), err
})
rt.Eval(`applyTwice(n => n + 3, 1)`) // 7
```

With a `*quickjs.Scope` there instead, the arguments are values of a
[scope](#what-a-read-costs) that ends with the call, and so is what the function gets
from them. That is for a function that is called very often and keeps none of its
arguments; one that it does keep it takes out by `Keep`. What a call from a script costs,
of a function that is given an object and reads two properties of it:

| it reads | with a `*Scope` | with `Value`s alone |
| --- | --- | --- |
| an object and a string | 0.11 µs, 48 bytes | 0.20 µs, 180 bytes |
| two numbers | 0.08 µs, 48 bytes | 0.10 µs, 60 bytes |

(An AMD Ryzen Threadripper PRO 9985WX under Linux, one CPU. The bytes are on Go's heap.)

A function of one of these signatures is called directly. Every other works the same, but
is called by reflection, which is slower: one that is given an object and does nothing
takes 0.14 µs so, and 0.07 µs directly.

<!-- The list is written by internal/gocallgen: go generate . -->

| first, if you like | parameters | result |
| --- | --- | --- |
| `*quickjs.Scope` | none | any of these: none, `string`, `float64`, `int`, `bool`, `quickjs.Value`, `error` or `(quickjs.Value, error)` |
| `*quickjs.Scope` | one: `string`, `float64`, `int`, `bool` or `quickjs.Value` | any of these: none, `string`, `float64`, `int`, `bool`, `quickjs.Value`, `error` or `(quickjs.Value, error)` |
| `*quickjs.Scope` | two, each `string`, `float64`, `int` or `quickjs.Value` | any of these: none, `string`, `float64`, `int`, `bool`, `quickjs.Value`, `error` or `(quickjs.Value, error)` |
| `*quickjs.Scope` | `...quickjs.Value` | `(quickjs.Value, error)` |
| `*quickjs.Runtime`, always | none | none or `quickjs.Value` |
| `*quickjs.Runtime`, always | `quickjs.Value` | none, `quickjs.Value` or `(quickjs.Value, error)` |
| `*quickjs.Runtime`, always | `string` | `(quickjs.Value, error)` |

<!-- The list ends. -->

The function's own type may have a name. Its parameters and results are of these types
themselves.

### Sequences

A Go function that returns an `iter.Seq` hands script an iterator, which
`for-of`, spread, destructuring and the iterator helpers take. Script asks
for one value at a time, and the sequence runs only while it waits for the
next:

```go
rt.Set("countdown", func(n int) iter.Seq[int] {
    return func(yield func(int) bool) {
        for i := n; i > 0; i-- {
            if !yield(i) {
                return
            }
        }
    }
})
rt.Eval(`[...countdown(3)]`)                      // [3, 2, 1]
rt.Eval(`countdown(10).map(n => n * 2).take(2).toArray()`) // [20, 18]
```

A script that stops early -- `break`, `return`, a destructuring that takes
fewer values than the sequence has, a helper such as `take` -- stops the
sequence: its `yield` returns false, as it does for a Go `range` that
breaks, and its deferred calls run. So does closing the runtime, and so does
the runtime's collector for an iterator script drops halfway, on the runtime's
goroutine when it next runs its jobs. An `iter.Seq2` gives `[key, value]`
arrays, as a `Map`'s entries are. A sequence that calls back into script
must not ask its own iterator for a value while it produces one; that call
throws a `TypeError`, as resuming a running generator does.

### Async functions written in Go

`rt.Go` runs a function on a goroutine of its own and returns a promise for
its result, which a Go function hands script for work that finishes later:

```go
rt.Set("fetchUser", func(id int) quickjs.Value {
    return rt.Go(func(ctx context.Context) (any, error) {
        return db.LoadUser(ctx, id) // runs off the runtime's goroutine
    })
})
rt.Eval(`const user = await fetchUser(7)`)
```

The result is converted as `Set` converts one, and an error rejects the
promise as a thrown one would; both happen on the runtime's goroutine when
it next runs its jobs, which keeps the runtime busy until then. The function
is given the runtime's `Context`, which `Close` cancels. It runs on its own
goroutine, so it takes what it needs from script as Go values before it
starts, and touches neither the runtime nor its values. For work that
reports more than once, such as a socket, see
[AsyncWork](hosting.md#work-that-finishes-on-other-goroutines).

## Calling JavaScript from Go

A function the script defines is a `Value`, and `Call` calls it:

```go
rt.Eval(`function greet(name) { return "hello, " + name }`)
greet, _ := rt.Get("greet")
v, err := greet.Call("Ada") // v.String() == "hello, Ada"
```

Arguments are converted as `Set` converts values: numbers, strings, booleans,
slices, maps, structs and functions all work, and a `Value` is passed as it is.
The result is a `Value`. Read it with `String`, `Int`, `Float` and `Bool`, or
`Decode` it into a Go type (see [Reading values back](#reading-values-back)):

```go
type User struct {
    Name string `js:"name"`
    Age  int    `js:"age"`
}
older, _ := rt.Eval(`(u => ({...u, age: u.age + 1}))`)
v, _ := older.Call(User{Name: "Ada", Age: 36})
var u User
v.Decode(&u) // {Name:Ada Age:37}
```

A Go function passed as an argument is a callback the script can call:

```go
mapFn, _ := rt.Eval(`((xs, f) => xs.map(f))`)
v, _ := mapFn.Call([]int{1, 2, 3}, func(x int) int { return x * 10 }) // [10, 20, 30]
```

What a Go function captured is Go's, and the engine's collector does not see
it. So a cycle through one stays until the runtime is closed: here the object
has the function, and the function the object.

```go
o := rt.NewObject()
o.Set("self", func() quickjs.Value { return o }) // o is never collected
```

A function that needs its object can take it as an argument instead.

### Finding the function

- `rt.Get` reads a property of the global object. That covers `function` and
  `var` declarations and anything assigned to `globalThis`.
- A top-level `class`, `let` or `const` is not a property of the global object,
  so `rt.Get` doesn't see it. Evaluate its name instead: `rt.Eval("Point")`.
- A method is a property of its object, read with `Get`. Call it with
  `CallWithThis` so that `this` is the object.
- `Get` of a name that doesn't exist returns `undefined`, not an error. Calling
  that gives the error `quickjs: undefined is not a function`, so check
  `IsFunction` first when the name may be missing.

```go
counter, _ := rt.Eval(`({n: 0, add(k) { return this.n += k }})`)
add, _ := counter.Get("add")
add.CallWithThis(counter, 5) // 5
add.CallWithThis(counter, 2) // 7

rt.Eval(`class Point { constructor(x, y) { this.x = x; this.y = y } }`)
Point, _ := rt.Eval("Point")
p, _ := Point.New(3, 4) // new Point(3, 4)
```

### Deadlines

`Call` has no deadline, so a function that never returns blocks the caller.
`CallContext` and `CallWithThisContext` take a context, as `EvalContext` does.
When the context ends, the function stops and the error wraps `ctx.Err()`:

```go
ctx, cancel := context.WithTimeout(context.Background(), time.Second)
defer cancel()
v, err := handler.CallContext(ctx, req)
// errors.Is(err, context.DeadlineExceeded) when it ran too long
```

A stop belongs to who set it. A Go function the script called may call back
into the script with `CallContext`; so may a function given to `EnqueueJob` or
`AsyncWork.Post`, or a handler, while `RunJobsContext` runs the jobs. There the
call's own context stops that call alone: it returns the error, and the script,
or the rest of the queue, goes on. Every other stop -- the context the script
or the jobs run under, `AbortOn`, the memory limit, `Close` -- ends all of it,
whatever context the call was given and whatever its caller does with the
error: each further call returns the stop, the jobs behind it do not run, and
`Eval` or `RunJobs` returns it. The next call from outside starts anew.

### Async functions

An `async` function returns a promise. `Await` waits for it to settle,
running the runtime's jobs and its host work meanwhile, as an event loop
would, and returns its value, or its rejection as the error a call that
threw would return:

```go
rt.Eval(`async function fetchUser(id) { await null; return {id, name: "Ada"} }`)
fetchUser, _ := rt.Get("fetchUser")
p, _ := fetchUser.Call(7)
user, err := p.Await(ctx)
// user.Get("name") is "Ada"
```

`Await` takes any value, as `await` does: a thenable is followed, and
anything else is its own result. It stops when `ctx` does, and returns
`ErrNeverSettles` for a promise the runtime has nothing left to settle. A
promise it waits for counts as handled. It is for the host between calls: a
Go function that script called gets an error from it rather than running the
runtime's jobs in the middle of the script. Without it, a `then` and
`RunJobs` do the same by hand.

### Errors

A JavaScript exception that reaches Go is a `*quickjs.Error`. `Value` returns
what was thrown (usually an `Error` object, but a script may throw anything),
and `Stack` returns the JavaScript stack trace.

When the exception came from a Go function's error, `errors.Is` and `errors.As`
find that Go error through the `*quickjs.Error`. This works whether the script
let the exception through or caught it and rethrew the same object:

```go
rt.Set("load", func(key string) (string, error) {
    return "", fmt.Errorf("load %s: %w", key, errNotFound)
})
rt.Eval(`function handler(req) { return load(req.key) }`)
handler, _ := rt.Get("handler")

_, err := handler.Call(map[string]any{"key": "a"})
var jsErr *quickjs.Error
switch {
case errors.Is(err, errNotFound): // the Go error behind the exception
case errors.As(err, &jsErr):      // any other exception: jsErr.Value(), jsErr.Stack()
case err != nil:                  // not an exception; see below
}
```

The errors that are not exceptions are:

| Error | Cause |
|---|---|
| wraps `context.DeadlineExceeded` or `context.Canceled` | `CallContext`'s context, or the script's, ended |
| `quickjs.ErrMemoryLimit` | the script went over `WithMemoryLimit`, or filled all that the runtime's heap may have without one, or the system had no memory for the runtime (see `quickjs.New`); test with `errors.Is` |
| `quickjs.ErrClosed` | the runtime was closed |
| `quickjs.ErrInternal` | a bug in the engine; please report it (with the JIT on, some end the process instead: see [Sandboxing](sandboxing.md)) |
| `quickjs: … is not a function` | the value called isn't a function |

On Windows the first runtime with the JIT that runs adds a vectored exception
handler to the process, first in line, by which some such bugs come back as
`ErrInternal`; so does the WebAssembly engine's compiler. It leaves every exception
but a fault in the engine's own compiled code to the other handlers, and it stays:
neither `Runtime.Close` nor the end of the last runtime removes it.

The script can't catch any of these. A Go function's own deadline error is
different: it is thrown as an ordinary exception, so if you need to tell "my
call ran out of time" apart from "a Go function reported a timeout", check for
`*quickjs.Error` first.

A Go function that panics ends the script that called it, and with it the
runtime, whose state the panic leaves half done: every later call returns
`ErrClosed`, and what is left is to `Close` it. The panic goes on with its own
value to the outermost call into the runtime, which returns it as `ErrInternal`
-- `Eval` and the other calls that run code -- or, as a `Value`'s `Call`, `Get`
or `String`, lets it go on to its caller. Recovering it in between, in a Go
function the script called or in other code of yours it waits for -- a
sequence, a clock, a module loader -- does not save the script.
`runtime.Goexit`, which `testing`'s `FailNow` calls, ends a runtime the same
way.

To have the error from the direct calls too, make them inside `Runtime.Try`,
one `Try` around as many calls as belong together:

```go
var body string
err := rt.Try(func() error {
	handle, err := rt.Get("handle")
	if err != nil {
		return err
	}
	out, err := handle.Call(path)
	if err != nil {
		return err
	}
	body = out.String()
	return nil
})
if errors.Is(err, quickjs.ErrInternal) {
	rt.Close() // a panic: the runtime runs nothing more
}
```

A script compiled from another language -- TypeScript, say -- may name its
source map with `//# sourceMappingURL=`. A runtime made `WithSourceMaps` writes
an error's stack in the original source, as Node's `--enable-source-maps` does;
see [Debugging](debugging.md#stack-traces).

Source that doesn't compile -- given to `Eval`, `EvalFile`, `EvalModule`,
`Compile`, or a module a loader returned -- is a `*quickjs.SyntaxError`, which
says where: `Position` returns the name the source was compiled under and the
line and column, placed as `WithOffset` placed the source, and the message ends
with them, as in `unexpected punctuator ";" (main.js:3:9)`. A Go function that
returns one throws a `SyntaxError` with that message, so a host compiling a
file for a script -- a `require` -- reports the file's own position.

A `Value` belongs to its runtime, so call it on the goroutine that uses that
runtime (see [Concurrency](#concurrency)).

## Compiling a script once

`Compile` parses and compiles a script into a `*Program`, which any runtime can
then run with `RunProgram`. This is the same idea as goja's `Compile`. A server
that gives each request its own runtime pays for parsing once instead of once
per request:

```go
var handler = func() *quickjs.Program {
    p, err := quickjs.Compile("handler.js", handlerSource)
    if err != nil {
        panic(err)
    }
    return p
}()

func serve(req Request) (string, error) {
    rt := quickjs.New()
    defer rt.Close()
    v, err := rt.RunProgram(handler)
    // ...
}
```

- A `Program` holds no runtime's values, so it can be shared between
  goroutines and run on several runtimes at once.
- `quickjs.WithStrict()` makes the whole script strict code, as a leading
  `"use strict"` would.
- The name is what stack traces call the script, as in `EvalFile`.
- A syntax error is a `*quickjs.SyntaxError`, returned by `Compile`.
- `RunProgramContext` takes a deadline, as `EvalContext` does.
- A program runs as a script, like `Eval`. Running it twice on one runtime
  redeclares its top-level `class`, `let` and `const`, which is a SyntaxError,
  as evaluating the same source twice would be.
- A program run again in a realm starts from what its last run learned of its
  object literals: its objects have the same layouts, which it makes once, and
  code compiled in one run holds for the next. A runtime kept for many requests
  gets this from `RunProgram`. `Eval` of the same source, which compiles it
  anew, gets it for the literals that name their keys, which a realm keeps
  a layout of for any code, as it keeps one for any other program, and not for
  `{}` filled in after. A realm keeps this for as long as the program lives.
  From the second run on it also keeps the program's code as the last run
  left it, with what its property reads and calls learned, for as long as the
  program goes on being run: a run then prepares nothing.
- `quickjs.WithOffset(line, column)` places the source within a larger file,
  such as a script in an HTML page, so that stack traces and syntax errors
  give positions in the whole file.
- `quickjs.WithoutDebugger()` keeps a program of the host's own out of a
  debugger's sight: a runtime made `WithDebugger` neither lists it nor stops in
  it, and runs it as fast as a runtime without one.
- A program is compiled as the standard has it. A runtime `WithNodeQuirks`
  compiles it once more, the first time one runs it, so that it runs as that
  runtime would compile it. `rt.Compile` compiles as that runtime parses, so
  that source only V8 accepts compiles where `Eval` would accept it.

## Reading values back

`Decode` follows the conventions of `encoding/json`, including struct tags. A
`js` tag takes precedence over a `json` tag, so a struct already annotated for
`encoding/json` works unchanged.

```go
var out struct {
    Name string   `js:"name"`
    Tags []string `js:"tags"`
}
v, _ := rt.Eval(`({name: "Ada", tags: ["math"]})`)
err := v.Decode(&out)
```

Decoding into `any` produces the natural Go form: `nil`, `bool`, `float64`,
`string`, `[]any` or `map[string]any`.

### What a read costs

A host that reads a lot reads within a scope, whose values it lets go of together:

```go
func titles(rt *quickjs.Runtime, answer quickjs.Value) ([]string, error) {
    s := rt.NewScope()
    defer s.Close()
    list := s.Value(answer) // and what is got from list is a value of s too
    out := make([]string, list.Len())
    for i := range out {
        item, err := list.Index(i)
        if err != nil {
            return nil, err
        }
        title, err := item.Get("title")
        if err != nil {
            return nil, err
        }
        out[i] = title.String()
    }
    return out, nil
}
```

Nothing is left of `item` and `title` when `Close` has run, and Go's collector has nothing
to find out about them. So take what you need before you close: a value that is used
after its scope has ended says that it has, with an error in which `errors.Is` finds
`ErrClosed`, and its `String` is `<closed>`. `v.Keep()` takes a value
out of its scope, for the host to keep as long as it likes, and `Scope.Value` hands it to
another scope. A scope may itself be kept, for the values of one request or one
document. One that is never closed keeps what it has until the runtime is closed;
`Runtime.OpenScopes` tells how many there are.

A scope is never needed: a `Value` that is in none is let go of once the host has dropped
it. A host that reads a few values a call does well without. With one read a scope costs
what an ordinary `Value` does, and from the second read on it costs less.

Hold many values in few scopes. A host that holds many and lets go of one at a time, as a
cache does, needs a scope for each, which is 112 bytes beside the `Value` itself; what
goes together, as all of a request, belongs in one, which is nine bytes a value.

What else helps where there are more than a few:

- Of many objects it takes the fields: `Decode` of the whole array into a slice
  of structs.
- Many numbers the script puts into a typed array, and the host copies them out of
  its buffer, which `Bytes` gives.
- What it needs only now and then stays in the script: it holds the one array, reads
  an element with `Index` when it needs it, and keeps nothing of it.
- `String` makes a Go string at each call. A host that reads many strings and keeps
  none has them written into one buffer, `buf, err = v.AppendString(buf[:0])`, and a
  string that fits in it takes nothing of Go's heap, unless a script made it by many
  additions at its front (`s = x + s`).

```go
var people []struct {
    ID   int    `js:"id"`
    Name string `js:"name"`
}
list, err := rt.Eval(`people`)
err = list.Decode(&people)
```

`Get`, `Index` and a call give a `Value`. A number or a boolean is in the `Value`
itself and costs next to nothing. One that names a string or an object keeps it
alive in the runtime for as long as the host has the `Value`, which outside of a scope
costs some memory on Go's heap and, once the host has dropped it, some of the next
collection's work: several times what the read does by itself. An object read costs:

| the host reads | ns a read |
| --- | --- |
| without a scope | 61 |
| one in a scope | 53 |
| two in a scope | 37 |
| ten in a scope | 23 |
| hundreds in a scope | 20 |
| one in a scope of its own, and holds it while it reads 20,000 more | 71 |
| the same in each of 40 runtimes, in turn | 77 to 112 |
| 20,000 in one scope in each of 40 runtimes | 21 |

(An AMD Ryzen Threadripper PRO 9985WX under Linux, one CPU. The 40 runtimes that hold
each value in a scope of its own come to 320 MB, and to 63 MB with a scope for each.)

Of an array of 100,000 objects with two numbers and a short string each, `Decode`
takes 0.22 to 0.24 µs an object. To keep every object's `Value` and read the fields
later takes 0.34 to 0.39 µs an object, and the process needs twice the memory, 95 to
100 MB against 42 to 49. An element of the array the host holds gives its three
fields in less than 0.2 µs, and the process stays at 27 to 32 MB, of which 23 are
the runtime and the array. A number costs less than 1 ns copied out of a
`Float64Array`'s buffer, and 8 ns by `Decode` of an array. (An AMD Ryzen
Threadripper PRO 9985WX under Linux, one CPU and four, the array read a hundred times.)

To take each object's fields with `Get` as it comes, and let the object go, is
quicker than `Decode`, which fills in a Go type with one call: 0.16 to 0.21 µs an
object there.

A host that only passes a large answer on, as JSON, has the script make the text
and reads one string:

```go
v, err := rt.Eval(`JSON.stringify(answer)`)
body := v.String()
```

For an object with some dozens of fields that is a third of what it takes to read
them one by one. Where Go needs the fields themselves it is no gain: to parse the
text again costs more than the reads do.

### Before the runtime is closed

Take what you need of a `Value` before you `Close` its runtime, or `Release` it: after
that it cannot be read. Its methods that return an error return `ErrClosed`, and so does the
runtime where it is handed the value. The others have no error to return, and say nothing
that could be taken for an answer:

```go
v, _ := rt.Eval("'a'")
s := v.String() // "a"
rt.Close()
v.String()      // "<closed>"
```

| Once closed or released | |
|---|---|
| `String`, and so `%v` | `"<closed>"` |
| `Float`, `Int`, `Bool` | `NaN`, 0, false |
| `Len`, `Keys`, `Bytes` | 0, none, none |
| `Kind`, `IsString`, `IsObject` | as before; an array and a function are of `KindObject` |

A number, a boolean, `undefined`, `null` and a BigInt below 2^49 lie in the `Value` itself:
of these the methods in the table answer as before, and only those that return an error
return `ErrClosed` once the runtime is closed. A runtime that a panic has broken
([Hosting](hosting.md)) is closed too.

Bytes that `Value.Bytes` gave before are yours to keep where the buffer is JavaScript's own.
Those of a WebAssembly memory are not: they last until the `Value` is released or the runtime
is closed, so copy what is to last, and `Release` the `Value` once you are done with them.
Those asked of a value of a [scope](#what-a-read-costs) last until the scope ends.

An error that you got as a Go error is there to read for good, `*quickjs.Error`'s
`Error`, `Stack` and `Unwrap`, so a program that closes the runtime in a `defer` can
return it. What it has thrown, its `Value()`, is a `Value` like any other.

### The zero Value

The zero `quickjs.Value` -- a field the host never set, or what a call that
failed returned -- is the number zero, not undefined or null. Handed to the
engine it is `0`, by any route: `Set`, a call's arguments or receiver, a Go
function's result, a struct's field. Its own methods agree:

```go
var v quickjs.Value
v.Kind()     // quickjs.KindNumber
v.String()   // "0"
v.Float()    // 0
v.Decode(&n) // n is 0
v.Equal(x)   // as 0 == x
```

It belongs to no runtime, so what needs one -- `Get`, `Set`, `Call`, `New` --
returns `quickjs.ErrClosed`. A struct field that may be absent is better a
`*quickjs.Value`, which a nil pointer turns into `null`; or check the error
before passing a `Value` on.

## Extending a runtime

A runtime starts with the language and nothing else. What a script can reach is
what the host puts there — a global, or a module it has to import:

```go
rt.Set("add", func(a, b int) int { return a + b })

rt.SetModule("storage", map[string]any{
    "get":     func(key string) string { return store[key] },
    "set":     func(key, value string) { store[key] = value },
    "default": map[string]any{"name": "storage"},
})
rt.EvalModule("main.js", `import {get} from "storage"; get("k")`)
```

A module registered this way answers to its name ahead of any loader, and works
in a runtime with no loader at all.

Anything that finishes later hands back a promise the host settles:

```go
rt.Set("readLater", func(name string) *quickjs.Promise {
    p := rt.NewPromise()
    go func() {
        b, err := os.ReadFile(name)
        loop.Post(func() {           // back on the runtime's goroutine
            if err != nil {
                p.RejectError(err)
                return
            }
            p.Resolve(string(b))
        })
    }()
    return p
})
```

`RejectError` rejects with what returning its error would throw: an `Error`
carrying a Go error's message, or the error of another kind a `Throw*Error`
method made, as in `p.RejectError(rt.ThrowTypeError("not a file: %s", name))`.

`NewObject`, `NewArray`, `NewBytes`, `NewError` and `Throw` build the values a
marshalled Go value cannot express; `Value.Bytes` reads a typed array back.
`OnUnhandledRejection` reports the reason of a promise nobody took
(`OnUnhandledPromiseRejection` the promise as well, as node's
`unhandledRejection` event has both), and
`OnUncaughtException` an exception nothing in the script can catch: one a
`queueMicrotask` or `FinalizationRegistry` callback throws, or a `Promise`
subclass's resolve or reject when a `then` settles the subclass's promise, and
what a module in Go reports.

When a `FinalizationRegistry` callback runs, or a `WeakRef` stops answering,
is not fixed. It is after the target was last reachable, in a later turn, and
may be much later: a collection made while a built-in or a host function is
under way keeps whatever a word on the goroutine's stack may refer to. On a
32-bit system a number there can keep an object that is no longer used, with all
it leads to, until the call that has the number returns: too much stays, never too
little. Release what a program must release by a call of its own (`dispose`, `close`).

### Errors nobody can catch

A module in Go that calls a script's function by itself -- from a queued job,
a timer, an event, when an operation has finished -- is the last to see what
the function throws. It hands that to the host with `ReportUncaught`, which
calls `OnUncaughtException`'s handler as the engine does for its own jobs:

```go
rt.Set("soon", func(callback quickjs.Value) {
    rt.EnqueueJob(func() {
        if _, err := callback.Call(); err != nil {
            rt.ReportUncaught(err)
        }
    })
})
```

An error is told of once, and where it goes depends on who can still take it:

| What failed | What the module does |
|---|---|
| a script's function that the module called by itself threw an exception | `ReportUncaught(err)` |
| a function of the module's that a script called | return the error: the script can catch it |
| an operation the module gave a promise for | `Reject` or `RejectError`: the script can catch that too, and `OnUnhandledRejection` tells of one nobody took |
| a call that the call's own context stopped | the call ended alone: treat it as a failure of your operation |
| a call stopped by anything else -- the context the jobs run under, `AbortOn`, the memory limit, `Close` | return, and do nothing more: the queue ends there, and `RunJobs` returns the stop. `ReportUncaught` passes over it |
| the module itself, with no script in it | the host's own way: a log, a returned error |

On another goroutine, `Post` what is to be done to the runtime's first: every
call of these is made there.

A host sets the handler, or such errors are lost: it logs them, or ends the
program with the first, as Node does.

```go
rt.OnUncaughtException(func(err error) {
    log.Print(err) // a *quickjs.Error: its Stack says where
})
```

### Typed arrays over Go memory

`NewArrayBuffer` makes an `ArrayBuffer` of a `[]byte`, and `NewTypedArray` the
typed array of a slice's element type -- a `Float64Array` of a `[]float64`, a
`BigInt64Array` of a `[]int64`. Each takes a `BufferMode`, so that every call
says whether the memory is copied, shared or handed over:

```go
pixels := rt.NewArrayBuffer(frame, quickjs.CopyMemory)             // the script's own copy
samples, err := quickjs.NewTypedArray(rt, buf, quickjs.ShareMemory) // the slice itself
table, err := quickjs.NewTypedArray(rt, lut, quickjs.ShareMemoryReadOnly)
body, err := quickjs.NewTypedArray(rt, read, quickjs.TransferMemory) // the slice, given away
```

`ShareMemory` copies nothing, however large the slice: what the script writes,
the host reads, and the other way about. The host touches the slice only on the
runtime's goroutine, or while no script runs; a slice that grows past its
capacity leaves the buffer on the old memory. The script cannot send shared
memory to a worker by transferring it -- that would put the host's memory on
another goroutine -- and a clone of it is a copy. `ShareMemoryReadOnly` shares
it as an immutable `ArrayBuffer`, which the script cannot write, detach or
transfer.

`TransferMemory` copies nothing either, and gives the memory away: the buffer
is the script's as if it had made it, to write, to detach and to send to a
worker, and the host must not touch the slice again, nor hand it over twice. It
is for bytes made for the script, a file's contents or an answer's body. The
memory limit counts them as the script's, up to the slice's capacity;
`ReserveMemory` asks for the room [before they are
made](sandboxing.md#what-a-host-makes-for-a-script).

A typed array reads its elements little-endian: on a big-endian machine a copy
is put in that order, and sharing or handing over elements wider than a byte is
an error.

Built with Go 1.27 or later, which has generic methods, `NewTypedArray` is a
method too: `rt.NewTypedArray(samples, quickjs.ShareMemory)`.

A host that emulates a browser's document can make its `document.all`:
`NewHTMLDDA` returns an object with Annex B's [[IsHTMLDDA]] slot, which
`typeof` calls `"undefined"`, which is falsy, and which is `==` to `null` and
`undefined`, while everything else sees an ordinary object. Given a Go
function, it is callable too.

## Realms

A runtime evaluates in the realm it was made with, and can make more: each has
a global object and built-ins of its own, and shares the runtime's stack, job
queue and module loader. A value made in one is an ordinary `Value` that code
in another can be handed; a function runs in the realm it was made in,
whoever calls it.

```go
re, _ := rt.NewRealm()
re.Set("log", func(s string) { fmt.Println(s) }) // a function of that realm
re.Eval(`log(String(Array.isArray([])))`)
```

A realm made `WithSandbox` is a context, as `node:vm`'s `createContext` makes
one: its global names are the sandbox object's properties first, and what its
scripts declare globally lands on the sandbox. `RunProgram` and
`RunProgramContext` run a compiled program in a realm:

```go
sandbox, _ := rt.Eval(`({count: 1})`)
re, _ := rt.NewRealm(quickjs.WithSandbox(sandbox))
p, _ := quickjs.Compile("page.js", `var next = count + 1`)
re.RunProgram(p) // sandbox.next is 2
```

Called from a Go function inside a running script, as `node:vm` calls them,
they run in that script's turn, and a context of their own that ends stops that
run alone: it returns an error wrapping the context's, and the script that made
the call runs on. `Value.CallContext` and `EvalContext` behave the same.
`node:vm`, in the standard library, is built on these.

A realm needs no closing: it is collected once the host has dropped it and
nothing reachable needs it, as a function or an object it made that the host
or another realm still holds does. A host may make one for each request. With
the JIT, what is compiled for a realm holds it until the runtime finds it has
not run for a second of the runtime's own running time, and code of another
realm that has read its objects holds their layouts until it reads others.

## Modules

Imports are resolved through a loader the host supplies. A runtime without one
rejects every import, which is the default:

```go
rt.SetModuleLoader(func(specifier, referrer string) (source, resolved string, err error) {
    base := root
    if referrer != "" {
        base = filepath.Dir(referrer)
    }
    resolved = filepath.Join(base, specifier)
    b, err := os.ReadFile(resolved)
    return string(b), resolved, err
})

main := filepath.Join(root, "main.js")
ns, err := rt.EvalModule(main, `import {greet} from "./greet.js"; greet();`)
```

The referrer is the name of the code the import is written in, so a relative
specifier can be resolved against it: the name a module was loaded under -- the
loader's resolved name, or `EvalModule`'s specifier -- or the name a script was
compiled under, by `EvalFile` or `Compile`. It is the same for a static import
and an `import()`, wherever that runs: in a function called from another
module, after an `await`, or in code `eval` or `new Function` compiled, which
resolves as the code that called them does. Code `Eval` runs has no name, and
its referrer is empty.

An error the loader returns is what the import throws, when it is one a Go
function would throw: what `rt.Throw`, `rt.ThrowError` and the like make -- an
`Error` with a `code` of node's, such as `MODULE_NOT_FOUND`, say -- or a
`*quickjs.Error` from script the loader ran. Any other error becomes a
`TypeError` saying the module cannot be resolved, through which `errors.Is`
finds the loader's error.

`EvalModule` returns the module's namespace, through which its exports can be
read. Bindings are live: an importer sees the exporter's current value, not a
copy taken at link time.

### Fetching modules asynchronously

A `ModuleLoader` answers before it returns, which holds the runtime up while
it reads. A loader that fetches over a network, or wants many modules at
once, is an `AsyncModuleLoader`: it calls `done` when it has the module, from
any goroutine. What it is asked and what it answers are structs, which can
grow without breaking a loader.

```go
rt := quickjs.New(quickjs.WithModuleFetchLimit(16))
rt.SetAsyncModuleLoader(func(ctx context.Context, req quickjs.ModuleRequest, done func(quickjs.LoadedModule, error)) {
    url := resolve(req.Specifier, req.Referrer)
    go func() {
        src, err := fetch(ctx, url)
        done(quickjs.LoadedModule{Source: src, Resolved: url}, err)
    }()
})
```

The modules a graph needs are asked for at once, each one's imports as it
arrives, and never more than `WithModuleFetchLimit` at a time across the
runtime -- 8 unless set; the rest wait their turn. An `import()` fetches
without holding up the runtime: the script, its promise jobs and the host's
work run on, and the import goes on when the last of its graph is in.
`EvalModule` and `RequireModule` return their module, so they wait for its
graph, running nothing else meanwhile, as they do while a `ModuleLoader` reads.

`ctx` ends when the module is no longer wanted: the runtime has closed,
another module of the graph failed, or the call waiting for the graph gave up
as its context ended. A loader that stops then need not call `done`. An
`import()` outlives the call that ran it, and so does its fetch.

The loader itself is called on the runtime's goroutine: what it does with the
runtime -- defining a synthetic module, or making an error for script with
`rt.Throw` -- it does before it returns, and may hand to `done` later.

### CommonJS

The engine has no CommonJS of its own -- `require`, its cache and its
resolution are the host's, as node's are node's -- but it has what a host needs
to build them and to make them meet ES modules as node does.
[cjs_host_test.go](../cjs_host_test.go) builds node's `require` this way, on an
in-memory file system.

A CommonJS file runs as a function of the names a module has, compiled with
`Compile` and the wrapper a line above the file, so that stack traces and
syntax errors give the file's own positions:

```go
p, err := rt.Compile(filename,
    "(function (exports, require, module, __filename, __dirname) {\n"+src+"\n})",
    quickjs.WithOffset(-1, 0))
```

An ES module that imports a CommonJS file gets a synthetic module, which the
loader defines under the name it resolves the file to and returns with no
source. Its export names are known before anything runs, and its values when
the module's turn comes in the graph -- after what is imported before it, before
its importer -- which is when the file is required:

```go
names, reexports, err := quickjs.CommonJSExports(filename, src)
// ... and the names of what reexports names, found the same way.
err = rt.DefineSyntheticModule(filename, append([]string{"default"}, names...),
    func() (map[string]any, error) {
        exports, err := require.Call(filename) // module.exports
        // default is module.exports, and each name its property.
    })
return "", filename, err
```

`CommonJSExports` reads the source for its names as node does, without running
it: what it assigns to `exports.name` or `module.exports.name`, defines with
`Object.defineProperty`, or lists in an object literal it assigns to
`module.exports`, and the modules it hands on whole.

A CommonJS file that requires an ES module gets it from `RequireModule`, which
loads it through the loader -- so it is the module an import of it is, run
once -- and evaluates it synchronously, running nothing else meanwhile. A
module that awaits at the top level, or imports one that does, cannot be
evaluated that way, and is `quickjs.ErrModuleAwaits`; a module whose
evaluation led to the require is `quickjs.ErrModuleEvaluating`. Node throws
`ERR_REQUIRE_ASYNC_MODULE` and `ERR_REQUIRE_CYCLE_MODULE` for these.

A module is the name the loader resolved it to, so a host that resolves
`require("pkg")` from each file's own directory, as node does, gives a package
nested in another's `node_modules` its own copy -- and one deduplicated to a
single file one module.

## The collector's pace

A script's objects, strings and the like lie in a heap of their runtime's own,
outside Go's, and the runtime collects it, on its own goroutine: what was made
lately after every few megabytes made, and everything once the heap has grown
to twice what the last such collection left -- three times, where that found
that little had died -- and to 4 MB at least. `GOGC` and
`debug.SetGCPercent` do not change that; near a `GOMEMLIMIT`
(`debug.SetMemoryLimit`), towards which that heap counts, it collects sooner. A
runtime whose dead objects may keep much on Go's heap -- the syntax trees of
functions made of a text, say -- also collects everything as Go's next cycle
comes near, and asks for that cycle: Go would else take what they keep for
alive, and let its heap grow to twice of it. A runtime collects as its script
runs and as a call into it ends, and everything once two minutes have passed
since it last did, in a loop that never ends too. A script waits while it is
collected, but not for the whole of a large heap at once: that is marked in steps
between the small collections, 3 ms at a time, up to 6 ms where 100 MB and more are
thought to be alive, with one step at the end that cannot be cut short. For alive counts
what the last such collection left and half of what the heap has grown by since, so that
50 MB of live objects come to 6 ms where the heap has grown to 150. The longest wait
of a small request's work was 6 ms, beside 50 MB of live records as beside 200, on a
Ryzen 9 9950X3D2 with 1, 4 and 32 CPUs alike (medians of ten processes). A heap that is
collected within 3 ms is not marked in steps, and
one near its memory limit, or that `Runtime.GC` collects, is collected at once. One that nobody calls, or whose
calls do next to nothing, is collected eight to sixteen seconds later, on a goroutine
of the engine's, and gives back the memory it has no use for; a call that comes
meanwhile waits a few milliseconds
([Hosting](hosting.md#a-runtime-that-waits)).

`Runtime.GC` collects everything now, and gives the system the memory that the
runtime had kept for its script to use next. A host that waits between requests
can call it there, so that fewer collections fall into a request. One that leaves a
runtime unused need not, unless the memory is wanted sooner than the engine gives it
back by itself. A Go function that a script called can call it too; from there it may
leave a few objects that nothing has any more for a later collection:

```go
rt.GC()
```

To have all go that the host has dropped, call `runtime.GC()` and then the runtime's
`GC`, both, three times in a row; once, where the host does so now and then. Only Go's
collector finds which `Value`s were dropped, and the runtime's frees what they held.
Go tells of values given one after another together, up to 32 of them, until it has
found one of them kept, so that one dropped beside others that are kept is found by
the third time. Nothing is held for good either way: a host that makes neither call has
it all go as it goes on, or once it leaves the runtime alone.

Go's collector frees what is Go's: the host's own data, compiled programs and
part of what the engine keeps beside its objects. It also finds which
`Value`s a host has dropped. What such a one alone held, a large graph of objects
maybe, goes with the runtime's next full collection after that. A runtime that is
given many values asks Go for a collection now and then, and one whose values keep
much asks sooner: once what its own collections leave has doubled.

After a collection
of Go's, a runtime with 4 MB in use or less makes a full one of its own as the
host next calls it; a larger one does where the process's memory has grown to
twice what it was at its last, since part of it may be code of programs that are
gone, or where the host was found to have dropped half of its values or more. So
a call may take as long as such a collection.

A host may drop values faster than Go's collector tells of them, most of all on one
CPU. Once 64 MB and more may be such, and as much as Go would let its own heap grow
by, the runtime waits for a collection of Go's: before a script it is given, as a large
object is made, and at the end of a call from the host that made something, though it
ran no script. A buffer's bytes, which are on Go's heap, count a quarter. A wait goes on
for 10 ms at the most, and longer only where other goroutines have the CPU then. The
ends of calls have one wait for a collection of Go's, however many come while it runs. A
call that only reads has none, nor has the end of a call within a function of the host's
that a script called, nor a host that Go has found to have dropped nothing.

On one CPU, a host that had 200,000 buffers of 64 KB made and dropped each at once waited
at the end of one call in 4,000, 7 ms at the longest. It took 1.9 s, and 515 MB at its
peak, where it takes 2.1 s and 1,040 MB when it never waits. Beside two goroutines that
have the CPU all the while no collection of Go's ends within a wait: once two waits in a
row have gone by so, the host waits for one collection in eight alone, until one ends in
time. It waited 9 or 10 times, 54 ms at the longest, and came to 1.2 GB in some runs, as it
does when it never waits, and to 600 MB in others. On six CPUs it never waited, and came to
47 MB at the most. (An AMD Ryzen 9 9950X3D2 with other work on it, under Linux, five runs each.)

`WithGCYield(false)` has it never wait, and the memory grows until Go gets there by
itself. A host that hands out large values
says at once that it is done with one by `Value.Release`, with many by a
[scope](#what-a-read-costs)'s `Close`, with a runtime by its own
`Close`, and has what they let go of collected by `Runtime.GC` when it suits it.
`Release` is called where the runtime is used, as every method of a `Value`: on another
goroutine, `Post` it, for nothing tells the host of that mistake.
[Hosting](hosting.md#a-runtime-on-a-cpu-of-its-own) is about Go's collector
on a single CPU.

## Concurrency

A `Runtime` is not safe for concurrent use. Give each goroutine its own, which
also isolates untrusted scripts from one another. A Go function that a script
called may have other goroutines use the runtime, one at a time, while it waits for
them. If it returns while a call of theirs is under way, two goroutines use the
runtime at once: it panics where it finds that out. Runtimes share nothing unless
a host shares it: a `SharedArrayBuffer`, or a message, which `stdlib`'s workers
post.

To use a `Value` or a `Scope` is to use its runtime, `String` and the other reads
too. To read one on a goroutine while another runs or closes the runtime is not
supported: what it gives then is not defined, and it may crash the process. Hand other
goroutines what you have read, as Go values.

The same holds for a function given to `EnqueueJob` and for one that is posted. What
the other goroutines' calls drop is collected as they run, if the function that waits
was called by the script itself, was posted, or was given to `EnqueueJob`. It stays in
memory until that function has returned where the engine's own code may have a value at
hand meanwhile: where the function was called from a callback of a built-in, `map` or
`sort` for one, other than `forEach` and `new Promise(fn)`; from `toString`, `valueOf` or
a setter; from a getter that is not read by its name (below); from a derived class's
constructor; from a generator that something other than `next` or a `for` loop runs; from
`eval`; or through `apply`; and, with the JIT, where optimized code called it.
A function that waits for long is best called by none of these.

`o.name` reads a getter by its name, and so do `const { name } = o` and, one of the global
object, `name`. `o[key]`, `super.name`, `this.#name`, and `o.name += 1` and `o.name++`,
which write the property too, do not; nor is a getter so read that a `Proxy` or a module's
namespace object answers for.

A test of the host's may make and use runtimes in a `testing/synctest` bubble if
they are without the JIT. One with the JIT (`WithJIT`) is not supported there for
now.
