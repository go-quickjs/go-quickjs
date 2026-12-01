#!/usr/bin/env bash
# lanes.sh NAME SCRIPT [NAME SCRIPT]... runs each lane's script -- bash
# whose commands run one after another and stop at the first that fails
# (bash -e, pipefail) -- all the lanes at once, each lane's output to a file.
# Once every lane has ended it prints each lane's output in full, with its
# exit status and how long it took, and fails if any lane failed; cancelled
# at the job's timeout, it prints the lanes' output so far. With
# LANES_SERIAL set the lanes run one after another instead, for a runner
# one lane's CPUs or memory fill.
set -u

dir=${RUNNER_TEMP:-${TMPDIR:-/tmp}}/lanes.$$
mkdir -p "$dir"
names=() pids=()
n=0

# run runs lane n's script, its output to n.log, and writes its exit status
# and its seconds to n.end.
run() {
	local start=$SECONDS code=0
	bash -e -o pipefail -c "$1" >"$dir/$n.log" 2>&1 || code=$?
	echo "$code $((SECONDS - start))" >"$dir/$n.end"
	return "$code"
}

show() {
	for i in "${!names[@]}"; do
		local end="running"
		if [ -f "$dir/$i.end" ]; then
			read -r code secs <"$dir/$i.end"
			end="exit $code, $secs seconds"
		fi
		echo "=== ${names[$i]}: $end"
		cat "$dir/$i.log"
	done
}

trap 'show; exit 1' INT TERM
while [ $# -ge 2 ]; do
	names[n]=$1
	if [ -n "${LANES_SERIAL:-}" ]; then
		run "$2" || true
	else
		run "$2" &
		pids[n]=$!
	fi
	n=$((n + 1))
	shift 2
done
wait ${pids[@]+"${pids[@]}"}
trap - INT TERM
show
failed=0
for i in "${!names[@]}"; do
	read -r code _ <"$dir/$i.end" || code=1
	[ "$code" -eq 0 ] || failed=1
done
exit $failed
