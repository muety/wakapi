package services

import (
	"testing"
	"time"

	"github.com/leandro-lugaresi/hub"
	"github.com/muety/wakapi/config"
	"github.com/muety/wakapi/mocks"
	"github.com/muety/wakapi/models"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/suite"
)

type HeartbeatServiceTestSuite struct {
	suite.Suite
	HeartbeatRepository *mocks.HeartbeatRepositoryMock
	eventBus            *hub.Hub
	sut                 *HeartbeatService
	user                *models.User
}

func (suite *HeartbeatServiceTestSuite) SetupSuite() {
	config.Set(config.Empty())
}

func (suite *HeartbeatServiceTestSuite) BeforeTest(suiteName, testName string) {
	originalEventBus := config.EventBus()
	suite.eventBus = hub.New()
	config.SetEventBus(suite.eventBus)

	suite.HeartbeatRepository = new(mocks.HeartbeatRepositoryMock)
	suite.sut = NewHeartbeatService(suite.HeartbeatRepository, new(mocks.LanguageMappingServiceMock))

	config.SetEventBus(originalEventBus)
	suite.user = &models.User{ID: "u1"}
}

func TestHeartbeatServiceTestSuite(t *testing.T) {
	suite.Run(t, new(HeartbeatServiceTestSuite))
}

func (suite *HeartbeatServiceTestSuite) publishHeartbeat(heartbeat *models.Heartbeat) {
	suite.eventBus.Publish(hub.Message{
		Name:   config.EventHeartbeatCreate,
		Fields: map[string]interface{}{config.FieldPayload: heartbeat},
	})
}

func createTestHeartbeatAt(id uint64, userId, project string, timestamp time.Time) *models.Heartbeat {
	return &models.Heartbeat{ID: id, UserID: userId, Project: project, Branch: "main", Language: "Go", Time: models.CustomTime(timestamp)}
}

func (suite *HeartbeatServiceTestSuite) TestHeartbeatService_GetLatestByUser_Caches() {
	first := createTestHeartbeatAt(1, suite.user.ID, "p1", time.Unix(100, 0))
	second := createTestHeartbeatAt(2, suite.user.ID, "p2", time.Unix(200, 0))

	suite.HeartbeatRepository.On("GetLatestByUser", suite.user).Return(first, nil).Once()
	suite.HeartbeatRepository.On("GetLatestByUser", suite.user).Return(second, nil).Once()

	result, err := suite.sut.GetLatestByUser(suite.user, false)
	suite.Require().NoError(err)
	suite.Equal(uint64(1), result.ID)

	// served from cache, no second repository call
	result, err = suite.sut.GetLatestByUser(suite.user, false)
	suite.Require().NoError(err)
	suite.Equal(uint64(1), result.ID)

	// skipCache bypasses the cache, but refreshes it
	result, err = suite.sut.GetLatestByUser(suite.user, true)
	suite.Require().NoError(err)
	suite.Equal(uint64(2), result.ID)

	suite.HeartbeatRepository.AssertNumberOfCalls(suite.T(), "GetLatestByUser", 2)

	// the refreshed value is now what subsequent cached reads serve
	result, err = suite.sut.GetLatestByUser(suite.user, false)
	suite.Require().NoError(err)
	suite.Equal(uint64(2), result.ID)

	suite.HeartbeatRepository.AssertNumberOfCalls(suite.T(), "GetLatestByUser", 2)
	suite.HeartbeatRepository.AssertExpectations(suite.T())
}

func (suite *HeartbeatServiceTestSuite) TestHeartbeatService_GetLatestByUser_CachesEmptyResult() {
	suite.HeartbeatRepository.On("GetLatestByUser", suite.user).Return(&models.Heartbeat{}, nil).Once()

	for range 2 {
		result, err := suite.sut.GetLatestByUser(suite.user, false)
		suite.Require().NoError(err)
		suite.Zero(result.ID)
	}

	suite.HeartbeatRepository.AssertNumberOfCalls(suite.T(), "GetLatestByUser", 1)
}

