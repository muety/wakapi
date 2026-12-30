package repositories

import (
	"path/filepath"
	"testing"
	"time"

	"github.com/glebarez/sqlite"
	"github.com/muety/wakapi/config"
	"github.com/muety/wakapi/models"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/suite"
	"gorm.io/gorm"
)

const (
	TestUserId         = "muety"
	TestCategoryCoding = "coding"
)

type HeartbeatRepositoryTestSuite struct {
	suite.Suite
	TestUser      *models.User
	TestStartTime time.Time
	TestDb        *gorm.DB
}

func (suite *HeartbeatRepositoryTestSuite) SetupSuite() {
	cfg := config.Empty()
	cfg.Db.Dialect = config.SQLDialectSqlite
	config.Set(cfg)

	db, err := gorm.Open(sqlite.Open(filepath.Join(suite.T().TempDir(), "wakapi_test.db")), &gorm.Config{})
	suite.Require().NoError(err)
	suite.Require().NoError(db.AutoMigrate(&models.User{}, &models.Heartbeat{}))

	suite.TestDb = db
	suite.TestUser = &models.User{ID: TestUserId}
	suite.TestStartTime = time.Date(2026, 9, 1, 12, 0, 0, 0, time.Local)
	suite.Require().NoError(db.Create(suite.TestUser).Error)

	// type and category are set via raw column update, because gorm would persist nil values as empty strings instead of NULL
	testHeartbeats := []struct {
		entity   string
		typ      any
		category any
	}{
		{"file_coding", models.HeartbeatTypeFile, TestCategoryCoding},
		{"app_aicoding", models.HeartbeatTypeApp, models.HeartbeatCategoryAiCoding},
		{"app_coding", models.HeartbeatTypeApp, TestCategoryCoding},
		{"file_aicoding", models.HeartbeatTypeFile, models.HeartbeatCategoryAiCoding},
		{"empty_empty", "", ""},
		{"app_null", models.HeartbeatTypeApp, nil},
		{"null_aicoding", nil, models.HeartbeatCategoryAiCoding},
		{"null_null", nil, nil},
		{"file_null", models.HeartbeatTypeFile, nil},
		{"null_coding", nil, TestCategoryCoding},
	}

	for i, h := range testHeartbeats {
		heartbeat := &models.Heartbeat{
			UserID:    TestUserId,
			Entity:    h.entity,
			Time:      models.CustomTime(suite.TestStartTime.Add(time.Duration(i) * time.Minute)),
			CreatedAt: models.CustomTime(suite.TestStartTime),
		}
		heartbeat.Hashed()
		suite.Require().NoError(db.Create(heartbeat).Error)
		suite.Require().NoError(db.Model(heartbeat).UpdateColumns(map[string]any{"type": h.typ, "category": h.category}).Error)
	}
}

func (suite *HeartbeatRepositoryTestSuite) TearDownSuite() {
	if sqlDb, err := suite.TestDb.DB(); err == nil {
		sqlDb.Close()
	}
}

func TestHeartbeatRepositoryTestSuite(t *testing.T) {
	suite.Run(t, new(HeartbeatRepositoryTestSuite))
}

func (suite *HeartbeatRepositoryTestSuite) TestGetLatestByFiltersRespectsCutoff() {
	from := suite.TestStartTime.Add(time.Hour)
	for _, heartbeat := range []models.Heartbeat{
		{Machine: "cutoff-laptop", Project: "expired", Time: models.CustomTime(from.Add(-time.Second))},
		{Machine: "cutoff-laptop", Project: "at-cutoff", Time: models.CustomTime(from)},
		{Machine: "cutoff-desktop", Project: "expired", Time: models.CustomTime(from.Add(time.Second))},
	} {
		heartbeat.UserID = suite.TestUser.ID
		heartbeat.Hashed()
		suite.Require().NoError(suite.TestDb.Create(&heartbeat).Error)
		suite.T().Cleanup(func() { suite.NoError(suite.TestDb.Delete(&heartbeat).Error) })
	}

	repo := NewHeartbeatRepository(suite.TestDb)
	latest, err := repo.GetLatestByFilters(suite.TestUser, map[string][]string{"machine": {"cutoff-laptop"}}, from)
	suite.Require().NoError(err)
	suite.Require().NotNil(latest)
	suite.Equal("at-cutoff", latest.Project)

	filters := map[string][]string{"machine": {"cutoff-laptop"}, "project": {"expired"}}
	latest, err = repo.GetLatestByFilters(suite.TestUser, filters, from)
	suite.Require().NoError(err)
	suite.Nil(latest)

	latest, err = repo.GetLatestByFilters(suite.TestUser, filters, time.Time{})
	suite.Require().NoError(err)
	suite.Require().NotNil(latest)
	suite.Equal("expired", latest.Project)
}

