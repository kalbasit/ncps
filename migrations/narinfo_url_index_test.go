package migrations_test

import (
	"database/sql"
	"io/fs"
	"path/filepath"
	"strings"
	"testing"

	"github.com/pressly/goose/v3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/kalbasit/ncps/migrations"

	_ "github.com/mattn/go-sqlite3"
)

// TestSQLiteNarInfoURLLookupUsesIndex guards GitHub issue #1546: the
// reverse lookup from a NAR URL to its narinfo (`WHERE url = ?`) must use
// an index instead of scanning the whole narinfos table.
func TestSQLiteNarInfoURLLookupUsesIndex(t *testing.T) {
	t.Parallel()

	db, err := sql.Open("sqlite3", "file:"+filepath.Join(t.TempDir(), "db.sqlite")+"?_fk=1")
	require.NoError(t, err)
	t.Cleanup(func() { db.Close() })

	sub, err := fs.Sub(migrations.FS, "sqlite")
	require.NoError(t, err)

	provider, err := goose.NewProvider(goose.DialectSQLite3, db, sub, goose.WithTableName("schema_migrations"))
	require.NoError(t, err)

	_, err = provider.Up(t.Context())
	require.NoError(t, err)

	rows, err := db.QueryContext(t.Context(),
		"EXPLAIN QUERY PLAN SELECT * FROM narinfos WHERE url = ? LIMIT 1", "nar/abc.nar.xz")
	require.NoError(t, err)

	t.Cleanup(func() { rows.Close() })

	var plan []string

	for rows.Next() {
		var (
			id, parent, notused int
			detail              string
		)

		require.NoError(t, rows.Scan(&id, &parent, &notused, &detail))
		plan = append(plan, detail)
	}

	require.NoError(t, rows.Err())

	assert.Containsf(t, strings.Join(plan, "\n"), "INDEX narinfo_url ",
		"lookup by narinfos.url does not use the narinfo_url index; plan: %v", plan)
}
