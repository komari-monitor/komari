package tasks

// Sorts ping records by time without swapping 640-byte records.
// Function index: L15 sortPingRecordsByTime.

import (
	"slices"

	"github.com/komari-monitor/komari/database/models"
)

// sortPingRecordsByTime orders recs by Time in place, keeping the original order
// of equal timestamps. It sorts an index instead of swapping whole records,
// then applies the permutation with one move per record.
func sortPingRecordsByTime(recs []models.PingRecord) {
	idx := make([]int, len(recs))
	for i := range idx {
		idx[i] = i
	}
	slices.SortFunc(idx, func(a, b int) int {
		if c := recs[a].Time.Compare(recs[b].Time); c != 0 {
			return c
		}
		return a - b
	})
	for i := range idx {
		if idx[i] < 0 {
			continue
		}
		j, tmp := i, recs[i]
		for {
			k := idx[j]
			idx[j] = -1
			if k == i {
				break
			}
			recs[j] = recs[k]
			j = k
		}
		recs[j] = tmp
	}
}
