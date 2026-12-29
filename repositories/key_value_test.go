package repositories

import (
	"path/filepath"
	"testing"

	"github.com/glebarez/sqlite"
	"github.com/muety/wakapi/config"
	"github.com/muety/wakapi/models"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

func TestKeyValueRepository_DeleteByPrefixTx(t *testing.T) {
	cfg := config.Empty()
	cfg.Db.Dialect = config.SQLDialectSqlite
	config.Set(cfg)

	db, err := gorm.Open(sqlite.Open(filepath.Join(t.TempDir(), "wakapi_test.db")), &gorm.Config{})
	require.NoError(t, err)
	require.NoError(t, db.AutoMigrate(&models.KeyStringValue{}))

	for _, key := range []string{
		"imprint",
		"20241220-share_activity_chart_flag",
		models.UserScopedKey("alice", "last_import"),
		models.UserScopedKey("alice", "sub_reminder"),
		models.UserScopedKey("alice2", "last_import"),
	} {
		require.NoError(t, db.Create(&models.KeyStringValue{Key: key, Value: "value"}).Error)
	}

	repo := NewKeyValueRepository(db)
	require.NoError(t, repo.DeleteByPrefixTx(models.UserScopedKeyPrefix("alice"), db))

	var keys []string
	require.NoError(t, db.Model(&models.KeyStringValue{}).Pluck("key", &keys).Error)
	assert.ElementsMatch(t, []string{
		"imprint",
		"20241220-share_activity_chart_flag",
		models.UserScopedKey("alice2", "last_import"),
	}, keys)
}

func TestKeyValueRepository_DeleteWildcardTx_EscapesLikeWildcards(t *testing.T) {
	cfg := config.Empty()
	cfg.Db.Dialect = config.SQLDialectSqlite
	config.Set(cfg)

	db, err := gorm.Open(sqlite.Open(filepath.Join(t.TempDir(), "wakapi_test.db")), &gorm.Config{})
	require.NoError(t, err)
	require.NoError(t, db.AutoMigrate(&models.KeyStringValue{}))

	for _, key := range []string{"imprint", "invite_abc", "last_import_%", "last_import_user2"} {
		require.NoError(t, db.Create(&models.KeyStringValue{Key: key, Value: "value"}).Error)
	}

	repo := NewKeyValueRepository(db)
	require.NoError(t, repo.DeleteWildcardTx("*_%", db))

	var keys []string
	require.NoError(t, db.Model(&models.KeyStringValue{}).Pluck("key", &keys).Error)
	assert.ElementsMatch(t, []string{"imprint", "invite_abc", "last_import_user2"}, keys)
}

func TestKeyValueRepository_ReplaceKeyPrefix(t *testing.T) {
	cfg := config.Empty()
	cfg.Db.Dialect = config.SQLDialectSqlite
	config.Set(cfg)

	db, err := gorm.Open(sqlite.Open(filepath.Join(t.TempDir(), "wakapi_test.db")), &gorm.Config{})
	require.NoError(t, err)
	require.NoError(t, db.AutoMigrate(&models.KeyStringValue{}))

	for _, key := range []string{
		"imprint",
		models.UserScopedKey("alice", "last_import"),
		models.UserScopedKey("alice2", "last_import"),
	} {
		require.NoError(t, db.Create(&models.KeyStringValue{Key: key, Value: "value"}).Error)
	}

	repo := NewKeyValueRepository(db)
	require.NoError(t, repo.ReplaceKeyPrefix(models.UserScopedKeyPrefix("alice"), models.UserScopedKeyPrefix("bob")))

	var keys []string
	require.NoError(t, db.Model(&models.KeyStringValue{}).Pluck("key", &keys).Error)
	assert.ElementsMatch(t, []string{
		"imprint",
		models.UserScopedKey("bob", "last_import"),
		models.UserScopedKey("alice2", "last_import"),
	}, keys)
}
