package replication

// maxRetentionNotedEntries bounds in-memory retention deduplication maps so
// high-TPS runs rotating tens of thousands of segments per day do not grow
// heap memory without bound.
const maxRetentionNotedEntries = 16384

func putBoundedSet(m *map[string]struct{}, key string) {
	if *m == nil || len(*m) >= maxRetentionNotedEntries {
		*m = make(map[string]struct{}, 64)
	}
	(*m)[key] = struct{}{}
}
