package migrate

import (
	"testing"

	"github.com/stretchr/testify/require"
)

// The count of a table includes the tables below it, as count(*) reports it, and
// every stored table is read exactly once.
func TestCountTables_includesPartitionsAndChildren(t *testing.T) {
	listed := []listedTable{
		{OID: 1, Schema: "public", Name: "events", Partitioned: true, Children: []uint32{2, 3}},
		{OID: 2, Schema: "public", Name: "events_a"},
		{OID: 3, Schema: "public", Name: "events_b", Partitioned: true, Children: []uint32{4}},
		{OID: 4, Schema: "public", Name: "events_b1"},
		{OID: 5, Schema: "shop", Name: "base", Children: []uint32{6, 7}},
		{OID: 6, Schema: "shop", Name: "left", Children: []uint32{8}},
		{OID: 7, Schema: "shop", Name: "right", Children: []uint32{8, 99}}, // 99: not listed
		{OID: 8, Schema: "shop", Name: "both"},
	}
	stored := map[uint32]int64{2: 10, 4: 5, 5: 1, 6: 2, 7: 4, 8: 8}
	reads := map[uint32]int{}
	counts, err := countTables(listed, func(l listedTable) (int64, error) {
		reads[l.OID]++
		return stored[l.OID], nil
	})
	require.NoError(t, err)
	require.Equal(t, map[TableKey]int64{
		{"public", "events"}: 15, {"public", "events_a"}: 10, {"public", "events_b"}: 5, {"public", "events_b1"}: 5,
		{"shop", "base"}: 15, {"shop", "left"}: 10, {"shop", "right"}: 12, {"shop", "both"}: 8,
	}, counts)
	require.Equal(t, map[uint32]int{2: 1, 4: 1, 5: 1, 6: 1, 7: 1, 8: 1}, reads)
}
