# Design notes

A few decisions worth knowing about if you read the source.

**Values are NaN-boxed into 8 bytes.** A `Value` is one word. Real numbers are
their float64's bits; every other kind is a quiet NaN whose top bits encode the
type and whose low bits hold the payload: a boolean, an int32, a BigInt of up
to 50 bits, or the 32-bit offset of what the value refers to in the engine's
heap. A larger BigInt is an object there. A type check is a shift or a mask
and a compare. The invariant this rests on is that a genuine NaN must never
collide with a tag, so every number is normalized on the way in.

**The engine has a heap of its own.** A script's objects, strings, symbols and
captured variables lie in memory the runtime maps for itself, outside Go's
heap, and a collector of the engine's own, which never moves an object, frees
them. Go's collector sees none of them, however large a script's heap is. What
only Go code can hold -- a compiled function, a host's value, a map's index --
stays in Go's heap and is let go when the object that names it dies. See
[the engine heap](engine-heap-design.md).

**The interpreter allocates nothing per call.** One contiguous region backs
every frame's registers; a frame is a window into it. Neither that region nor
the frame stack ever moves, which is what makes it safe for a closure's
captured variable to name a slot of a live frame and for the interpreter to
hold a `*frame` across nested calls. Exhausting either is the stack limit,
reported as the same "maximum call stack size exceeded" a browser gives.

**Strings are UTF-8 with an ASCII fast path, and concatenation builds a rope.**
Repeated `s += x` is how scripts build large strings, and copying each time is
quadratic. Ropes defer the copy; flattening is iterative because a rope from a
200,000-iteration loop is 200,000 deep.

**Lone surrogates are fully supported.** A JavaScript string is a sequence of
UTF-16 code units with no well-formedness requirement, so `"\uD83D"` is an
ordinary one-code-unit string. Go cannot represent one — `WriteRune` substitutes
U+FFFD — so `internal/wtf8` encodes them in WTF-8. Well-formed text is
bit-identical to UTF-8.

**The regexp engine backtracks, because it has to.** Go's `regexp` is RE2, which
buys linear time by refusing backreferences, lookahead and lookbehind — exactly
what JavaScript requires. Backtracking brings an exponential worst case, so the
matcher gives up after a step budget rather than letting a hostile pattern stall
the host.

**Generators save their frame rather than running on a goroutine.** A goroutine
per generator is simpler but leaks one for every generator never exhausted.
Saving the frame works because `yield` is only valid inside the generator's own
body, so at suspension its frame is the top of the stack.

**Promise reactions never run synchronously.** Settling queues them; the queue
drains between turns. That ordering guarantee is the point of the design.

**The Array methods read through the property protocol, not the element
slice.** Nearly all of them are generic — `Array.prototype.map.call(arguments,
f)` is supposed to work — and a hole has to fall through to the prototype while
an index redefined as an accessor has to be called. There is a fast path for the
case that dominates, a dense array whose element really is there: such an
element shadows anything on the prototype and cannot be an accessor, so taking
it directly is not observable.

**An arrow function captures its surroundings when the closure is made.** It has
no `this`, `new.target`, `super` or `arguments` of its own, so they are read
from the creating frame and the arrow ignores whatever its own call supplies.
Nesting needs no extra work: an arrow created inside another has already
inherited them.

**The compiler knows whether a value is wanted.** A statement's expression
leaves a value the statement would then discard, and in a loop body that is an
instruction an iteration: `t += x` stores into a local and keeps a copy to
drop, `i++` keeps the value it had before, `o.x = v` carries the value back out
past the store. Each is compiled without that, and a comparison a branch tests
directly becomes one instruction rather than two. A counted loop of the kind
every program contains lost a fifth of its instructions to this.

**Functions run as register code.** Each function is compiled from its syntax
tree to instructions that name registers, three-address code with no operand
stack, run by an interpreter whose handlers are machine code generated for
amd64 and arm64, each ending in its own dispatch, and Go functions elsewhere;
the JIT compiles the same instructions on the same frames. In Go a dispatch
costs several times what it does in a C or generated interpreter, so the
design spends its effort on fewer dispatches and cheaper ones. See
[the register interpreter](register-interpreter.md). An exception is an
error value returned, never a Go panic, and a table of the function's
handlers says where it resumes.

The front end compiles each function to register code alone: a walk of the
AST resolves its scopes and records them, and the register compiler
compiles the AST with that record, a function at its first call, as V8
compiles lazily.

**An object is allocated the size it is about to be.** An object literal says
how many properties it will be given, a constructor's body is walked for the
ones it assigns to `this` -- so the properties' slots travel in the object's
own allocation rather than being a second one -- and an array literal knows its
length, so its element storage is made once, at that size. A closure is one
object in the engine's heap, with the bindings it captures in it; what is the
same for every function made by the same code -- its name, its length, the code
itself -- they share, until a script changes it for one of them.
