package repository

import (
	"fmt"
	"reflect"

	"gorm.io/gorm"
	"gorm.io/gorm/schema"
)

// CreateKeepingFalse inserts row and keeps false in the bool columns named in cols.
//
// A bool column whose gorm tag says default:true (the database column is DEFAULT TRUE as well)
// gets the default whenever Create sees a zero value: GORM writes true into the row and back into
// the struct. A rule created disabled was stored, and reported back, as enabled. The columns are
// read before Create and restored after it, in one transaction, so nothing is left half done.
func CreateKeepingFalse(db *gorm.DB, row any, cols ...string) error {
	stmt := &gorm.Statement{DB: db}
	if err := stmt.Parse(row); err != nil {
		return err
	}
	value := reflect.ValueOf(row)
	type column struct {
		field  *schema.Field
		wanted bool
	}
	keep := make(map[string]column, len(cols)) // by column name
	for _, col := range cols {
		field := stmt.Schema.FieldsByDBName[col]
		if field == nil {
			return fmt.Errorf("%T has no column %q", row, col)
		}
		v, _ := field.ValueOf(db.Statement.Context, value)
		keep[col] = column{field: field, wanted: v == true}
	}
	return db.Transaction(func(tx *gorm.DB) error {
		if err := tx.Create(row).Error; err != nil {
			return err
		}
		for col, c := range keep {
			if c.wanted {
				continue
			}
			if err := tx.Model(row).UpdateColumn(col, false).Error; err != nil {
				return err
			}
			// Create already wrote its default into the struct; put the caller's value back.
			if err := c.field.Set(tx.Statement.Context, value, false); err != nil {
				return err
			}
		}
		return nil
	})
}