func (suite *HeartbeatServiceTestSuite) TestHeartbeatService_GetLatestByUser_CacheRefreshedByHeartbeatEvents() {
	initial := createTestHeartbeatAt(1, suite.user.ID, "p1", time.Unix(100, 0))
	suite.HeartbeatRepository.On("GetLatestByUser", suite.user).Return(initial, nil).Once()

	result, err := suite.sut.GetLatestByUser(suite.user, false)
	suite.Require().NoError(err)
	suite.Equal(uint64(1), result.ID)

	suite.publishHeartbeat(createTestHeartbeatAt(2, suite.user.ID, "p2", time.Unix(200, 0)))

	suite.Eventually(func() bool {
		result, err := suite.sut.GetLatestByUser(suite.user, false)
		return err == nil && result.ID == 2 && result.Project == "p2"
	}, 2*time.Second, 20*time.Millisecond)

	// an older heartbeat must not overwrite a newer one
	suite.publishHeartbeat(createTestHeartbeatAt(3, suite.user.ID, "p0", time.Unix(50, 0)))
	time.Sleep(200 * time.Millisecond)

	result, err = suite.sut.GetLatestByUser(suite.user, false)
	suite.Require().NoError(err)
	suite.Equal(uint64(2), result.ID)

	suite.HeartbeatRepository.AssertNumberOfCalls(suite.T(), "GetLatestByUser", 1)
}

func (suite *HeartbeatServiceTestSuite) TestHeartbeatService_LatestCacheNotEagerlyPopulatedByEvents() {
	suite.publishHeartbeat(createTestHeartbeatAt(1, suite.user.ID, "p1", time.Unix(100, 0)))

	// the entry for this user was never read before, so the cache should be empty and the repository consulted
	suite.HeartbeatRepository.On("GetLatestByUser", suite.user).Return(&models.Heartbeat{}, nil).Once()

	_, err := suite.sut.GetLatestByUser(suite.user, false)
	suite.Require().NoError(err)

	suite.HeartbeatRepository.AssertExpectations(suite.T())
}

func (suite *HeartbeatServiceTestSuite) TestHeartbeatService_InsertBatch_NormalizesAIHeartbeats() {
	start := time.Date(2026, 12, 21, 12, 0, 0, 0, time.UTC)
	suite.user.HeartbeatsTimeoutSec = 600
	anchor := &models.Heartbeat{Project: "p1", Language: "Go", Branch: "main", Time: models.CustomTime(start)}
	suite.HeartbeatRepository.On("GetLatestByUserWithin", suite.user.ID, map[string][]string{"project": {"p1"}, "type": {models.HeartbeatTypeFile}}, mock.Anything, mock.Anything).Return(anchor, nil).Once()
	suite.HeartbeatRepository.On("GetLatestByUserWithin", suite.user.ID, map[string][]string{"project": {"p1"}, "type": {models.HeartbeatTypeApp}, "entity": {models.UnassignedAIAgentSessionEntity}}, mock.Anything, mock.Anything).Return((*models.Heartbeat)(nil), nil).Once()
	var inserted [][]*models.Heartbeat
	suite.HeartbeatRepository.On("InsertBatch", mock.Anything).Run(func(args mock.Arguments) {
		inserted = append(inserted, args.Get(0).([]*models.Heartbeat))
	}).Return(nil)

	hb1 := &models.Heartbeat{User: suite.user, UserID: suite.user.ID, Project: "p1", Type: models.HeartbeatTypeApp, Category: models.HeartbeatCategoryAiCoding, Entity: "Claude 1", Hash: "h1", Time: models.CustomTime(start.Add(5 * time.Minute))}
	hb2 := &models.Heartbeat{User: suite.user, UserID: suite.user.ID, Project: "p1", Type: models.HeartbeatTypeApp, Category: models.HeartbeatCategoryAiCoding, Entity: "Claude 2", Hash: "h2", Time: models.CustomTime(start.Add(6 * time.Minute))}
	suite.Require().NoError(suite.sut.InsertBatch([]*models.Heartbeat{hb1, hb2}))

	hb3 := &models.Heartbeat{User: suite.user, UserID: suite.user.ID, Project: "p1", Type: models.HeartbeatTypeApp, Category: models.HeartbeatCategoryAiCoding, Entity: "Claude 3", Hash: "h3", Time: models.CustomTime(start.Add(12 * time.Minute))}
	suite.Require().NoError(suite.sut.InsertBatch([]*models.Heartbeat{hb3}))

	suite.Require().Len(inserted, 2)
	assert.Equal(suite.T(), models.UnassignedAIAgentSessionEntity, inserted[0][0].Entity)
	assert.Equal(suite.T(), "Go", inserted[0][1].Language)
	assert.Equal(suite.T(), "main", inserted[1][0].Branch)
	assert.Equal(suite.T(), "h1", inserted[0][0].Hash)
	assert.Equal(suite.T(), "Claude 1", hb1.Entity) // input is not mutated
	suite.HeartbeatRepository.AssertNumberOfCalls(suite.T(), "GetLatestByUserWithin", 2)
}

