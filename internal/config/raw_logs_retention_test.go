package config

import (
	"os"
	"path/filepath"
	"testing"
)

// Raw usage logs are kept for good unless a retention is set: the default
// is 0, not the 365 the setting used to show while nothing enforced it. The
// directory the rows of a dropped month are exported to has a default too.
func TestLoad_Defaults_RawLogRetention(t *testing.T) {
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "config.yaml")
	if err := os.WriteFile(cfgPath, []byte(""), 0o644); err != nil {
		t.Fatal(err)
	}
	cfg, err := Load(dir)
	if err != nil {
		t.Fatalf("Load() error = %v", err)
	}
	if cfg.DataLens.Retention.RawLogsDays != 0 {
		t.Errorf("datalens.retention.raw_logs_days defaults to %d, want 0 (keep the rows for good)", cfg.DataLens.Retention.RawLogsDays)
	}
	if cfg.DataLens.Retention.ExportDir != "data/usage-export" {
		t.Errorf("datalens.retention.export_dir defaults to %q, want data/usage-export", cfg.DataLens.Retention.ExportDir)
	}
}
