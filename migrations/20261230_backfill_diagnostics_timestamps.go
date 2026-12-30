package migrations

import (
	"log/slog"
	"time"

	"github.com/muety/wakapi/config"
	"github.com/muety/wakapi/models"
	"gorm.io/gorm"
)

func init() {
	const name = "20261230-backfill_diagnostics_timestamps"
	f := migrationFunc{
		name: name,
		f: func(db *gorm.DB, cfg *config.Config) error {
			if hasRun(name, db) {
				return nil
			}

			if !db.Migrator().HasTable(&models.Diagnostics{}) {
				return nil
			}

			slog.Info("running migration", "name", name)

			now := time.Now()
			if err := db.Model(&models.Diagnostics{}).
				Where("created_at IS NULL").
				UpdateColumn("created_at", now).Error; err != nil {
				return err
			}

			setHasRun(name, db)
			return nil
		},
	}

	registerPostMigration(f)
}
