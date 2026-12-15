package main

import (
	"path/filepath"
	"testing"
)

func TestSetupUsesExistingManagementPasswordAndDefaults(t *testing.T) {
	t.Setenv("MANAGEMENT_PASSWORD", "test-key")
	t.Setenv("CPA_QUOTA_PING_MANAGEMENT_KEY", "")
	var cfg config
	key, issue := cfg.setup()
	if issue != "" || key != "test-key" || cfg.ManagementURL != "http://127.0.0.1:8317" ||
		cfg.Model != "gpt-5.6-terra" || !filepath.IsAbs(cfg.StateFile) {
		t.Fatalf("unexpected setup configuration: %+v, issue: %s", cfg, issue)
	}
	t.Setenv("MANAGEMENT_PASSWORD", "")
	if _, issue := cfg.setup(); issue == "" {
		t.Fatal("missing setup reason when neither server key is set")
	}
}
