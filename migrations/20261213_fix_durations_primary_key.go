package migrations

import (
	"log/slog"

	"github.com/muety/wakapi/config"
	"github.com/muety/wakapi/models"
	"gorm.io/gorm"
)

// See https://github.com/muety/wakapi/issues/1017
func init() {
	const name = "20261213-fix_durations_primary_key"
	f := migrationFunc{
		name:       name,
		background: false,
		f: func(db *gorm.DB, cfg *config.Config) error {
			if hasRun(name, db) {
				return nil
			}

			if cfg.Db.Dialect != config.SQLDialectPostgres {
				return nil
			}
			if !db.Migrator().HasTable(&models.Duration{}) || !db.Migrator().HasColumn(&models.Duration{}, "id") {
				return nil
			}

			var numPkeys int64
			if err := db.Raw(
				`SELECT count(*) FROM information_schema.table_constraints ` +
					`WHERE table_schema = CURRENT_SCHEMA() AND table_name = 'durations' AND constraint_type = 'PRIMARY KEY'`,
			).Scan(&numPkeys).Error; err != nil {
				return err
			}
			if numPkeys > 0 { // constraint already exists (e.g. table created from scratch), nothing to do
				setHasRun(name, db)
				return nil
			}

			slog.Info("de-duplicating durations rows by id, this may take a while")

			// Deduplication: per unique ID, keep row with latest timestamp, maximum duration and num_heartbeats
			// https://www.postgresql.org/docs/current/ddl-system-columns.html#DDL-SYSTEM-COLUMNS-CTID
			result := db.Exec(`
WITH duplicates AS (
	SELECT ctid
	FROM (
		SELECT ctid, row_number() OVER (
			PARTITION BY id
			ORDER BY time DESC, duration DESC, num_heartbeats DESC, ctid
		) AS rn
		FROM durations
	) ranked
	WHERE rn > 1
)
DELETE FROM durations WHERE ctid IN (SELECT ctid FROM duplicates)`)

			if result.Error != nil {
				return result.Error
			}
			if result.RowsAffected > 0 {
				slog.Info("deleted duplicate durations rows", "count", result.RowsAffected)
			}

			slog.Info("adding primary key constraint to durations table, this may take a while")
			if err := db.Exec(`ALTER TABLE durations ADD CONSTRAINT durations_pkey PRIMARY KEY (id)`).Error; err != nil {
				return err
			}

			setHasRun(name, db)
			return nil
		},
	}

	registerPostMigration(f)
}
