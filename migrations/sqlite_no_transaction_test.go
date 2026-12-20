package migrations_test

import (
	"io/fs"
	"regexp"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/kalbasit/ncps/migrations"
)

var pragmaForeignKeysOff = regexp.MustCompile(`(?im)^\s*PRAGMA\s+foreign_keys\s*=\s*(off|0|false)\s*;`)

// TestSQLiteForeignKeysOffRequiresNoTransaction guards against GitHub
// issue #1562. SQLite ignores `PRAGMA foreign_keys` inside a
// transaction, and goose wraps every migration in one unless it carries
// `-- +goose NO TRANSACTION`. A table rebuild (create, copy, DROP,
// rename) that relies on the PRAGMA would then run with foreign keys ON,
// and its DROP TABLE would cascade-delete every child row.
func TestSQLiteForeignKeysOffRequiresNoTransaction(t *testing.T) {
	t.Parallel()

	sub, err := fs.Sub(migrations.FS, "sqlite")
	require.NoError(t, err)

	files, err := fs.Glob(sub, "*.sql")
	require.NoError(t, err)
	require.NotEmpty(t, files)

	for _, f := range files {
		body, err := fs.ReadFile(sub, f)
		require.NoError(t, err)

		up, _, _ := strings.Cut(string(body), "-- +goose Down")
		if !pragmaForeignKeysOff.MatchString(up) {
			continue
		}

		assert.Containsf(t, up, "-- +goose NO TRANSACTION",
			"sqlite/%s sets PRAGMA foreign_keys = off but runs inside a transaction, "+
				"where SQLite ignores the PRAGMA; add `-- +goose NO TRANSACTION`", f)
	}
}
