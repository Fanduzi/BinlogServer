package config

import (
	"fmt"
	"strings"
	"time"

	"binlog_server/internal/ownership"
)

func validateClusterStorage(mode string) error {
	switch strings.ToLower(strings.TrimSpace(mode)) {
	case "", "per_node", "shared":
		return nil
	default:
		return fmt.Errorf("cluster.storage must be per_node or shared, got %q", mode)
	}
}

func validateOwnershipBounds(cfg Config) error {
	if cfg.Health.RefusalRetryCapSec < 0 {
		return fmt.Errorf("health.refusal_retry_cap_sec must not be negative, got %d", cfg.Health.RefusalRetryCapSec)
	}
	p := ownership.Params{
		LeaseTTL:        time.Duration(cfg.Cluster.LeaseTTLSec) * time.Second,
		Sweep:           time.Duration(cfg.Health.SweepIntervalSec) * time.Second,
		ClaimInterval:   2 * time.Second,
		NodeGoneAfter:   time.Duration(cfg.Health.NodeGoneAfterSec) * time.Second,
		RefusalRetryCap: time.Duration(cfg.Health.RefusalRetryCapSec) * time.Second,
	}
	if ownership.NodeGoneRejectsStart(p) {
		return fmt.Errorf("health.node_gone_after_sec %d is below lease_ttl + 2×sweep", cfg.Health.NodeGoneAfterSec)
	}
	if ownership.RefusalCapRejectsStart(p) {
		return fmt.Errorf("health.refusal_retry_cap_sec must not be negative")
	}
	return nil
}
