package mysql

import (
	"strings"
	"testing"
)

func TestExactNameProbesLookUpEachNameByEquality(t *testing.T) {
	names := []string{"_tm_a_spare1", "_tm_a_spare2", "_tm_a_spare3"}
	query, args := exactNameProbes("information_schema.SCHEMATA", "SCHEMA_NAME", names)
	if got := strings.Count(query, "SCHEMA_NAME = ?"); got != len(names) {
		t.Errorf("query has %d equality probes for %d names: %s", got, len(names), query)
	}
	if strings.Contains(query, " IN ") || strings.Contains(query, "LIKE") {
		t.Errorf("query must not use IN or LIKE, which scan the dictionary view: %s", query)
	}
	if len(args) != 2*len(names) || args[0] != names[0] || args[1] != names[0] || args[5] != names[2] {
		t.Errorf("args = %v; want each name bound twice, in order", args)
	}
}
