# Run by stepcount in gdb: runs to an address, steps from there until it has
# been reached again a number of times, and writes each function's count of
# instructions and of 64-byte lines of code.
import collections
import os

import gdb

for command in (
    "set pagination off",
    "set confirm off",
    # Go's names are not C++'s: runtime.(*mheap).initSpan would come out as
    # runtime.(*mheap)[initSpan].
    "set print demangle off",
    # The Go runtime's own signals: it preempts with the one and makes
    # panics of the other.
    "handle SIGURG nostop noprint pass",
    "handle SIGSEGV nostop noprint pass",
):
    gdb.execute(command, to_string=True)
start = int(os.environ["STEPCOUNT_AT"], 16)
turns = int(os.environ["STEPCOUNT_TURNS"])
stop = gdb.Breakpoint("*%d" % start)
stop.ignore_count = int(os.environ["STEPCOUNT_SKIP"])
gdb.execute("run", to_string=True)
if not gdb.selected_thread():
    raise gdb.GdbError("the program ended before the arrivals to skip were over")
if int(gdb.parse_and_eval("$pc")) != start:
    raise gdb.GdbError("the program stopped elsewhere than at the function")
stop.enabled = False
gdb.execute("set scheduler-locking on")

names, steps, lines = {}, collections.Counter(), collections.defaultdict(set)
pc = start
while turns:
    name = names.get(pc)
    if name is None:
        said = gdb.execute("info symbol %d" % pc, to_string=True)
        if said.startswith("No symbol"):
            name = "(no symbol)"
        else:
            name = said.split(" in section ")[0].split(" + ")[0].strip()
        names[pc] = name
    steps[name] += 1
    lines[name].add(pc >> 6)
    gdb.execute("stepi", to_string=True)
    if not gdb.selected_thread():
        raise gdb.GdbError("the program ended before the turns were over")
    pc = int(gdb.parse_and_eval("$pc"))
    if pc == start:
        turns -= 1
with open(os.environ["STEPCOUNT_OUT"], "w") as out:
    for name, n in steps.most_common():
        out.write("%d %d %s\n" % (n, len(lines[name]), name))
gdb.execute("kill", to_string=True)
