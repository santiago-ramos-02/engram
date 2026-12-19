package layers

import "slices"

// rrfK is the reciprocal rank fusion constant. Ranks from the local store and
// the vendor server come from different indexes, so their scores are not
// comparable; fusing by rank is.
const rrfK = 60

// Fuse merges two ranked key lists by reciprocal rank fusion and returns at
// most limit keys (all of them when limit <= 0). A key in both lists is the
// same memory and adds both contributions. Equal scores go to the local list.
func Fuse(local, vendor []string, limit int) []string {
	type candidate struct {
		key        string
		score      float64
		localRank  int
		vendorRank int
	}
	const absent = int(^uint(0) >> 1)
	byKey := map[string]*candidate{}
	var order []*candidate
	add := func(keys []string, isLocal bool) {
		for i, key := range keys {
			c, ok := byKey[key]
			if !ok {
				c = &candidate{key: key, localRank: absent, vendorRank: absent}
				byKey[key] = c
				order = append(order, c)
			}
			rank := i + 1
			if isLocal && c.localRank == absent {
				c.localRank = rank
			} else if !isLocal && c.vendorRank == absent {
				c.vendorRank = rank
			} else {
				continue
			}
			c.score += 1 / float64(rrfK+rank)
		}
	}
	add(local, true)
	add(vendor, false)

	slices.SortStableFunc(order, func(a, b *candidate) int {
		switch {
		case a.score > b.score:
			return -1
		case a.score < b.score:
			return 1
		case a.localRank != b.localRank:
			return a.localRank - b.localRank
		default:
			return a.vendorRank - b.vendorRank
		}
	})
	if limit > 0 && len(order) > limit {
		order = order[:limit]
	}
	keys := make([]string, len(order))
	for i, c := range order {
		keys[i] = c.key
	}
	return keys
}
