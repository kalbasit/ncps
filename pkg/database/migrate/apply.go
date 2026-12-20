package migrate

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io/fs"

	"github.com/pressly/goose/v3"

	"github.com/kalbasit/ncps/pkg/database"
)

// ErrDownNotSupported is returned by Down to signal callers that ncps
// uses a forward-only migration policy (design D10: expand-contract +
// four-step NOT NULL recipe).
var ErrDownNotSupported = errors.New(
	"migrate: down migrations are not supported — use the expand-contract recipe " +
		"and the four-step NOT NULL promotion procedure documented in CLAUDE.md",
)

// ErrOptionsDBNil / ErrOptionsMigrationsFSNil signal misuse of the
// migrate.Options struct.
var (
	ErrOptionsDBNil           = errors.New("migrate: Options.DB is nil")
	ErrOptionsMigrationsFSNil = errors.New("migrate: Options.MigrationsFS is nil")
)

// Options bundles the inputs to Up / DryRun. Constructed by the caller
// (typically the CLI) so this package stays free of urfave/cli imports.
type Options struct {
	// DB is the database connection. The caller owns its lifecycle.
	DB *sql.DB

	// Dialect identifies which SQL dialect DB speaks.
	Dialect database.Type

	// MigrationsFS is the dialect-specific sub-FS — i.e. the result of
	// `fs.Sub(migrations.FS, "<dialect>")`. The caller is responsible
	// for the sub-FS lookup so this package does not import the
	// migrations package directly.
	MigrationsFS fs.FS
}

// Plan is the result of DryRun: what Up *would* do without actually
// touching the database.
type Plan struct {
	// State is the detected adoption state.
	State State

	// AdoptionAction is a human-readable description of what the
	// adoption step would do (or "no adoption needed").
	AdoptionAction string

	// PendingVersions is the list of migration version stamps that
	// goose would apply after adoption (empty for fresh-install and
	// adopted-but-current states).
	PendingVersions []int64

	// AppliedCount is the number of versions already recorded in
	// schema_migrations at probe time (0 for empty / dbmate states).
	AppliedCount int
}

// Up runs the full `ncps migrate up` flow: probe state, run any needed
// adoption / fresh-install work, then hand off to goose for incremental
// migrations.
//
// Returns nil on success. The caller logs progress; this function is
// quiet by design so a future programmatic caller (tests, fsck) can
// surface results without parsing log lines.
func Up(ctx context.Context, opts Options) error {
	if err := validateOptions(opts); err != nil {
		return err
	}

	state, err := Detect(ctx, opts.DB, opts.Dialect)
	if err != nil {
		return fmt.Errorf("migrate: detect state: %w", err)
	}

	if state == StateEmpty {
		return freshInstall(ctx, opts.DB, opts.Dialect, opts.MigrationsFS)
	}

	if err := adopt(ctx, opts.DB, opts.Dialect, state); err != nil {
		return fmt.Errorf("migrate: adopt: %w", err)
	}

	return runGoose(ctx, opts)
}

// DryRun returns the Plan that Up would execute without touching the
// database. Side-effect free except for read-only catalog probes.
func DryRun(ctx context.Context, opts Options) (Plan, error) {
	if err := validateOptions(opts); err != nil {
		return Plan{}, err
	}

	state, err := Detect(ctx, opts.DB, opts.Dialect)
	if err != nil {
		return Plan{}, fmt.Errorf("migrate: detect state: %w", err)
	}

	plan := Plan{State: state}

	switch state {
	case StateEmpty:
		plan.AdoptionAction = "fresh install via Schema.Create + seed schema_migrations"
		// All embedded versions are "pending" only in the sense that
		// they will be SEEDED as applied — not executed. We surface the
		// count via PendingVersions so operators see scope.
		versions, err := listEmbeddedVersions(opts.MigrationsFS)
		if err != nil {
			return plan, fmt.Errorf("list versions: %w", err)
		}

		plan.PendingVersions = versions
	case StateDbmate:
		plan.AdoptionAction = "convert schema_migrations from dbmate shape to goose shape"
	case StateMySQLS4:
		plan.AdoptionAction = "resume mysql adoption from S4 (create + copy + drop backup)"
	case StateMySQLS5:
		plan.AdoptionAction = "resume mysql adoption from S5 (verify + drop backup)"
	case StateImpossibleS6:
		plan.AdoptionAction = "ABORT — impossible state requires manual intervention"
	case StateAdopted:
		plan.AdoptionAction = "no adoption needed"
	case StateUnknown:
		fallthrough
	default:
		plan.AdoptionAction = "unknown — abort"
	}

	if state == StateAdopted {
		applied, pending, err := goosePending(ctx, opts)
		if err != nil {
			return plan, fmt.Errorf("compute pending: %w", err)
		}

		plan.AppliedCount = applied
		plan.PendingVersions = pending
	}

	return plan, nil
}

