package migrations

import (
	"strings"

	"github.com/muety/wakapi/config"
	"github.com/muety/wakapi/models"
	"github.com/muety/wakapi/utils"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

func init() {
	const name = "20261229-namespace_user_keys"
	f := migrationFunc{
		name: name,
		f: func(db *gorm.DB, cfg *config.Config) error {
			if hasRun(name, db) {
				return nil
			}

			mappings := []struct {
				oldPrefix string
				key       string
			}{
				{config.KeyLastImport + "_", config.KeyLastImport},
				{config.KeyLastImportSuccess + "_", config.KeyLastImportSuccess},
				{config.KeySubscriptionNotificationSent + "_", config.KeySubscriptionNotificationSent},
			}

			if err := db.Transaction(func(tx *gorm.DB) error {
				for _, m := range mappings {
					var entries []*models.KeyStringValue
					if err := tx.
						Where(utils.QuoteSql(tx, "SUBSTR(%s, 1, ?) = ?", "key"), len(m.oldPrefix), m.oldPrefix).
						Find(&entries).Error; err != nil {
						return err
					}

					for _, entry := range entries {
						userId := strings.TrimPrefix(entry.Key, m.oldPrefix)
						if userId == "" {
							continue
						}

						if err := tx.Clauses(clause.OnConflict{UpdateAll: true}).Create(&models.KeyStringValue{
							Key:   models.UserScopedKey(userId, m.key),
							Value: entry.Value,
						}).Error; err != nil {
							return err
						}

						if err := tx.
							Where(utils.QuoteSql(tx, "%s = ?", "key"), entry.Key).
							Delete(&models.KeyStringValue{}).Error; err != nil {
							return err
						}
					}
				}
				return nil
			}); err != nil {
				return err
			}

			setHasRun(name, db)
			return nil
		},
	}

	registerPostMigration(f)
}
