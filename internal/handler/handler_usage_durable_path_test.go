package handler

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Every billing row built in this package goes through the durable path —
// submitUsageEntry or one of its wrappers: write-ahead log first, bounded
// workers, a bounded write, the emergency spool. A row written straight to
// the database is lost for good when that one write fails, while the
// supplier's bill and the budget's charge stand. This reads every source
// file of the package as it is compiled, so it holds for the files a build
// adds to the package as much as for these.
func TestHandlerBillingRowsTakeTheDurablePath(t *testing.T) {
	t.Parallel()
	files, err := filepath.Glob("*.go")
	require.NoError(t, err)
	require.NotEmpty(t, files)
	for _, name := range files {
		if strings.HasSuffix(name, "_test.go") {
			continue
		}
		src, err := os.ReadFile(name)
		require.NoError(t, err)
		for _, direct := range []string{"usageSvc.Log(", "usageSvc.LogChecked(", "UsageSvc.Log("} {
			assert.NotContains(t, string(src), direct,
				"%s writes a billing row straight to the database; submit it with submitUsageEntry", name)
		}
	}
}
