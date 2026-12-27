#!/bin/sh
# measure.sh <folder>: measures collections of every size, three times over, and keeps in the folder rows.jsonl (what
# was measured) and measure.log. The tables of all runs are at the end of the log. internal/app/README.md says more.
set -u
[ $# -eq 1 ] && [ -d "$1" ] || { echo "usage: scripts/measure.sh <folder that is there>" >&2; exit 2; }
to=$(cd "$1" && pwd)
[ ! -e "$to/rows.jsonl" ] || { echo "$to/rows.jsonl is there: give a new folder" >&2; exit 2; }
cd "$(dirname "$0")/../internal/app" || exit 2
go test -c -tags=integration -o "$to/measure.test" . || exit 1
failed=0
for round in 1 2 3; do
	for plan in \
		384:1000,10000,100000 \
		768:1000,10000,50000,100000,200000 \
		1536:1000,10000,50000,100000,200000 \
		3072:1000,10000,100000 \
		1536:100000@1250,100000@5000,100000@20000,100000@20000@256,100000@20000@64; do
		echo "round $round, $plan, before: $(uptime)"
		MUNINN_MEASURE=$plan MUNINN_MEASURE_FILE=$to/rows.jsonl "$to/measure.test" -test.v -test.timeout 180m \
			-test.run '^TestMeasure_Collections$' || failed=1
		echo "round $round, $plan, after: $(uptime)"
	done
done >"$to/measure.log" 2>&1
echo "exit $failed" >>"$to/measure.log"
exit $failed