func (suite *HeartbeatServiceTestSuite) TestHeartbeatService_NormalizeAIHeartbeats() {
	start := time.Date(2026, 12, 21, 12, 0, 0, 0, time.UTC)
	suite.user.HeartbeatsTimeoutSec = 600
	from, to := start, start.Add(time.Hour)
	filter := map[string][]string{"type": {models.HeartbeatTypeFile, models.HeartbeatTypeApp}}

	seed := &models.Heartbeat{ID: 1, UserID: suite.user.ID, Project: "p1", Type: models.HeartbeatTypeFile, Language: "Go", Branch: "main", Time: models.CustomTime(start.Add(-2 * time.Minute))}
	changed := &models.Heartbeat{ID: 10, UserID: suite.user.ID, Project: "p1", Type: models.HeartbeatTypeApp, Category: models.HeartbeatCategoryAiCoding, Entity: "Claude 1", Hash: "h-change", AIInputTokens: 42, Time: models.CustomTime(start.Add(5 * time.Minute))}
	unchanged := &models.Heartbeat{ID: 11, UserID: suite.user.ID, Project: "p1", Type: models.HeartbeatTypeApp, Category: models.HeartbeatCategoryAiCoding, Entity: models.UnassignedAIAgentSessionEntity, Language: "Go", Branch: "main", Hash: "h-same", Time: models.CustomTime(start.Add(4 * time.Minute))}

	suite.HeartbeatRepository.On("GetAllWithinByFilters", from.Add(-10*time.Minute), from, suite.user, filter).Return([]*models.Heartbeat{seed}, nil).Once()
	suite.HeartbeatRepository.On("GetAllWithinByFilters", from, to, suite.user, filter).Return([]*models.Heartbeat{changed, unchanged}, nil).Once()

	var persisted []*models.Heartbeat
	suite.HeartbeatRepository.
		On("UpdateColumnsBatch", mock.Anything, []string{"entity", "language", "branch"}).
		Run(func(args mock.Arguments) { persisted = args.Get(0).([]*models.Heartbeat) }).
		Return(nil).Once()

	// populate affected caches to verify invalidation
	suite.sut.cache.Set(suite.sut.getEntityUserCacheKey(models.SummaryLanguage, suite.user.ID), "stale", time.Hour)
	suite.sut.cache.Set(suite.sut.getEntityUserCacheKey(models.SummaryBranch, suite.user.ID), "stale", time.Hour)
	suite.sut.cache.Set(suite.sut.getEntityUserCacheKey(models.SummaryEntity, suite.user.ID), "stale", time.Hour)
	suite.sut.cache.Set(suite.sut.latestByUserCacheKey(suite.user.ID), "stale", time.Hour)
	suite.sut.cache.Set(suite.sut.latestByProjectCacheKey(suite.user.ID, "p1"), "stale", time.Hour)
	suite.sut.anchorCache.Set(AIAnchorKey{UserID: suite.user.ID, Project: "p1"}, aiAnchorCacheValue{Anchor: AIAnchor{Time: from}, Found: true}, time.Hour)

	count, err := suite.sut.NormalizeAIHeartbeats(suite.user, from, to)
	suite.Require().NoError(err)
	suite.Equal(1, count)
	suite.Require().Len(persisted, 1)
	assert.Equal(suite.T(), uint64(10), persisted[0].ID)
	assert.Equal(suite.T(), models.UnassignedAIAgentSessionEntity, persisted[0].Entity)
	assert.Equal(suite.T(), "Go", persisted[0].Language)
	assert.Equal(suite.T(), "main", persisted[0].Branch)
	assert.Equal(suite.T(), "h-change", persisted[0].Hash)
	assert.Equal(suite.T(), "Claude 1", changed.Entity) // input is not mutated

	suite.Nil(suite.sut.cache.Get(suite.sut.getEntityUserCacheKey(models.SummaryLanguage, suite.user.ID)))
	suite.Nil(suite.sut.cache.Get(suite.sut.getEntityUserCacheKey(models.SummaryBranch, suite.user.ID)))
	suite.Nil(suite.sut.cache.Get(suite.sut.getEntityUserCacheKey(models.SummaryEntity, suite.user.ID)))
	suite.Nil(suite.sut.cache.Get(suite.sut.latestByUserCacheKey(suite.user.ID)))
	suite.Nil(suite.sut.cache.Get(suite.sut.latestByProjectCacheKey(suite.user.ID, "p1")))
	suite.Nil(suite.sut.anchorCache.Get(AIAnchorKey{UserID: suite.user.ID, Project: "p1"}))
	suite.HeartbeatRepository.AssertExpectations(suite.T())
}

