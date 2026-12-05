package secret_test

import (
	"testing"
	"time"

	"github.com/crosslink/internal/model"
	"github.com/crosslink/internal/secret"
	sqlite "github.com/glebarez/sqlite"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

func settingsDB(t *testing.T, rows ...model.SystemSetting) *gorm.DB {
	t.Helper()
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	if err := db.AutoMigrate(&model.SystemSetting{}); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	for _, row := range rows {
		if err := db.Create(&row).Error; err != nil {
			t.Fatalf("seed %s: %v", row.Key, err)
		}
	}
	return db
}

func settings(t *testing.T, db *gorm.DB) map[string]string {
	t.Helper()
	var rows []model.SystemSetting
	if err := db.Find(&rows).Error; err != nil {
		t.Fatalf("read settings: %v", err)
	}
	out := map[string]string{}
	for _, row := range rows {
		out[row.Key] = row.Value
	}
	return out
}

// The database loses a key only when the configuration provably holds the same one. Anything
// else stays: removing it would cost a key nobody has elsewhere.
func TestReleaseDBKeyCopyRemovesOnlyWhatTheConfigurationHolds(t *testing.T) {
	db := settingsDB(t,
		model.SystemSetting{Key: secret.KeyEncryption, Value: keyOf(0xAA)},
		model.SystemSetting{Key: secret.KeyEncryptionPrevious, Value: keyOf(0xEE)},
		model.SystemSetting{Key: "billing_currency", Value: "CNY"},
	)

	// the configuration names the active key only
	active, retired, err := secret.ReleaseDBKeyCopy(db, keyOf(0xAA), "")
	if err != nil || !active || retired {
		t.Fatalf("release: active=%v retired=%v err=%v", active, retired, err)
	}
	left := settings(t, db)
	if _, ok := left[secret.KeyEncryption]; ok {
		t.Error("the active key is still in the database although the configuration holds it")
	}
	if left[secret.KeyEncryptionPrevious] != keyOf(0xEE) {
		t.Errorf("the retired key was removed without the configuration naming it: %v", left)
	}
	if left["billing_currency"] != "CNY" {
		t.Errorf("an unrelated setting changed: %v", left)
	}

	// the configuration names the retired key too
	active, retired, err = secret.ReleaseDBKeyCopy(db, keyOf(0xAA), keyOf(0xEE))
	if err != nil || active || !retired {
		t.Fatalf("release: active=%v retired=%v err=%v", active, retired, err)
	}
	if left = settings(t, db); len(left) != 1 || left["billing_currency"] != "CNY" {
		t.Errorf("settings after the release: %v", left)
	}
}

func TestReleaseDBKeyCopyLeavesAKeyTheConfigurationNamesDifferently(t *testing.T) {
	db := settingsDB(t, model.SystemSetting{Key: secret.KeyEncryption, Value: keyOf(0xAA)})

	// a different key in the configuration, and no key at all: both leave the row alone
	for _, cfgKey := range []string{keyOf(0xBB), ""} {
		active, retired, err := secret.ReleaseDBKeyCopy(db, cfgKey, "")
		if err != nil || active || retired {
			t.Fatalf("release with a configuration key of %d characters: active=%v retired=%v err=%v", len(cfgKey), active, retired, err)
		}
		if got := setting(t, db, secret.KeyEncryption); got != keyOf(0xAA) {
			t.Errorf("the key row changed to %q", got)
		}
	}
}

func TestDescribeKeyNamesWhereTheKeyComesFrom(t *testing.T) {
	none := secret.DescribeKey(settingsDB(t), "", "", "")
	if none.Source != secret.KeySourceNone || none.DatabaseCopy || none.PreviousSource != "" || none.LastRotatedAt != nil {
		t.Errorf("no key: %+v", none)
	}

	// the key is in the configuration only
	env := secret.DescribeKey(settingsDB(t), keyOf(0xAA), "", keyOf(0xAA))
	if env.Source != secret.KeySourceEnvironment || env.DatabaseCopy || env.PreviousSource != "" {
		t.Errorf("key in the configuration: %+v", env)
	}
	// the configuration also names the key the last rotation retired
	envPrev := secret.DescribeKey(settingsDB(t), keyOf(0xBB), keyOf(0xAA), keyOf(0xBB))
	if envPrev.PreviousSource != secret.KeySourceEnvironment {
		t.Errorf("PreviousSource = %q, want the configuration", envPrev.PreviousSource)
	}

	// a row in the database wins over the configuration, and says so
	db := settingsDB(t,
		model.SystemSetting{Key: secret.KeyEncryption, Value: keyOf(0xAA)},
		model.SystemSetting{Key: secret.KeyEncryptionPrevious, Value: keyOf(0xEE)},
		model.SystemSetting{Key: secret.KeyEncryptionRotatedAt, Value: "2026-12-04T00:00:00Z"},
	)
	stored := secret.DescribeKey(db, keyOf(0xBB), keyOf(0xFF), keyOf(0xAA))
	if stored.Source != secret.KeySourceDatabase || !stored.DatabaseCopy {
		t.Errorf("key recorded in the database: %+v", stored)
	}
	if stored.PreviousSource != secret.KeySourceDatabase {
		t.Errorf("PreviousSource = %q, want the database", stored.PreviousSource)
	}
	want := time.Date(2026, 12, 4, 0, 0, 0, 0, time.UTC)
	if stored.LastRotatedAt == nil || !stored.LastRotatedAt.Equal(want) {
		t.Errorf("LastRotatedAt = %v, want %v", stored.LastRotatedAt, want)
	}

	// the configuration holding the very key the row holds does not hide the row: startup removes
	// it, and until then it is a copy worth naming
	same := secret.DescribeKey(db, keyOf(0xAA), "", keyOf(0xAA))
	if !same.DatabaseCopy || same.Source != secret.KeySourceDatabase {
		t.Errorf("a row that matches the configuration: %+v", same)
	}
}
