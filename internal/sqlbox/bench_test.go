package sqlbox

import "testing"

// What a query costs beside its own work: the connection.
func BenchmarkSmallQuery(b *testing.B) {
	f := made(b, "CREATE TABLE t(a)", "INSERT INTO t VALUES (1)")
	for b.Loop() {
		rows(b, f, "[[1]]", "SELECT a FROM t")
	}
}