func (suite *HeartbeatServiceTestSuite) TestHeartbeatService_LatestCacheKeepsProjectDimensionInSync() {
	repoResult := createTestHeartbeatAt(1, suite.user.ID, "p1", time.Unix(100, 0))
	suite.HeartbeatRepository.On("GetLatestByFilters", suite.user, map[string][]string{"project": {"p1"}}, time.Time{}).Return(repoResult, nil).Once()

	_, err := suite.sut.GetLatestByFilters(suite.user, models.NewFiltersWith(models.SummaryProject, "p1"), false, time.Time{})
	suite.Require().NoError(err)

	suite.publishHeartbeat(createTestHeartbeatAt(2, suite.user.ID, "p1", time.Unix(200, 0)))

	suite.Eventually(func() bool {
		result, err := suite.sut.GetLatestByFilters(suite.user, models.NewFiltersWith(models.SummaryProject, "p1"), false, time.Time{})
		return err == nil && result.ID == 2
	}, 2*time.Second, 20*time.Millisecond)

	suite.HeartbeatRepository.AssertNumberOfCalls(suite.T(), "GetLatestByFilters", 1)
}

func (suite *HeartbeatServiceTestSuite) TestHeartbeatService_GetLatestByFilters_CachesSingleProjectFilter() {
	repoResult := createTestHeartbeatAt(1, suite.user.ID, "p1", time.Unix(100, 0))
	suite.HeartbeatRepository.On("GetLatestByFilters", suite.user, map[string][]string{"project": {"p1"}}, time.Time{}).Return(repoResult, nil)

	for range 2 {
		result, err := suite.sut.GetLatestByFilters(suite.user, models.NewFiltersWith(models.SummaryProject, "p1"), false, time.Time{})
		suite.Require().NoError(err)
		suite.Equal(uint64(1), result.ID)
	}

	result, err := suite.sut.GetLatestByFilters(suite.user, models.NewFiltersWith(models.SummaryProject, "p1"), true, time.Time{})
	suite.Require().NoError(err)
	suite.Equal(uint64(1), result.ID)

	suite.HeartbeatRepository.AssertNumberOfCalls(suite.T(), "GetLatestByFilters", 2)
}

func (suite *HeartbeatServiceTestSuite) TestHeartbeatService_GetLatestByFilters_BypassesCacheWithCutoff() {
	filters := models.NewFiltersWith(models.SummaryProject, "p1")
	columns := map[string][]string{"project": {"p1"}}
	from := time.Unix(200, 0)
	old := createTestHeartbeatAt(1, suite.user.ID, "p1", time.Unix(100, 0))
	suite.HeartbeatRepository.On("GetLatestByFilters", suite.user, columns, time.Time{}).Return(old, nil).Once()
	suite.HeartbeatRepository.On("GetLatestByFilters", suite.user, columns, from).Return((*models.Heartbeat)(nil), nil).Once()

	result, err := suite.sut.GetLatestByFilters(suite.user, filters, false, time.Time{})
	suite.Require().NoError(err)
	suite.Equal(old, result)

	result, err = suite.sut.GetLatestByFilters(suite.user, filters, false, from)
	suite.Require().NoError(err)
	suite.Nil(result)

	result, err = suite.sut.GetLatestByFilters(suite.user, filters, false, time.Time{})
	suite.Require().NoError(err)
	suite.Equal(old, result)
	suite.HeartbeatRepository.AssertExpectations(suite.T())
}

func (suite *HeartbeatServiceTestSuite) TestHeartbeatService_GetLatestByFilters_FallsThroughForOtherFilterings() {
	repoResult := createTestHeartbeatAt(1, suite.user.ID, "p1", time.Unix(100, 0))
	suite.HeartbeatRepository.On("GetLatestByFilters", mock.Anything, mock.Anything, time.Time{}).Return(repoResult, nil)

	// multiple projects in the filter
	for range 2 {
		_, err := suite.sut.GetLatestByFilters(suite.user, models.NewFilterWithMultiple(models.SummaryProject, []string{"p1", "p2"}), false, time.Time{})
		suite.Require().NoError(err)
	}

	// project combined with another filter type
	for range 2 {
		_, err := suite.sut.GetLatestByFilters(suite.user, models.NewFiltersWith(models.SummaryProject, "p1").With(models.SummaryLanguage, "Go"), false, time.Time{})
		suite.Require().NoError(err)
	}

	// language-only filter
	_, err := suite.sut.GetLatestByFilters(suite.user, models.NewFiltersWith(models.SummaryLanguage, "Go"), false, time.Time{})
	suite.Require().NoError(err)

	suite.HeartbeatRepository.AssertNumberOfCalls(suite.T(), "GetLatestByFilters", 5)
}

