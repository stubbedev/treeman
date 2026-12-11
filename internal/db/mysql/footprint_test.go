package mysql

import "testing"

func TestDictionaryStrainedPastTheTableLimitOrWhenItOutgrowsTheBufferPool(t *testing.T) {
	const pool = 128 << 20
	for _, tc := range []struct {
		name string
		dict Dictionary
		want bool
	}{
		{"small server", Dictionary{BaseTables: 36_000, FileBytes: 400 << 20, BufferPoolBytes: pool}, false},
		{"at the table limit", Dictionary{BaseTables: 100_000, FileBytes: pool, BufferPoolBytes: pool}, false},
		{"past the table limit", Dictionary{BaseTables: 100_001, FileBytes: pool, BufferPoolBytes: pool}, true},
		{"dictionary eight times the pool", Dictionary{BaseTables: 1_000, FileBytes: 8 * pool, BufferPoolBytes: pool}, false},
		{"dictionary past eight times the pool", Dictionary{BaseTables: 1_000, FileBytes: 8*pool + 1, BufferPoolBytes: pool}, true},
	} {
		if got := tc.dict.Strained(); got != tc.want {
			t.Errorf("%s: %+v strained = %v, want %v", tc.name, tc.dict, got, tc.want)
		}
	}
}
