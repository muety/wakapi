package migrations

// our first "end-to-end" test of a migration 🙌

import (
	"path/filepath"
	"testing"
	"time"

	"github.com/glebarez/sqlite"
	"github.com/muety/wakapi/config"
	"github.com/muety/wakapi/models"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

func TestNormalizeAIHeartbeatsMigration(t *testing.T) {
	cfg := config.Empty()
	cfg.Db.Dialect = config.SQLDialectSqlite
	config.Set(cfg)

	db, err := gorm.Open(sqlite.Open(filepath.Join(t.TempDir(), "wakapi_migration_test.db")), &gorm.Config{})
	require.NoError(t, err)
	require.NoError(t, db.AutoMigrate(&models.User{}, &models.Heartbeat{}, &models.KeyStringValue{}))
	t.Cleanup(func() {
		if sqlDb, err := db.DB(); err == nil {
			sqlDb.Close()
		}
	})

	user := &models.User{ID: "user1", HeartbeatsTimeoutSec: 600}
	require.NoError(t, db.Create(user).Error)

	baseTime := time.Date(2026, 12, 1, 12, 0, 0, 0, time.Local)
	anchor := &models.Heartbeat{
		UserID:    user.ID,
		Entity:    "main.go",
		Type:      models.HeartbeatTypeFile,
		Category:  "coding",
		Project:   "p1",
		Language:  "Go",
		Branch:    "main",
		Time:      models.CustomTime(baseTime),
		CreatedAt: models.CustomTime(baseTime),
	}
	anchor.Hashed()
	require.NoError(t, db.Create(anchor).Error)

	aiHeartbeat := &models.Heartbeat{
		UserID:         user.ID,
		Entity:         "Claude session-123",
		Type:           models.HeartbeatTypeApp,
		Category:       models.HeartbeatCategoryAiCoding,
		Project:        "p1",
		AISession:      "session-123",
		AIInputTokens:  42,
		AIOutputTokens: 7,
		Time:           models.CustomTime(baseTime.Add(time.Minute)),
		CreatedAt:      models.CustomTime(baseTime.Add(time.Minute)),
	}
	aiHeartbeat.Hashed()
	originalHash := aiHeartbeat.Hash
	require.NoError(t, db.Create(aiHeartbeat).Error)

	// ai heartbeats older than the lower bound assumed by the migration are not expected to exist and must be left untouched
	oldUser := &models.User{ID: "user2", HeartbeatsTimeoutSec: 600}
	require.NoError(t, db.Create(oldUser).Error)
	oldAIHeartbeat := &models.Heartbeat{
		UserID:    oldUser.ID,
		Entity:    "Claude session-456",
		Type:      models.HeartbeatTypeApp,
		Category:  models.HeartbeatCategoryAiCoding,
		Project:   "p1",
		Time:      models.CustomTime(aiHeartbeatMigrationEarliest.Add(-24 * time.Hour)),
		CreatedAt: models.CustomTime(aiHeartbeatMigrationEarliest.Add(-24 * time.Hour)),
	}
	oldAIHeartbeat.Hashed()
	require.NoError(t, db.Create(oldAIHeartbeat).Error)

	var migration *migrationFunc
	for i := range postMigrations {
		if postMigrations[i].name == aiHeartbeatMigrationName {
			migration = &postMigrations[i]
			break
		}
	}
	require.NotNil(t, migration)
	assert.False(t, migration.background)

	require.NoError(t, migration.f(db, cfg))
	assert.True(t, hasRun(aiHeartbeatMigrationName, db))

	var updated models.Heartbeat
	require.NoError(t, db.First(&updated, aiHeartbeat.ID).Error)
	assert.Equal(t, models.UnassignedAIAgentSessionEntity, updated.Entity)
	assert.Equal(t, "Go", updated.Language)
	assert.Equal(t, "main", updated.Branch)
	assert.Equal(t, originalHash, updated.Hash)
	assert.Equal(t, "session-123", updated.AISession)
	assert.Equal(t, 42, updated.AIInputTokens)
	assert.Equal(t, 7, updated.AIOutputTokens)
	assert.Equal(t, aiHeartbeat.Time.T(), updated.Time.T())
	assert.Equal(t, aiHeartbeat.CreatedAt.T(), updated.CreatedAt.T())

	var untouched models.Heartbeat
	require.NoError(t, db.First(&untouched, oldAIHeartbeat.ID).Error)
	assert.Equal(t, "Claude session-456", untouched.Entity)

	require.NoError(t, migration.f(db, cfg))
	var rerun models.Heartbeat
	require.NoError(t, db.First(&rerun, aiHeartbeat.ID).Error)
	assert.Equal(t, updated, rerun)

	require.NoError(t, db.Delete(&models.KeyStringValue{Key: aiHeartbeatMigrationName}).Error)
	changed, err := normalizeLegacyAIHeartbeats(db)
	require.NoError(t, err)
	assert.Equal(t, 0, changed)

	var afterHelperRerun models.Heartbeat
	require.NoError(t, db.First(&afterHelperRerun, aiHeartbeat.ID).Error)
	assert.Equal(t, updated, afterHelperRerun)
}
