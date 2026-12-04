package cache

// DeltaResponsesFromDiff returns how many ACKs and how many updates the cache checked with
// a diff instead of a full comparison.
func DeltaResponsesFromDiff(c SnapshotCache) (ack, update int64) {
	cache := c.(*snapshotCache)
	return cache.deltaACKsFromDiff.Load(), cache.deltaUpdatesFromDiff.Load()
}
