package repository

import (
	"reflect"
	"testing"

	"github.com/glebarez/sqlite"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

// ProvideRepos has one production caller and the other tests build their own
// repositories, so a line dropped from this literal reaches production
// unchecked: without the usage log repository every proxied request's usage
// write panicked, and the spool replay then took the whole process down.
func TestProvideReposLeavesNoNilRepo(t *testing.T) {
	t.Parallel()
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
	require.NoError(t, err)

	repos := reflect.ValueOf(ProvideRepos(db)).Elem()
	var nilFields []string
	for i := 0; i < repos.NumField(); i++ {
		field := repos.Field(i)
		// DataLensStore waits for FullSetup, where the dialect is known.
		if repos.Type().Field(i).Name == "DataLensStore" {
			continue
		}
		switch field.Kind() {
		case reflect.Pointer, reflect.Interface, reflect.Map, reflect.Slice, reflect.Func:
			if field.IsNil() {
				nilFields = append(nilFields, repos.Type().Field(i).Name)
			}
		}
	}
	assert.Empty(t, nilFields, "repositories left nil by ProvideRepos")
}
