# AGENTS.md for the WebAssembly engine

This file applies under `wasm/`, together with the repository's
[AGENTS.md](../AGENTS.md), whose "WebAssembly" section has the rules that
cross the two engines. [docs/wasm.md](../docs/wasm.md) describes the
engine and its packages, and under "Conformance" the suites' checkouts and
the commands named below. [internal/jit/README.md](internal/jit/README.md)
is the engine's JIT's design, which a design change updates in the same
commit.

## Rules

- What a module is told is V8 14.6's (Node 26's; `node -p
  process.versions.v8`), word for word: decoder and validator errors in V8's
  order of checks and at its offsets, link errors, trap messages, and the
  namespace's errors with their prefixes. Port a message or check from that
  V8's source (the decoder from `src/wasm/module-decoder-impl.h` and
  `function-body-decoder-impl.h`, traps from `src/common/message-template.h`,
  the namespace from `src/wasm/wasm-js.cc`), not from memory or another
  engine, and confirm it with the Node comparisons. A limit Node's V8 has and
  the interface does not is `V8Limits` against `JSAPILimits`, chosen by
  `WithNodeQuirks`, both answers tested and a line in the option's
  documentation. A sparse checkout of V8 (32 MB):

  ```sh
  git clone --depth 1 --branch 14.6.202.34 --filter=blob:none --sparse \
    https://chromium.googlesource.com/v8/v8.git /tmp/v8
  git -C /tmp/v8 sparse-checkout set src/common src/wasm test/mjsunit/wasm
  ```

- Code comments say what the code does and why in its own terms, not by
  comparison with V8 or another engine ("as V8 does"); that V8 is the
  reference belongs in docs/wasm.md and the tests comparing with Node, which
  may name a known difference with why. The decoder's BSD attribution, which
  V8's license requires, stays.
- The JIT's frames are the interpreter's (`internal/engine/compile.go`;
  slots, bounds and the i32/f32 upper-half rule in
  [internal/engine/README.md](internal/engine/README.md)), calls cross the
  tiers both ways, and native code resumes after any exit: a change to the
  interpreter's frames, call path or poll changes the JIT's too. Native
  code computes the interpreter's results bit for bit where the
  specification fixes them, on each architecture (`TestJITFloatBits`,
  `TestJITDifferential`).
- Native code keeps references only in Go memory the collector sees
  (frames' reference slots, tables, globals), never in a register across an
  exit, and stores every pointer word through the write barrier's routine
  while the collector marks (`jit.StoreRef`, built with the JavaScript JIT;
  the flag at `jit.WriteBarrier`), never leaving native code for the
  marking's sake (internal/jit/README.md, "References and the collector").
  Like all of the repository's internal/jit native code, it never moves SP,
  writes the registers Go keeps, executes a call instruction or is a safe
  point: loops and calls count toward the poll.
- The interpreter runs register code (internal/engine/README.md), on
  native handlers on amd64 and arm64 (`WASM_NONATIVE=1`: the Go table).
  These keep the JIT's execution boundary rules and store pointers only
  through `wasmNativeStoreRef`, under the marking rule above
  (`TestNativeRefsMarking` runs them with the flag set and clear).

## Generated files

Never edit these by hand; run generators from the repository root.

- Register code, in `wasm/internal/engine`: `reg_num_gen.go` and
  `internal/regdef/num_gen.go` (`internal/numgen`), `reg_simd_gen.go`,
  `simd_lanes_gen.go` and `internal/regdef/simd_gen.go`
  (`internal/simdgen`), `native_handlers_{amd64,arm64}.s`
  (`internal/nativegen`). After changing a generator,
  `go generate ./wasm/internal/engine` (`TestNumericGenerated`,
  `TestSIMDGenerated`, `TestNativeGenerated`; not under `-short`).
- Opcodes: `wasm/internal/opcode/tables.go`, from V8's
  `src/wasm/wasm-opcodes.h` (the checkout above). No test regenerates it;
  regenerate it when the V8 Node ships changes, through a temporary file so
  that a failed run cannot truncate it:

  ```sh
  generated=$(mktemp /tmp/wasm-opcodes.XXXXXX.go)
  go run ./wasm/internal/opcode/internal/opgen /path/to/v8/src/wasm/wasm-opcodes.h > "$generated" && \
    mv "$generated" wasm/internal/opcode/tables.go
  ```

## Checks

Commands are in docs/wasm.md, "Conformance". Every spec assertion passes
(`TestSpec`: `spec: 65824 of 65824 assertions passed` at the pinned
commits); less is a regression, never a new expectation.

- A change to the engine, interpreter or decoder: the packages' tests with
  and without `-tags quickjs_jit`, vet on 386, and the spec scripts (with
  `wast`) interpreted and on 386.
- To the interpreter: also the spec with `WASM_REG_VERIFY=1` and the
  register tests, held to `testdata/reg.golden`, which
  `WASM_REG_GOLDEN=update` rewrites from the Go table only where a test's
  calls change. To the native handlers: `TestNativeMatchesGoTable`,
  `TestNativeCalls` and the spec with them on and off.
- To the JIT or anything native code meets (frames, calls, polls,
  memories, traps): the spec and the engine's tests with `WASM_JIT=eager`
  and `osr`, `TestJITDifferential`, the encoders' tests and vet for darwin
  and linux arm64. The eager run logs refusals by reason; a new one is a
  regression. Run arm64's backend under qemu before CI's `wasm-spec` job
  does. To what native code stores: the spec with
  `WASM_JIT_BARRIER=clobber`.
- To a message, check, limit or the namespace: the comparisons with Node 26
  (`node` on `PATH`; each test fails on a difference it does not list with
  why) and the JavaScript API tests. To the decoder: also the mutated
  corpus (`QUICKJS_WASM_MUTATIONS=15000 QUICKJS_WASM_SEED=2`).
  `TestHandCases` checks the hand-written cases against
  `testdata/hand.golden`, which the comparison rewrites from Node's
  verdicts with `QUICKJS_WASM_UPDATE_GOLDEN=1`.
- To WASI: wasi-testsuite on Linux (`WASI_TESTSUITE_DIR`), where all 72
  pass.
