package sidecar

import "slices"

// RecentSettlements is a bounded replay window. Persist it alongside aggregate
// counters, under the same lock. Older hosts may omit the request ID.
type RecentSettlements []string

func (ids *RecentSettlements) SeenOrRemember(id string) bool {
	if id == "" {
		return false
	}
	if slices.Contains(*ids, id) {
		return true
	}
	const capacity = 2048
	if len(*ids) >= capacity {
		*ids = (*ids)[len(*ids)-capacity+1:]
	}
	*ids = append(*ids, id)
	return false
}
