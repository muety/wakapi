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

func TestKeyValueRepository_DeleteBySuffixTx_EscapesLikeWildcards(t *testing.T) {
	cfg := config.Empty()
	cfg.Db.Dialect = config.SQLDialectSqlite
	config.Set(cfg)

	db, err := gorm.Open(sqlite.Open(filepath.Join(t.TempDir(), "wakapi_test.db")), &gorm.Config{})
	require.NoError(t, err)
	require.NoError(t, db.AutoMigrate(&models.KeyStringValue{}))

	for _, key := range []string{"imprint", "invite_abc", "last_import_%", "last_import_user2", "last_successful_import_%"} {
		require.NoError(t, db.Create(&models.KeyStringValue{Key: key, Value: "value"}).Error)
	}

	repo := NewKeyValueRepository(db)
	require.NoError(t, repo.DeleteBySuffixTx("_%", db))

	var keys []string
	require.NoError(t, db.Model(&models.KeyStringValue{}).Pluck("key", &keys).Error)
	assert.ElementsMatch(t, []string{"imprint", "invite_abc", "last_import_user2"}, keys)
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

func TestKeyValueRepository_ReplaceKeySuffix_EscapesLikeWildcards(t *testing.T) {
	cfg := config.Empty()
	cfg.Db.Dialect = config.SQLDialectSqlite
	config.Set(cfg)

	db, err := gorm.Open(sqlite.Open(filepath.Join(t.TempDir(), "wakapi_test.db")), &gorm.Config{})
	require.NoError(t, err)
	require.NoError(t, db.AutoMigrate(&models.KeyStringValue{}))

	for _, key := range []string{"imprint", "last_import_%", "last_import_user2"} {
		require.NoError(t, db.Create(&models.KeyStringValue{Key: key, Value: "value"}).Error)
	}

	repo := NewKeyValueRepository(db)
	require.NoError(t, repo.ReplaceKeySuffix("_%", "_new"))

	var keys []string
	require.NoError(t, db.Model(&models.KeyStringValue{}).Pluck("key", &keys).Error)
	assert.ElementsMatch(t, []string{"imprint", "last_import_new", "last_import_user2"}, keys)
}
