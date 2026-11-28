package binlog

func goldenDamage(dir, checkpoint, start, flavor string) (StorageProblem, bool) {
	return LedgerAt(dir).Damage(checkpoint, start, flavor)
}

func goldenTail(dir string) (OpenTail, bool) { return LedgerAt(dir).Tail() }

func goldenUnion(flavor, seed string, tail OpenTail) string { return unionDurable(flavor, seed, tail) }
