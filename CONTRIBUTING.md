# Contributing

go-quickjs does not accept pull requests at present: the codebase is
being restructured, and its code will change a great deal in a short
time, so a pull request would soon stop applying, and reviewing one
against code about to be replaced would cost both sides more than it
gives. Bug reports are welcome, and they stay useful through the
restructuring: a bug reported with its script is fixed in whatever the
code becomes.

## Reporting a bug

Open an issue with:

- the smallest script that shows the bug, as text, not a screenshot;
- the result you expected and the result you got, including the exact
  error message;
- where it ran: the go-quickjs release or commit, the Go version, the
  OS and architecture, and how the script was run (`qjs`, `qjs -s`,
  `Runtime.Eval` or the module loader);
- whether the JIT was on (`-tags quickjs_jit`, `qjs --jit`), and whether
  the bug goes away without it.

A difference from Node is worth reporting too; say which Node version
you compared with. [Known issues](docs/known-issues.md) lists the
deviations already known, and [Status](docs/status.md) what is not
implemented yet.
