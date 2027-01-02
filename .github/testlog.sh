#!/usr/bin/env bash
# go test -v ... 2>&1 | bash .github/testlog.sh LOG PATTERN
#
# Keeps all that go test prints in LOG and prints the lines PATTERN matches, as
# `tee LOG | grep -E PATTERN` does, whose status is its own. Where a test has
# failed it then prints what the failed tests said, the last lines of each, and
# the head of the first panic or race: a job's page is read without its files.
set -o pipefail
log=$1 pattern=$2
tee "$log" | grep -E "$pattern"
status=$?
grep -qE '^ *--- FAIL: |^(panic|fatal error|unexpected fault|SIG[A-Z]+): |^WARNING: DATA RACE|^FAIL' "$log" || exit $status
echo "=== what failed, from $log"
# A line belongs to the test that the last === or --- line before it names.
said=$(awk -v most=60 '
	{ sub(/\r$/, "") }
	FNR == 1 { pass++ }
	/^=== / { name = $3 }
	/^ *--- (PASS|FAIL|SKIP): / { name = $3 }
	pass == 1 {
		if ($0 ~ /^ *--- FAIL: /) { failed[$3] = 1 }
		else if ($0 !~ /^=== /) { lines[name]++ }
		next
	}
	/^(panic|fatal error|unexpected fault|SIG[A-Z]+): |^WARNING: DATA RACE/ && !crash { crash = FNR }
	crash && FNR < crash + most { print; next }
	/^ *--- FAIL: / { print; next }
	/^=== / || /^ *--- (PASS|SKIP): / { next }
	name in failed {
		n = ++seen[name]
		if (n == 1 && lines[name] > most) { print "    ... " lines[name] - most " lines before" }
		if (n > lines[name] - most) { print }
	}
' "$log" "$log" | head -n 400)
# Where no test is named, as by a build that fails, it is at the log's end.
echo "${said:-$(tail -n 60 "$log")}"
exit $status
