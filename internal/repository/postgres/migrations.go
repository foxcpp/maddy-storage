package postgres

import (
	"context"
	"embed"
	"io/fs"

	"github.com/foxcpp/maddy-storage/internal/repository/sqlcommon"
	"github.com/pressly/goose/v3"
)

//go:embed migrations/*.sql
var migrations embed.FS

func (db DB) createGooseProvider(ctx context.Context) (*goose.Provider, error) {
	migrationsFolder, err := fs.Sub(migrations, "migrations")
	if err != nil {
		return nil, err
	}

	log := sqlcommon.GooseLogger{Ctx: ctx}

	return goose.NewProvider(goose.DialectPostgres, db.db, migrationsFolder,
		goose.WithLogger(log),
		goose.WithVerbose(log.NeedsVerbose()),
	)
}

// MigrationsUp applies every pending migration. The provider applies them as a
// batch, but each version is still recorded through goose_db_version, so a
// later Down rolls back exactly one version -- goose's Provider.Down steps a
// single migration, it is not Down's counterpart.
func (db DB) MigrationsUp(ctx context.Context) error {
	p, err := db.createGooseProvider(ctx)
	if err != nil {
		return err
	}

	_, err = p.Up(ctx)
	return err
}

func (db DB) MigrationsDown(ctx context.Context) error {
	p, err := db.createGooseProvider(ctx)
	if err != nil {
		return err
	}

	_, err = p.Down(ctx)
	return err
}
