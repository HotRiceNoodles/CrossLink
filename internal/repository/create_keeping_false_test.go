package repository

import (
	"context"
	"testing"

	sqlite "github.com/glebarez/sqlite"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

type keepFalseRow struct {
	ID      int64  `gorm:"primaryKey"`
	Name    string `gorm:"size:32;not null;uniqueIndex"`
	Enabled bool   `gorm:"not null;default:true"`
	Auto    bool   `gorm:"column:auto_create;not null;default:true"`
}

func (keepFalseRow) TableName() string { return "keep_false_rows" }

func setupCreateKeepingFalseDB(t *testing.T) *gorm.DB {
	t.Helper()
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
	require.NoError(t, err)
	require.NoError(t, db.AutoMigrate(&keepFalseRow{}))
	return db
}

func storedKeepFalseRow(t *testing.T, db *gorm.DB, id int64) keepFalseRow {
	t.Helper()
	var row keepFalseRow
	require.NoError(t, db.First(&row, id).Error)
	return row
}

func TestCreateKeepingFalse(t *testing.T) {
	ctx := context.Background()

	t.Run("what the helper is up against: Create turns a false into the default", func(t *testing.T) {
		db := setupCreateKeepingFalseDB(t)
		row := keepFalseRow{Name: "plain", Enabled: false}
		require.NoError(t, db.Create(&row).Error)
		stored := storedKeepFalseRow(t, db, row.ID)
		assert.True(t, stored.Enabled, "stored value")
		assert.True(t, row.Enabled, "value left in the struct")
	})

	t.Run("false is kept in every named column, in the row and in the struct", func(t *testing.T) {
		db := setupCreateKeepingFalseDB(t)
		row := keepFalseRow{Name: "off", Enabled: false, Auto: false}
		require.NoError(t, CreateKeepingFalse(db.WithContext(ctx), &row, "enabled", "auto_create"))
		stored := storedKeepFalseRow(t, db, row.ID)
		assert.False(t, stored.Enabled)
		assert.False(t, stored.Auto)
		assert.False(t, row.Enabled)
		assert.False(t, row.Auto)
	})

	t.Run("true and a column left alone keep the default", func(t *testing.T) {
		db := setupCreateKeepingFalseDB(t)
		row := keepFalseRow{Name: "on", Enabled: true, Auto: false}
		require.NoError(t, CreateKeepingFalse(db, &row, "enabled", "auto_create"))
		stored := storedKeepFalseRow(t, db, row.ID)
		assert.True(t, stored.Enabled)
		assert.False(t, stored.Auto)
		assert.True(t, row.Enabled)
	})

	t.Run("only the named columns are kept", func(t *testing.T) {
		db := setupCreateKeepingFalseDB(t)
		row := keepFalseRow{Name: "partly", Enabled: false, Auto: false}
		require.NoError(t, CreateKeepingFalse(db, &row, "enabled"))
		stored := storedKeepFalseRow(t, db, row.ID)
		assert.False(t, stored.Enabled)
		assert.True(t, stored.Auto, "not named: the default, as before")
	})

	t.Run("a failed insert leaves no row", func(t *testing.T) {
		db := setupCreateKeepingFalseDB(t)
		require.NoError(t, db.Create(&keepFalseRow{Name: "taken"}).Error)
		row := keepFalseRow{Name: "taken", Enabled: false} // name is unique
		require.Error(t, CreateKeepingFalse(db, &row, "enabled"))
		var n int64
		require.NoError(t, db.Model(&keepFalseRow{}).Count(&n).Error)
		assert.Equal(t, int64(1), n, "only the row from before")
	})

	t.Run("a column the row does not have is refused before anything is written", func(t *testing.T) {
		db := setupCreateKeepingFalseDB(t)
		row := keepFalseRow{Name: "typo", Enabled: false}
		err := CreateKeepingFalse(db, &row, "enabledd")
		require.Error(t, err)
		assert.Contains(t, err.Error(), `"enabledd"`)
		var n int64
		require.NoError(t, db.Model(&keepFalseRow{}).Count(&n).Error)
		assert.Zero(t, n)
	})
}
