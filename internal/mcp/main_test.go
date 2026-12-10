package mcp

import (
	"os"
	"testing"
)

func TestDefaultOffFeatures_OffUnlessEnabled(t *testing.T) {
	t.Setenv("DEFN_ENABLE", "")
	t.Setenv("DEFN_STRIP", "")
	for _, f := range []string{"starter-bundle", "dedup", "circuit-breaker"} {
		if !stripped(f) {
			t.Errorf("%s must be off by default", f)
		}
	}
	if stripped("related-footer") {
		t.Error("related-footer is on by default; only DEFN_STRIP turns it off")
	}
	t.Setenv("DEFN_ENABLE", "dedup")
	if stripped("dedup") || !stripped("starter-bundle") {
		t.Error("DEFN_ENABLE=dedup must enable exactly dedup")
	}
	t.Setenv("DEFN_STRIP", "dedup")
	if !stripped("dedup") {
		t.Error("DEFN_STRIP wins over DEFN_ENABLE")
	}
}

// TestMain turns the default-off response features back on for this
// package's tests, so the many existing tests of the starter bundle,
// dedup and circuit breaker keep exercising them. Their default-off
// state is pinned separately by TestDefaultOffFeatures_OffUnlessEnabled.
func TestMain(m *testing.M) {
	if os.Getenv("DEFN_ENABLE") == "" {
		os.Setenv("DEFN_ENABLE", "starter-bundle,dedup,circuit-breaker")
	}
	os.Exit(m.Run())
}