// Down is the explicit "we don't support down migrations" entry point.
// CLI callers wire this to `ncps migrate down` and let the error message
// guide operators to the expand-contract recipe.
func Down(_ context.Context, _ Options) error {
	return ErrDownNotSupported
}

func validateOptions(opts Options) error {
	if opts.DB == nil {
		return ErrOptionsDBNil
	}

	if opts.MigrationsFS == nil {
		return ErrOptionsMigrationsFSNil
	}

	switch opts.Dialect {
	case database.TypeSQLite, database.TypePostgreSQL, database.TypeMySQL:
		return nil
	case database.TypeUnknown:
		fallthrough
	default:
		return fmt.Errorf("migrate: %w %v", database.ErrUnknownDialect, opts.Dialect)
	}
}

func runGoose(ctx context.Context, opts Options) error {
	gooseDia, err := gooseDialectFor(opts.Dialect)
	if err != nil {
		return err
	}

	provider, err := goose.NewProvider(
		gooseDia, opts.DB, opts.MigrationsFS,
		goose.WithTableName("schema_migrations"),
	)
	if err != nil {
		return fmt.Errorf("goose.NewProvider: %w", err)
	}

	if opts.Dialect == database.TypeSQLite {
		return runGooseSQLite(ctx, opts.DB, provider)
	}

	if _, err := provider.Up(ctx); err != nil {
		return fmt.Errorf("goose.Up: %w", err)
	}

	return nil
}

// runGooseSQLite applies the pending SQLite migrations one at a time with
// foreign-key enforcement turned off on the connection.
//
// SQLite cannot alter most column or constraint definitions in place, so
// Atlas emits a table rebuild (create new_<table>, copy, DROP, rename)
// wrapped in `PRAGMA foreign_keys = off`. goose runs a migration inside a
// transaction unless the file says `-- +goose NO TRANSACTION`, and SQLite
// ignores `PRAGMA foreign_keys` inside a transaction. With enforcement on
// (openSQLite turns it on), the DROP TABLE then fires every
// ON DELETE CASCADE and empties the child tables (GitHub issue #1562).
//
// Turning enforcement off before each migration starts, outside its
// transaction, makes every rebuild cascade-safe without editing the
// historical migration files, and keeps transactional migrations atomic:
// a failure rolls back the partial rebuild together with the version
// record, so `ncps migrate up` can simply be re-run. Enforcement is set
// before every step because NO TRANSACTION migrations (the baseline)
// turn it back on themselves, and it is restored when the run ends.
//
// PRAGMA foreign_keys is per connection, so the pool is pinned to a single
// connection; openSQLite already does this for every SQLite database.
func runGooseSQLite(ctx context.Context, db *sql.DB, provider *goose.Provider) (err error) {
	db.SetMaxOpenConns(1)

	defer func() {
		// Restore enforcement even when a migration failed or ctx was
		// cancelled, so the connection is never handed back with it off.
		_, fkErr := db.ExecContext(context.WithoutCancel(ctx), "PRAGMA foreign_keys = ON")
		if fkErr != nil && err == nil {
			err = fmt.Errorf("re-enable foreign keys: %w", fkErr)
		}
	}()

	for {
		if _, err := db.ExecContext(ctx, "PRAGMA foreign_keys = OFF"); err != nil {
			return fmt.Errorf("disable foreign keys: %w", err)
		}

		if _, err := provider.UpByOne(ctx); err != nil {
			if errors.Is(err, goose.ErrNoNextVersion) {
				return nil
			}

			return fmt.Errorf("goose.UpByOne: %w", err)
		}
	}
}

// goosePending returns (applied, pending-versions, error) by listing
// the versions goose would still apply.
func goosePending(ctx context.Context, opts Options) (int, []int64, error) {
	gooseDia, err := gooseDialectFor(opts.Dialect)
	if err != nil {
		return 0, nil, err
	}

	provider, err := goose.NewProvider(
		gooseDia, opts.DB, opts.MigrationsFS,
		goose.WithTableName("schema_migrations"),
	)
	if err != nil {
		return 0, nil, fmt.Errorf("goose.NewProvider: %w", err)
	}

	status, err := provider.Status(ctx)
	if err != nil {
		return 0, nil, fmt.Errorf("goose.Status: %w", err)
	}

	var (
		applied int
		pending []int64
	)

	for _, s := range status {
		if s.State == goose.StatePending {
			pending = append(pending, s.Source.Version)
		} else {
			applied++
		}
	}

	return applied, pending, nil
}

func gooseDialectFor(d database.Type) (goose.Dialect, error) {
	switch d {
	case database.TypeSQLite:
		return goose.DialectSQLite3, nil
	case database.TypePostgreSQL:
		return goose.DialectPostgres, nil
	case database.TypeMySQL:
		return goose.DialectMySQL, nil
	case database.TypeUnknown:
		fallthrough
	default:
		return "", fmt.Errorf("gooseDialectFor: %w %v", database.ErrUnknownDialect, d)
	}
}
