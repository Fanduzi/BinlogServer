package meta

import (
	"strings"
	"testing"
)

func TestClaimSQLDoesNotReadWorkerRegistrations(t *testing.T) {
	for _, q := range []string{listTasksWithExpiredLeaseSQL, listStartingUnownedTaskSQL, listTaskIDsWithExpiredOwnerLeaseSQL} {
		if strings.Contains(strings.ToLower(q), "worker_registrations") {
			t.Fatalf("claim SQL reads worker_registrations:\n%s", q)
		}
	}
}

func TestFindingUpsertDoesNotLockTaskLeases(t *testing.T) {
	if strings.Contains(strings.ToLower(upsertFindingSQL), "task_leases") {
		t.Fatalf("finding upsert locks task_leases:\n%s", upsertFindingSQL)
	}
}
