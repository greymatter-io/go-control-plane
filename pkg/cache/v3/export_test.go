package cache

// DeltaFastPathHits returns how many times the delta watches of the cache took the ACK
// fast path and the update fast path.
func DeltaFastPathHits(c SnapshotCache) (ack, update int64) {
	cache := c.(*snapshotCache)
	return cache.deltaACKFastPath.Load(), cache.deltaUpdateFastPath.Load()
}