func (suite *HeartbeatServiceTestSuite) TestHeartbeatService_GetLatestByFilters_CachesMissingRows() {
	suite.HeartbeatRepository.On("GetLatestByFilters", suite.user, map[string][]string{"project": {"p1"}}, time.Time{}).Return((*models.Heartbeat)(nil), nil).Once()

	for range 2 {
		result, err := suite.sut.GetLatestByFilters(suite.user, models.NewFiltersWith(models.SummaryProject, "p1"), false, time.Time{})
		suite.Require().NoError(err)
		suite.Nil(result)
	}

	suite.HeartbeatRepository.AssertNumberOfCalls(suite.T(), "GetLatestByFilters", 1)

	// once a heartbeat for that project arrives, the cached 'missing' sentinel must be upgraded to the real one
	suite.publishHeartbeat(createTestHeartbeatAt(2, suite.user.ID, "p1", time.Unix(200, 0)))

	suite.Eventually(func() bool {
		result, err := suite.sut.GetLatestByFilters(suite.user, models.NewFiltersWith(models.SummaryProject, "p1"), false, time.Time{})
		return err == nil && result != nil && result.ID == 2
	}, 2*time.Second, 20*time.Millisecond)

	suite.HeartbeatRepository.AssertNumberOfCalls(suite.T(), "GetLatestByFilters", 1)
}

func TestNormalizeAIHeartbeats(t *testing.T) {
	start := time.Date(2026, 12, 21, 12, 0, 0, 0, time.UTC)
	timeout := 10 * time.Minute

	fileHb := &models.Heartbeat{Project: "p1", Type: models.HeartbeatTypeFile, Language: "Go", Branch: "main", Time: models.CustomTime(start)}
	appHb := &models.Heartbeat{
		Project:       "p1",
		Type:          models.HeartbeatTypeApp,
		Category:      models.HeartbeatCategoryAiCoding,
		Entity:        "Claude 123",
		Hash:          "original-hash",
		AIInputTokens: 42,
		Time:          models.CustomTime(start.Add(5 * time.Minute)),
	}
	chainedHb := &models.Heartbeat{
		Project:  "p1",
		Type:     models.HeartbeatTypeApp,
		Category: "AI CODING",
		Entity:   "Claude 456",
		Time:     models.CustomTime(start.Add(12 * time.Minute)),
	}
	preservedHb := &models.Heartbeat{
		Project:  "p1",
		Type:     models.HeartbeatTypeApp,
		Category: models.HeartbeatCategoryAiCoding,
		Entity:   "Claude 789",
		Branch:   "feature",
		Time:     models.CustomTime(start.Add(15 * time.Minute)),
	}
	farHb := &models.Heartbeat{
		Project:  "p1",
		Type:     models.HeartbeatTypeApp,
		Category: models.HeartbeatCategoryAiCoding,
		Entity:   "Claude 999",
		Time:     models.CustomTime(start.Add(30 * time.Minute)),
	}

	normalized, _ := ReattributeAIHeartbeats([]*models.Heartbeat{fileHb, appHb, chainedHb, preservedHb, farHb}, map[string]AIAnchor{}, timeout)
	assert.Len(t, normalized, 5)

	assert.Equal(t, models.UnassignedAIAgentSessionEntity, normalized[1].Entity)
	assert.Equal(t, "Go", normalized[1].Language)
	assert.Equal(t, "main", normalized[1].Branch)
	assert.Equal(t, "original-hash", normalized[1].Hash)
	assert.Equal(t, 42, normalized[1].AIInputTokens)

	assert.Equal(t, "Go", normalized[2].Language)    // chained from resolved app heartbeat
	assert.Equal(t, "feature", normalized[3].Branch) // non-empty value preserved
	assert.Equal(t, models.UnassignedAIAgentSessionEntity, normalized[4].Entity)
	assert.Empty(t, normalized[4].Language)
	assert.Equal(t, "Claude 123", appHb.Entity) // input is not mutated
}
