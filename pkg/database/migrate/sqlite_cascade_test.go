package migrate_test

import (
	"database/sql"
	"io/fs"
	"path/filepath"
	"strings"
	"testing"
	"testing/fstest"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/kalbasit/ncps/pkg/database"
	"github.com/kalbasit/ncps/pkg/database/migrate"
)

// sqliteSeededRows is what seedSQLiteChildRows inserts, per table.
//
//nolint:gochecknoglobals // read-only test fixture shared by the tests below
var sqliteSeededRows = map[string]int{
	"narinfos":           1,
	"narinfo_signatures": 2,
	"narinfo_references": 2,
	"nar_files":          1,
	"narinfo_nar_files":  1,
	"chunks":             1,
	"nar_file_chunks":    1,
}

// TestMigrateUpSQLitePreservesChildRows is the regression test for
// GitHub issue #1562. Several SQLite migrations rebuild `narinfos` and
// `nar_files` (create new table, copy, DROP, rename). If such a
// migration runs with foreign keys enforced, which is the case inside a
// goose transaction because SQLite ignores the migration's own
// `PRAGMA foreign_keys = off` there, the DROP TABLE fires every
// ON DELETE CASCADE and deletes the signatures, references and NAR links
// of every existing narinfo.
func TestMigrateUpSQLitePreservesChildRows(t *testing.T) {
	t.Parallel()

	db := openSQLiteLikeNcps(t)
	seedSQLiteChildRows(t, db)

	sub := mustSubFS(t, "sqlite")
	require.NoError(t, migrate.Up(t.Context(), migrate.Options{
		DB: db, Dialect: database.TypeSQLite, MigrationsFS: sub,
	}))

	assertVersionsAllApplied(t, db, database.TypeSQLite, sub)
	assertSQLiteSeededRows(t, db)
	assertSQLiteForeignKeysOn(t, db)
}

// TestMigrateUpSQLiteFailedRebuildIsRetryable fails a table-rebuild
// migration halfway (after `narinfos` was rebuilt and `nar_files` was
// dropped) and checks that the failure rolls back completely and that a
// second `migrate up` finishes the job.
func TestMigrateUpSQLiteFailedRebuildIsRetryable(t *testing.T) {
	t.Parallel()

	const (
		failingFile    = "20260605211804_add_dechunk_residue_flagged_at_to_nar_files.sql"
		failingVersion = "20260605211804"
		prevVersion    = "20260525175108"
	)

	db := openSQLiteLikeNcps(t)
	seedSQLiteChildRows(t, db)

	sub := mustSubFS(t, "sqlite")

	// Copy the real migrations, injecting a failing statement in the
	// middle of the rebuild in failingFile.
	broken := fstest.MapFS{}

	entries, err := fs.ReadDir(sub, ".")
	require.NoError(t, err)

	for _, e := range entries {
		body, err := fs.ReadFile(sub, e.Name())
		require.NoError(t, err)

		if e.Name() == failingFile {
			s := string(body)
			marker := "DROP TABLE `nar_files`;\n"
			require.Contains(t, s, marker)
			s = strings.Replace(s, marker, marker+"INSERT INTO `no_such_table_1562` VALUES (1);\n", 1)
			body = []byte(s)
		}

		broken[e.Name()] = &fstest.MapFile{Data: body}
	}

	err = migrate.Up(t.Context(), migrate.Options{
		DB: db, Dialect: database.TypeSQLite, MigrationsFS: broken,
	})
	require.Error(t, err)
	require.Contains(t, err.Error(), "no_such_table_1562")

	// The failed migration left nothing behind: no half-built tables, no
	// version record, every row intact, enforcement back on.
	for _, table := range []string{"new_narinfos", "new_nar_files"} {
		var n int

		require.NoError(t, db.QueryRowContext(t.Context(),
			`SELECT COUNT(*) FROM sqlite_master WHERE type = 'table' AND name = ?`, table).Scan(&n))
		assert.Zerof(t, n, "table %s left behind by the failed migration", table)
	}

	versions := strings.Join(snapshotVersions(t, db, database.TypeSQLite), ",")
	assert.Contains(t, versions, prevVersion)
	assert.NotContains(t, versions, failingVersion)

	assertSQLiteSeededRows(t, db)
	assertSQLiteForeignKeysOn(t, db)

	// Retrying with the real migrations completes.
	require.NoError(t, migrate.Up(t.Context(), migrate.Options{
		DB: db, Dialect: database.TypeSQLite, MigrationsFS: sub,
	}))

	assertVersionsAllApplied(t, db, database.TypeSQLite, sub)
	assertSQLiteSeededRows(t, db)
	assertSQLiteForeignKeysOn(t, db)
}

// openSQLiteLikeNcps opens a SQLite database through database.Open, like
// `ncps migrate up`: foreign keys on, a single connection.
func openSQLiteLikeNcps(t *testing.T) *sql.DB {
	t.Helper()

	client, err := database.Open("sqlite:"+filepath.Join(t.TempDir(), "db.sqlite"), nil)
	require.NoError(t, err)

	db := client.DB()

	t.Cleanup(func() { db.Close() })

	return db
}

// seedSQLiteChildRows brings db to the pre-0.10 (dbmate-era) schema and
// stores one narinfo with its signatures, references, NAR file link and
// chunk mapping.
func seedSQLiteChildRows(t *testing.T, db *sql.DB) {
	t.Helper()

	seedDbmateFullState(t, db, dialectFixture{name: "SQLite", dialect: database.TypeSQLite, gooseDia: "sqlite"})

	for _, q := range []string{
		`INSERT INTO narinfos (id, hash) VALUES (1, 'narinfo-hash')`,
		`INSERT INTO narinfo_signatures (narinfo_id, signature) VALUES (1, 'cache.nixos.org-1:sig')`,
		`INSERT INTO narinfo_signatures (narinfo_id, signature) VALUES (1, 'ncps:sig')`,
		`INSERT INTO narinfo_references (narinfo_id, reference) VALUES (1, 'ref-a')`,
		`INSERT INTO narinfo_references (narinfo_id, reference) VALUES (1, 'ref-b')`,
		`INSERT INTO nar_files (id, hash, compression, file_size) VALUES (1, 'nar-hash', 'zstd', 42)`,
		`INSERT INTO narinfo_nar_files (narinfo_id, nar_file_id) VALUES (1, 1)`,
		`INSERT INTO chunks (id, hash, size) VALUES (1, 'chunk-hash', 42)`,
		`INSERT INTO nar_file_chunks (nar_file_id, chunk_id, chunk_index) VALUES (1, 1, 0)`,
	} {
		mustExec(t, db, q)
	}
}

func assertSQLiteSeededRows(t *testing.T, db *sql.DB) {
	t.Helper()

	for table, want := range sqliteSeededRows {
		var got int

		require.NoError(t, db.QueryRowContext(t.Context(),
			"SELECT COUNT(*) FROM "+table).Scan(&got))
		assert.Equalf(t, want, got, "rows in %s", table)
	}
}

func assertSQLiteForeignKeysOn(t *testing.T, db *sql.DB) {
	t.Helper()

	var fk int

	require.NoError(t, db.QueryRowContext(t.Context(), "PRAGMA foreign_keys").Scan(&fk))
	assert.Equal(t, 1, fk, "PRAGMA foreign_keys must be ON after migrate up")
}