func (suite *HeartbeatRepositoryTestSuite) TestUpdateColumnsBatch() {
	created := suite.TestStartTime.Add(5 * time.Hour)
	hb := &models.Heartbeat{
		UserID:        suite.TestUser.ID,
		Entity:        "Claude 123",
		Project:       "p1",
		Type:          models.HeartbeatTypeApp,
		Category:      models.HeartbeatCategoryAiCoding,
		Language:      "Go",
		Branch:        "main",
		AIInputTokens: 42,
		Origin:        models.HeartbeatOriginWakatime,
		Time:          models.CustomTime(created),
		CreatedAt:     models.CustomTime(created),
	}
	hb.Hashed()
	suite.Require().NoError(suite.TestDb.Create(hb).Error)
	suite.T().Cleanup(func() { suite.NoError(suite.TestDb.Delete(hb).Error) })

	update := *hb
	update.Entity = models.UnassignedAIAgentSessionEntity
	update.Language = "Rust"
	update.Branch = ""

	repo := NewHeartbeatRepository(suite.TestDb)
	suite.Require().NoError(repo.UpdateColumnsBatch([]*models.Heartbeat{&update}, "entity", "language", "branch"))

	var loaded models.Heartbeat
	suite.Require().NoError(suite.TestDb.First(&loaded, hb.ID).Error)
	assert.Equal(suite.T(), models.UnassignedAIAgentSessionEntity, loaded.Entity)
	assert.Equal(suite.T(), "Rust", loaded.Language)
	assert.Equal(suite.T(), "", loaded.Branch)
	assert.Equal(suite.T(), hb.Hash, loaded.Hash)
	assert.True(suite.T(), hb.CreatedAt.T().Equal(loaded.CreatedAt.T()))
	assert.Equal(suite.T(), hb.AIInputTokens, loaded.AIInputTokens)
	assert.Equal(suite.T(), hb.Origin, loaded.Origin)
	assert.Equal(suite.T(), hb.Project, loaded.Project)
}

func (suite *HeartbeatRepositoryTestSuite) TestGetLatestByUserWithin() {
	now := suite.TestStartTime.Add(2 * time.Hour)
	rows := []*models.Heartbeat{
		{UserID: suite.TestUser.ID, Project: "p1", Entity: "a.go", Type: models.HeartbeatTypeFile, Language: "Go", Branch: "main", Time: models.CustomTime(now.Add(-2 * time.Minute))},
		{UserID: suite.TestUser.ID, Project: "p1", Entity: "Claude 123", Type: models.HeartbeatTypeApp, Category: models.HeartbeatCategoryAiCoding, Time: models.CustomTime(now.Add(-1 * time.Minute))},
		{UserID: suite.TestUser.ID, Project: "p1", Entity: "b.go", Type: models.HeartbeatTypeFile, Language: "Rust", Branch: "dev", Time: models.CustomTime(now.Add(time.Minute))},
	}
	for _, h := range rows {
		h.CreatedAt = models.CustomTime(now)
		h.Hashed()
		suite.Require().NoError(suite.TestDb.Create(h).Error)
	}

	latest, err := NewHeartbeatRepository(suite.TestDb).GetLatestByUserWithin(suite.TestUser.ID, map[string][]string{"project": {"p1"}, "type": {models.HeartbeatTypeFile}}, now.Add(-5*time.Minute), now)
	suite.Require().NoError(err)
	suite.Require().NotNil(latest)
	assert.Equal(suite.T(), "a.go", latest.Entity)
}

func (suite *HeartbeatRepositoryTestSuite) TestStreamWithinWithColumns() {
	created := suite.TestStartTime.Add(20 * time.Hour)
	hb := &models.Heartbeat{
		UserID:    suite.TestUser.ID,
		Entity:    "partial.go",
		Project:   "project",
		Language:  "Go",
		Machine:   "laptop",
		Type:      models.HeartbeatTypeFile,
		Time:      models.CustomTime(created),
		CreatedAt: models.CustomTime(created),
	}
	hb.Hashed()
	suite.Require().NoError(suite.TestDb.Create(hb).Error)
	suite.T().Cleanup(func() { suite.NoError(suite.TestDb.Delete(hb).Error) })

	repo := NewHeartbeatRepository(suite.TestDb)
	collect := func(opts ...QueryOption) []*models.Heartbeat {
		ch, err := repo.StreamWithin(created.Add(-time.Minute), created.Add(time.Minute), suite.TestUser, opts...)
		suite.Require().NoError(err)
		var result []*models.Heartbeat
		for h := range ch {
			result = append(result, h)
		}
		return result
	}

	full := collect()
	suite.Require().Len(full, 1)
	assert.Equal(suite.T(), "partial.go", full[0].Entity)
	assert.Equal(suite.T(), "project", full[0].Project)
	assert.Equal(suite.T(), "Go", full[0].Language)
	assert.Equal(suite.T(), "laptop", full[0].Machine)

	partial := collect(WithColumns("entity"))
	suite.Require().Len(partial, 1)
	assert.Equal(suite.T(), "partial.go", partial[0].Entity)
	assert.Empty(suite.T(), partial[0].Project)
	assert.Empty(suite.T(), partial[0].Language)
	assert.Empty(suite.T(), partial[0].Machine)
	assert.Empty(suite.T(), partial[0].Type)
}
