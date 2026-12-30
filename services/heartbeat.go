package services

import (
	"fmt"
	"log/slog"
	"maps"
	"sort"
	"strings"
	"sync"
	"time"

	datastructure "github.com/duke-git/lancet/v2/datastructure/set"
	"github.com/jellydator/ttlcache/v3"
	"github.com/leandro-lugaresi/hub"
	"github.com/muety/wakapi/config"
	"github.com/muety/wakapi/repositories"

	"github.com/muety/wakapi/models"
)

const (
	aiAnchorCacheTTl         = 24 * time.Hour
	aiAnchorCacheNegativeTtl = time.Minute
	aiNormalizationChunkSize = 24 * time.Hour
)

// AIAnchor is the last seen file (or already normalized AI) heartbeat metadata for a project.
// AI heartbeats inherit language/branch from it via forward-fill within the heartbeat timeout.
// See https://github.com/muety/wakapi/issues/999.
type AIAnchor struct {
	Time     time.Time
	Language string
	Branch   string
}

type AIAnchorKey struct {
	UserID  string
	Project string
}

type aiAnchorCacheValue struct {
	Anchor     AIAnchor
	Found      bool      // for "negative" / "no match" query caching
	ValidUntil time.Time // latest point in time up to which anchr is known to be the latest anchor
}

type HeartbeatService struct {
	config              *config.Config
	cache               *ttlcache.Cache[string, any]
	countCache          *ttlcache.Cache[string, int64] // deliberately separate from cache, so count increments don't contend with the heartbeat cache's cacheLock
	anchorCache         *ttlcache.Cache[AIAnchorKey, aiAnchorCacheValue]
	eventBus            *hub.Hub
	repository          repositories.IHeartbeatRepository
	languageMappingSrvc ILanguageMappingService
	cacheLock           *sync.RWMutex
	countLock           *sync.Mutex
}

func NewHeartbeatService(heartbeatRepo repositories.IHeartbeatRepository, languageMappingService ILanguageMappingService) *HeartbeatService {
	c := ttlcache.New[string, any](
		ttlcache.WithTTL[string, any](24*time.Hour),
		ttlcache.WithDisableTouchOnHit[string, any](),
	)
	go c.Start()

	countCache := ttlcache.New[string, int64](
		ttlcache.WithTTL[string, int64](24*time.Hour),
		ttlcache.WithDisableTouchOnHit[string, int64](),
	)
	go countCache.Start()

	anchorCache := ttlcache.New[AIAnchorKey, aiAnchorCacheValue](
		ttlcache.WithTTL[AIAnchorKey, aiAnchorCacheValue](aiAnchorCacheTTl),
		ttlcache.WithDisableTouchOnHit[AIAnchorKey, aiAnchorCacheValue](),
	)
	go anchorCache.Start()

	srv := &HeartbeatService{
		config:              config.Get(),
		cache:               c,
		countCache:          countCache,
		anchorCache:         anchorCache,
		eventBus:            config.EventBus(),
		repository:          heartbeatRepo,
		languageMappingSrvc: languageMappingService,
		cacheLock:           &sync.RWMutex{}, // if this turns out as a bottleneck, we might switch to per-user caches organized in a map
		countLock:           &sync.Mutex{},
	}

	// using event hub is an unnecessary indirection here, however, we might
	// potentially need heartbeat events elsewhere throughout the application some time
	// so it's more consistent to already have it this way
	sub1 := srv.eventBus.Subscribe(0, config.EventHeartbeatCreate)
	go func(sub *hub.Subscription) {
		for m := range sub.Receiver {
			heartbeat := m.Fields[config.FieldPayload].(*models.Heartbeat)
			srv.incrementCount(srv.countByUserCacheKey(heartbeat.UserID), 1) // increment doesn't update expiration time
			srv.incrementCount(srv.countTotalCacheKey(), 1)
			srv.checkInvalidateRangeCache(heartbeat)
			srv.updateLatestHeartbeatCache(heartbeat)
		}
	}(&sub1)

	return srv
}

func (srv *HeartbeatService) incrementCount(key string, delta int64) {
	srv.countLock.Lock()
	defer srv.countLock.Unlock()
	if item := srv.countCache.Get(key); item != nil {
		srv.countCache.Set(key, item.Value()+delta, ttlcache.PreviousOrDefaultTTL)
	}
}

func (srv *HeartbeatService) Insert(heartbeat *models.Heartbeat) error {
	heartbeats, anchors := srv.normalizeAIHeartbeats([]*models.Heartbeat{heartbeat})
	hb := heartbeats[0]
	srv.updateEntityUserCacheByHeartbeat(hb)
	err := srv.repository.InsertBatch([]*models.Heartbeat{hb})
	if err == nil {
		srv.cacheAIAnchors(anchors)
	}
	return err
}

func (srv *HeartbeatService) InsertBatch(heartbeats []*models.Heartbeat) error {
	if len(heartbeats) == 0 {
		return nil
	}

	hashes := datastructure.New[string]()

	// https://github.com/muety/wakapi/issues/139
	filteredHeartbeats := make([]*models.Heartbeat, 0, len(heartbeats))
	for _, hb := range heartbeats {
		if !hashes.Contain(hb.Hash) {
			hb = hb.Sanitize()
			filteredHeartbeats = append(filteredHeartbeats, hb)
			hashes.Add(hb.Hash)
		}
	}

	normalizedHeartbeats, anchors := srv.normalizeAIHeartbeats(filteredHeartbeats)
	for _, hb := range normalizedHeartbeats {
		srv.updateEntityUserCacheByHeartbeat(hb)
	}

	err := srv.repository.InsertBatch(normalizedHeartbeats)
	if err == nil {
		srv.cacheAIAnchors(anchors)
		go srv.notifyBatch(normalizedHeartbeats)
	}
	return err
}

// NormalizeAIHeartbeats normalizes existing (app, ai coding) heartbeats of a user in the given range using forward-fill "anchors" (actual file heartbeats or "rewritten" former ai heartbeats)
// Updates only changed rows and returns number of changed heartbeats
func (srv *HeartbeatService) NormalizeAIHeartbeats(user *models.User, from, to time.Time) (int, error) {
	if user == nil || !to.After(from) {
		return 0, nil
	}

	timeout := user.HeartbeatsTimeout()
	if timeout <= 0 {
		timeout = models.DefaultHeartbeatsTimeout
	}

	candidateFilter := map[string][]string{
		"type": {models.HeartbeatTypeFile, models.HeartbeatTypeApp},
	}

	// seed anchors from the overlap window before the normalization range
	seedRows, err := srv.repository.GetAllWithinByFilters(from.Add(-timeout), from, user, candidateFilter)
	if err != nil {
		return 0, err
	}
	sort.SliceStable(seedRows, func(i, j int) bool {
		return compareHeartbeat(seedRows[i], seedRows[j])
	})

	anchors := make(map[string]AIAnchor)
	for _, hb := range seedRows {
		if !isAIAnchorCandidate(hb) {
			continue
		}
		if shouldReplaceAnchor(anchors[hb.Project], hb) {
			anchors[hb.Project] = mapAnchorFromHeartbeat(hb)
		}
	}

	changedTotal := 0
	touchedProjects := make(map[string]struct{})
	defer func() {
		if len(touchedProjects) > 0 {
			srv.invalidateNormalizationCaches(user.ID, touchedProjects)
		}
	}()

	for chunkFrom := from; chunkFrom.Before(to); {
		chunkTo := chunkFrom.Add(aiNormalizationChunkSize)
		if chunkTo.After(to) {
			chunkTo = to
		}

		candidates, err := srv.repository.GetAllWithinByFilters(chunkFrom, chunkTo, user, candidateFilter)
		if err != nil {
			return changedTotal, err
		}

		if len(candidates) > 0 {
			normalized, nextAnchors := ReattributeAIHeartbeats(candidates, anchors, timeout)
			anchors = nextAnchors

			originalByID := make(map[uint64]*models.Heartbeat, len(candidates))
			for _, hb := range candidates {
				originalByID[hb.ID] = hb
			}

			changed := make([]*models.Heartbeat, 0)
			for _, hb := range normalized {
				if !hb.IsAIHeartbeat() {
					continue
				}
				touchedProjects[hb.Project] = struct{}{}

				original, ok := originalByID[hb.ID]
				if !ok {
					continue
				}
				if original.Entity == hb.Entity && original.Language == hb.Language && original.Branch == hb.Branch {
					continue
				}
				changed = append(changed, hb)
			}

			if len(changed) > 0 {
				if err := srv.repository.UpdateColumnsBatch(changed, "entity", "language", "branch"); err != nil {
					return changedTotal, err
				}
				changedTotal += len(changed)
			}
		}

		chunkFrom = chunkTo
	}

	return changedTotal, nil
}

func (srv *HeartbeatService) Count(approximate bool) (int64, error) {
	if item := srv.countCache.Get(srv.countTotalCacheKey()); item != nil {
		return item.Value(), nil
	}
	count, err := srv.repository.Count(approximate)
	if err == nil {
		srv.countCache.Set(srv.countTotalCacheKey(), count, srv.countCacheTtl())
	}
	return count, err
}

func (srv *HeartbeatService) CountByUser(user *models.User) (int64, error) {
	key := srv.countByUserCacheKey(user.ID)
	if item := srv.countCache.Get(key); item != nil {
		return item.Value(), nil
	}
	count, err := srv.repository.CountByUser(user)
	if err == nil {
		srv.countCache.Set(key, count, srv.countCacheTtl())
	}
	return count, err
}

func (srv *HeartbeatService) CountByUsers(users []*models.User) ([]*models.CountByUser, error) {
	missingUsers := make([]*models.User, 0, len(users))
	userCounts := make([]*models.CountByUser, 0, len(users))

	for _, u := range users {
		key := srv.countByUserCacheKey(u.ID)
		if item := srv.countCache.Get(key); item != nil {
			userCounts = append(userCounts, &models.CountByUser{User: u.ID, Count: item.Value()})
		} else {
			missingUsers = append(missingUsers, u)
		}
	}

	counts, err := srv.repository.CountByUsers(missingUsers)
	if err != nil {
		return nil, err
	}

	for _, uc := range counts {
		key := srv.countByUserCacheKey(uc.User)
		srv.countCache.Set(key, uc.Count, srv.countCacheTtl())
		userCounts = append(userCounts, uc)
	}

	return userCounts, nil
}

func (srv *HeartbeatService) GetAllWithin(from, to time.Time, user *models.User) ([]*models.Heartbeat, error) {
	heartbeats, err := srv.repository.GetWithin(from, to, user)
	if err != nil {
		return nil, err
	}
	return srv.augmented(heartbeats, user.ID)
}

func (srv *HeartbeatService) StreamAllWithin(from, to time.Time, user *models.User) (chan *models.Heartbeat, error) {
	languageMapping, err := srv.languageMappingSrvc.ResolveByUser(user.ID)
	if err != nil {
		return nil, err
	}

	c, err := srv.repository.StreamWithin(from, to, user)
	if err != nil {
		return nil, err
	}
	return srv.augmentedAsync(c, languageMapping)
}

func (srv *HeartbeatService) StreamAllWithinRaw(from, to time.Time, user *models.User, opts ...repositories.QueryOption) (chan *models.Heartbeat, error) {
	return srv.repository.StreamWithin(from, to, user, opts...) // no augmentation
}

func (srv *HeartbeatService) GetAllWithinByFilters(from, to time.Time, user *models.User, filters *models.Filters) ([]*models.Heartbeat, error) {
	heartbeats, err := srv.repository.GetAllWithinByFilters(from, to, user, srv.filtersToColumnMap(filters))
	if err != nil {
		return nil, err
	}
	return srv.augmented(heartbeats, user.ID)
}

func (srv *HeartbeatService) StreamAllWithinByFilters(from, to time.Time, user *models.User, filters *models.Filters) (chan *models.Heartbeat, error) {
	languageMapping, err := srv.languageMappingSrvc.ResolveByUser(user.ID)
	if err != nil {
		return nil, err
	}

	c, err := srv.repository.StreamWithinByFilters(from, to, user, srv.filtersToColumnMap(filters))
	if err != nil {
		return nil, err
	}
	return srv.augmentedAsync(c, languageMapping)
}

func (srv *HeartbeatService) GetLatestByUser(user *models.User, skipCache bool) (*models.Heartbeat, error) {
	cacheKey := srv.latestByUserCacheKey(user.ID)
	if !skipCache {
		if item := srv.cache.Get(cacheKey); item != nil {
			srv.cacheLock.RLock()
			defer srv.cacheLock.RUnlock()
			return item.Value().(*models.Heartbeat), nil
		}
	}

	heartbeat, err := srv.repository.GetLatestByUser(user)
	if err != nil {
		return nil, err
	}

	// cache even when no row was found
	// such an entry is treated as time-zero by refreshLatestCacheEntry and hence upgraded automatically once a heartbeat arrives
	srv.cacheLock.Lock()
	defer srv.cacheLock.Unlock()
	srv.cache.Set(cacheKey, cloneHeartbeat(heartbeat), ttlcache.DefaultTTL)
	return heartbeat, nil
}

func (srv *HeartbeatService) GetLatestByOriginAndUser(origin string, user *models.User) (*models.Heartbeat, error) {
	return srv.repository.GetLatestByOriginAndUser(origin, user)
}

func (srv *HeartbeatService) GetLatestByFilters(user *models.User, filters *models.Filters, skipCache bool, from time.Time) (*models.Heartbeat, error) {
	columnMap := srv.filtersToColumnMap(filters)

	// cached because see above (GetLatestByUser); cache misses are served by idx_user_project_time
	projectFilter, isSingleProjectFilter := isSingleProjectFilter(columnMap)
	cacheable := isSingleProjectFilter && from.IsZero()
	cacheKey := srv.latestByProjectCacheKey(user.ID, projectFilter)

	if cacheable && !skipCache {
		if item := srv.cache.Get(cacheKey); item != nil {
			srv.cacheLock.RLock()
			defer srv.cacheLock.RUnlock()
			return item.Value().(*models.Heartbeat), nil
		}
	}

	heartbeat, err := srv.repository.GetLatestByFilters(user, columnMap, from)
	if err != nil {
		return nil, err
	}

	if cacheable {
		srv.cacheLock.Lock()
		defer srv.cacheLock.Unlock()
		if heartbeat != nil {
			srv.cache.Set(cacheKey, cloneHeartbeat(heartbeat), ttlcache.DefaultTTL)
		} else {
			// cache misses (typed-nil sentinel) as well
			// the sentinel is treated as time-zero by refreshLatestCacheEntry and hence upgraded automatically once a heartbeat for that project arrives
			srv.cache.Set(cacheKey, heartbeat, ttlcache.DefaultTTL)
		}
	}
	return heartbeat, nil
}

func (srv *HeartbeatService) GetFirstAll() ([]*models.TimeByUser, error) {
	return srv.repository.GetFirstAll()
}

func (srv *HeartbeatService) GetLastAll() ([]*models.TimeByUser, error) {
	return srv.repository.GetLastAll()
}

func (srv *HeartbeatService) GetFirstByUser(user *models.User) (time.Time, error) {
	cacheKey := srv.getUserFirstCacheKey(user.ID)
	if item := srv.cache.Get(cacheKey); item != nil {
		return item.Value().(time.Time), nil
	}

	result, err := srv.repository.GetRangeByUser(user)
	if err != nil {
		return time.Time{}, err
	}

	srv.cache.Set(cacheKey, result.First.T(), ttlcache.NoTTL)
	return result.First.T(), nil
}

func (srv *HeartbeatService) GetLastByUser(user *models.User) (time.Time, error) {
	cacheKey := srv.getUserLastCacheKey(user.ID)
	if item := srv.cache.Get(cacheKey); item != nil {
		return item.Value().(time.Time), nil
	}

	result, err := srv.repository.GetRangeByUser(user)
	if err != nil {
		return time.Time{}, err
	}

	srv.cache.Set(cacheKey, result.Last.T(), ttlcache.DefaultTTL)
	return result.Last.T(), nil
}

func (srv *HeartbeatService) GetRangeByUser(user *models.User) (*models.RangeByUser, error) {
	return srv.repository.GetRangeByUser(user)
}

func (srv *HeartbeatService) GetEntitySetByUser(entityType uint8, userId string) ([]string, error) {
	cacheKey := srv.getEntityUserCacheKey(entityType, userId)
	if item := srv.cache.Get(cacheKey); item != nil {
		srv.cacheLock.RLock()
		defer srv.cacheLock.RUnlock()
		return item.Value().(datastructure.Set[string]).Values(), nil
	}

	results, err := srv.repository.GetEntitySetByUser(entityType, userId)
	if err != nil {
		return nil, err
	}

	filtered := make([]string, 0, len(results))
	for _, r := range results {
		if strings.TrimSpace(r) != "" {
			filtered = append(filtered, r)
		}
	}

	srv.cache.Set(cacheKey, datastructure.New(filtered...), ttlcache.DefaultTTL)
	return filtered, nil
}

func (srv *HeartbeatService) DeleteBefore(t time.Time) error {
	go srv.flushCaches()
	return srv.repository.DeleteBefore(t)
}

func (srv *HeartbeatService) DeleteByUser(user *models.User) error {
	go srv.flushCaches()
	return srv.repository.DeleteByUser(user)
}

func (srv *HeartbeatService) DeleteByUserBefore(user *models.User, t time.Time) error {
	go srv.flushCaches()
	return srv.repository.DeleteByUserBefore(user, t)
}

// GetUserAgentsByUser returns a list of all user agents that have been recorded for the given user.
func (srv *HeartbeatService) GetUserAgentsByUser(user *models.User) ([]*models.UserAgent, error) {
	userAgents, err := srv.repository.GetUserAgentsByUser(user)
	if err != nil {
		return nil, err
	}
	for _, ua := range userAgents {
		ua.WithId()
	}
	return userAgents, nil
}

func (srv *HeartbeatService) augmented(heartbeats []*models.Heartbeat, userId string) ([]*models.Heartbeat, error) {
	languageMapping, err := srv.languageMappingSrvc.ResolveByUser(userId)
	if err != nil {
		return nil, err
	}
	for i := range heartbeats {
		heartbeats[i].Augment(languageMapping)
	}
	return heartbeats, nil
}

func (srv *HeartbeatService) augmentedAsync(in chan *models.Heartbeat, languageMapping map[string]string) (chan *models.Heartbeat, error) {
	// if this method made the query to fetch langauge mapping itself, it would produce a dead loop in case there are less than 2 database connections
	out := make(chan *models.Heartbeat)
	go func(in, out chan *models.Heartbeat) {
		defer close(out)
		for hb := range in {
			hb.Augment(languageMapping)
			out <- hb
		}
	}(in, out)
	return out, nil
}

func (srv *HeartbeatService) getEntityUserCacheKey(entityType uint8, userId string) string {
	return fmt.Sprintf("entity_set_%d_%s", entityType, userId)
}

func (srv *HeartbeatService) getUserFirstCacheKey(userId string) string {
	return fmt.Sprintf("user_first_%s", userId)
}

func (srv *HeartbeatService) getUserLastCacheKey(userId string) string {
	return fmt.Sprintf("user_last_%s", userId)
}

func (srv *HeartbeatService) latestByUserCacheKey(userId string) string {
	return fmt.Sprintf("latest_heartbeat_user_%s", userId)
}

func (srv *HeartbeatService) latestByProjectCacheKey(userId, project string) string {
	return fmt.Sprintf("latest_heartbeat_project_%s_%s", userId, project)
}

func (srv *HeartbeatService) updateEntityUserCache(entityType uint8, entityKey string, userId string) {
	cacheKey := srv.getEntityUserCacheKey(entityType, userId)
	if item := srv.cache.Get(cacheKey); item != nil {
		entitySet := item.Value().(datastructure.Set[string])

		srv.cacheLock.Lock()
		defer srv.cacheLock.Unlock()

		if !entitySet.Contain(entityKey) {
			entitySet.Add(entityKey)
			// new project / language / ..., which is not yet present in cache, arrived as part of a heartbeats
			// -> update cache instead of just invalidating it, because rebuilding is expensive here
			srv.cache.Set(cacheKey, entitySet, ttlcache.NoTTL)
		}
	}
}

func (srv *HeartbeatService) updateEntityUserCacheByHeartbeat(hb *models.Heartbeat) {
	srv.updateEntityUserCache(models.SummaryProject, hb.Project, hb.UserID)
	srv.updateEntityUserCache(models.SummaryLanguage, hb.Language, hb.UserID)
	srv.updateEntityUserCache(models.SummaryEditor, hb.Editor, hb.UserID)
	srv.updateEntityUserCache(models.SummaryOS, hb.OperatingSystem, hb.UserID)
	srv.updateEntityUserCache(models.SummaryMachine, hb.Machine, hb.UserID)
	srv.updateEntityUserCache(models.SummaryBranch, hb.Branch, hb.UserID)
	srv.updateEntityUserCache(models.SummaryEntity, hb.Entity, hb.UserID)
	srv.updateEntityUserCache(models.SummaryCategory, hb.Category, hb.UserID)
	srv.updateEntityUserCache(models.SummaryAiModel, hb.AIModel, hb.UserID)
}

func (srv *HeartbeatService) notifyBatch(heartbeats []*models.Heartbeat) {
	for _, hb := range heartbeats {
		srv.eventBus.Publish(hub.Message{
			Name:   config.EventHeartbeatCreate,
			Fields: map[string]interface{}{config.FieldPayload: hb},
		})
	}
}

func (srv *HeartbeatService) flushCaches() {
	srv.cache.DeleteAll()
	srv.countCache.DeleteAll()
	srv.anchorCache.DeleteAll()
}

func (srv *HeartbeatService) invalidateNormalizationCaches(userID string, projects map[string]struct{}) {
	srv.cache.Delete(srv.getEntityUserCacheKey(models.SummaryLanguage, userID))
	srv.cache.Delete(srv.getEntityUserCacheKey(models.SummaryBranch, userID))
	srv.cache.Delete(srv.getEntityUserCacheKey(models.SummaryEntity, userID))
	srv.cache.Delete(srv.latestByUserCacheKey(userID))

	for project := range projects {
		srv.cache.Delete(srv.latestByProjectCacheKey(userID, project))
		srv.anchorCache.Delete(AIAnchorKey{UserID: userID, Project: project})
	}
}

func (srv *HeartbeatService) countByUserCacheKey(userId string) string {
	return fmt.Sprintf("%s--hearbeat-count", userId)
}

func (srv *HeartbeatService) countTotalCacheKey() string {
	return "heartbeat-count"
}

func (srv *HeartbeatService) countCacheTtl() time.Duration {
	return time.Duration(srv.config.App.CountCacheTTLMin) * time.Minute
}

func (srv *HeartbeatService) filtersToColumnMap(filters *models.Filters) map[string][]string {
	columnMap := map[string][]string{}
	for _, t := range models.NativeSummaryTypes() {
		f := filters.ResolveType(t)
		if len(*f) > 0 {
			columnMap[models.GetEntityColumn(t)] = *f
		}
	}
	return columnMap
}

func (srv *HeartbeatService) checkInvalidateRangeCache(newHeartbeat *models.Heartbeat) {
	keyFirst, keyLast := srv.getUserFirstCacheKey(newHeartbeat.UserID), srv.getUserLastCacheKey(newHeartbeat.UserID)

	if item := srv.cache.Get(keyFirst); item != nil && newHeartbeat.Time.T().Before(item.Value().(time.Time)) {
		srv.cache.Delete(keyFirst)
	}

	if item := srv.cache.Get(keyLast); item != nil && newHeartbeat.Time.T().After(item.Value().(time.Time)) {
		srv.cache.Delete(keyLast)
	}
}

// updateLatestHeartbeatCache keeps the latest heartbeat-cache entries along the user and (user, project) dimensions up to date, analogous to how checkInvalidateRangeCache
// like updateEntityUserCache, it only refreshes entries that are already populated, rather than eagerly creating one for every heartbeat seen
func (srv *HeartbeatService) updateLatestHeartbeatCache(newHeartbeat *models.Heartbeat) {
	srv.refreshLatestCacheEntry(srv.latestByUserCacheKey(newHeartbeat.UserID), newHeartbeat)
	srv.refreshLatestCacheEntry(srv.latestByProjectCacheKey(newHeartbeat.UserID, newHeartbeat.Project), newHeartbeat)
}

func (srv *HeartbeatService) refreshLatestCacheEntry(key string, newHeartbeat *models.Heartbeat) {
	srv.cacheLock.Lock() // write lock throughout, as this is a read-modify-write operation
	defer srv.cacheLock.Unlock()

	item := srv.cache.Get(key)
	if item == nil {
		return // intentionally don't pre-fill cache from incoming heartbeats, because we can't be sure there are no newer ones in the databaes
	}
	// a cached nil pointer (or zero-value struct) indicates "known to have no heartbeats" and is effectively time-zero, i.e. always replaced
	if latest, ok := item.Value().(*models.Heartbeat); ok && (latest == nil || newHeartbeat.Time.T().After(latest.Time.T())) {
		srv.cache.Set(key, cloneHeartbeat(newHeartbeat), ttlcache.DefaultTTL)
	}
}

// normalizeAIHeartbeats returns a copy of heartbeats in input order with (app, ai coding) heartbeats normalized
// (constant entity value stamped, empty language / branch forward-filled from the latest anchor within timeout) and the anchors to cache once the heartbeats have been persisted
func (srv *HeartbeatService) normalizeAIHeartbeats(heartbeats []*models.Heartbeat) ([]*models.Heartbeat, map[AIAnchorKey]AIAnchor) {
	result := make([]*models.Heartbeat, len(heartbeats))
	copy(result, heartbeats)

	byUser := make(map[string][]int) // user -> heartbeats slice indexes
	for i, hb := range heartbeats {
		if hb == nil || hb.Origin == models.HeartbeatOriginWakatime {
			continue
		}
		byUser[hb.UserID] = append(byUser[hb.UserID], i)
	}

	updatedAnchors := make(map[AIAnchorKey]AIAnchor)
	for userID, indices := range byUser {
		sort.SliceStable(indices, func(i, j int) bool {
			return compareHeartbeat(heartbeats[indices[i]], heartbeats[indices[j]])
		})

		timeout := models.DefaultHeartbeatsTimeout
		for _, i := range indices {
			if hb := heartbeats[i]; hb.User != nil {
				timeout = hb.User.HeartbeatsTimeout()
				break
			}
		}

		localAnchors := make(map[string]AIAnchor) // for chronological chaining within this batch
		for _, i := range indices {
			hb := heartbeats[i]
			if hb.Type == models.HeartbeatTypeFile {
				if shouldReplaceAnchor(localAnchors[hb.Project], hb) {
					localAnchors[hb.Project] = mapAnchorFromHeartbeat(hb)
				}
				continue
			}
			if !hb.IsAIHeartbeat() {
				continue
			}

			anchor, ok := localAnchors[hb.Project]
			ok = ok && isValidAIAnchor(anchor, hb.Time.T(), timeout)
			if resolved, resolvedOk := srv.resolveAIAnchor(userID, hb.Project, hb.Time.T(), timeout); resolvedOk && (!ok || resolved.Time.After(anchor.Time)) {
				anchor, ok = resolved, true
				localAnchors[hb.Project] = anchor // local now not actually "local" anymore
			}

			hbNew := reattributeAIHeartbeat(hb, anchor, ok, timeout)
			result[i] = hbNew
			// normalized AI heartbeats can also become anchors, chaining / "bridging" metadata through the session
			if isAIAnchorCandidate(hbNew) && shouldReplaceAnchor(localAnchors[hbNew.Project], hbNew) {
				localAnchors[hbNew.Project] = mapAnchorFromHeartbeat(hbNew)
			}
		}

		for project, anchor := range localAnchors {
			updatedAnchors[AIAnchorKey{UserID: userID, Project: project}] = anchor
		}
	}

	return result, updatedAnchors // new anchors found in this slice
}

// resolveAIAnchor looks up latest anchor for a project within timeout, checking first and falling back to database on a miss
func (srv *HeartbeatService) resolveAIAnchor(userID, project string, at time.Time, timeout time.Duration) (AIAnchor, bool) {
	key := AIAnchorKey{UserID: userID, Project: project}

	if item := srv.anchorCache.Get(key); item != nil {
		cached := item.Value()
		if !cached.Found {
			if !at.Before(cached.Anchor.Time) && !at.After(cached.ValidUntil) {
				return AIAnchor{}, false // cached empty query
			}
		} else if isValidAIAnchor(cached.Anchor, at, timeout) && !at.After(cached.ValidUntil) {
			return cached.Anchor, true
		}
	}

	horizon := at.Add(timeout) // know the latest anchor up to the point where the resolved anchor would expire
	hb, err := srv.fetchLatestAIAnchor(userID, project, at.Add(-timeout), horizon)
	if err != nil {
		slog.Error("failed to fetch latest anchor for AI heartbeat normalization", "error", err, "user_id", userID, "project", project)
		return AIAnchor{}, false
	}
	if hb == nil {
		if item := srv.anchorCache.Get(key); item == nil || (!item.Value().Found && !at.Before(item.Value().Anchor.Time)) {
			srv.anchorCache.Set(key, aiAnchorCacheValue{Anchor: AIAnchor{Time: at}, ValidUntil: horizon}, aiAnchorCacheNegativeTtl) // cache negative result for a short period to prevent repeated db lookups
		}
		return AIAnchor{}, false
	}

	anchor := mapAnchorFromHeartbeat(hb)
	if item := srv.anchorCache.Get(key); item == nil || !item.Value().Found || !item.Value().Anchor.Time.After(anchor.Time) {
		srv.anchorCache.Set(key, aiAnchorCacheValue{Anchor: anchor, Found: true, ValidUntil: horizon}, aiAnchorCacheTTl)
	}
	if anchor.Time.After(at) {
		histHb, err := srv.fetchLatestAIAnchor(userID, project, at.Add(-timeout), at)
		if err != nil {
			slog.Error("failed to fetch latest anchor for AI heartbeat normalization", "error", err, "user_id", userID, "project", project)
			return AIAnchor{}, false
		}
		if histHb == nil {
			return AIAnchor{}, false
		}
		return mapAnchorFromHeartbeat(histHb), true
	}
	return anchor, true
}

func (srv *HeartbeatService) fetchLatestAIAnchor(userID, project string, from, to time.Time) (*models.Heartbeat, error) {
	// find actual file heartbeat (coding, ai coding, any other category)
	fileHb, err := srv.repository.GetLatestByUserWithin(userID, map[string][]string{
		"project": {project},
		"type":    {models.HeartbeatTypeFile},
	}, from, to)
	if err != nil {
		return nil, err
	}

	// find already normalized ai app heartbeat from a previous run (-> can contribute to the chain too)
	aiFilters := map[string][]string{
		"project": {project},
		"type":    {models.HeartbeatTypeApp},
		"entity":  {models.UnassignedAIAgentSessionEntity},
	}
	aiHb, err := srv.repository.GetLatestByUserWithin(userID, aiFilters, from, to)
	if err != nil {
		return nil, err
	}
	if aiHb != nil && aiHb.Language == "" && aiHb.Branch == "" {
		candidates, err := srv.repository.GetAllWithinByFilters(from, to.Add(time.Second), &models.User{ID: userID}, aiFilters)
		if err != nil {
			return nil, err
		}
		aiHb = nil
		for _, candidate := range candidates {
			if candidate.Time.T().After(to) || !isAIAnchorCandidate(candidate) {
				continue
			}
			if aiHb == nil || compareHeartbeat(aiHb, candidate) {
				aiHb = candidate
			}
		}
	}

	if fileHb == nil {
		return aiHb, nil
	}
	if aiHb != nil && aiHb.Time.T().After(fileHb.Time.T()) {
		return aiHb, nil
	}
	return fileHb, nil
}

// cacheAIAnchors stores anchors seen or resolved during a normalization run after the corresponding heartbeats were persisted successfully
func (srv *HeartbeatService) cacheAIAnchors(anchors map[AIAnchorKey]AIAnchor) {
	for key, anchor := range anchors {
		if anchor.Language == "" && anchor.Branch == "" {
			continue
		}
		validThrough := anchor.Time
		if item := srv.anchorCache.Get(key); item != nil {
			v := item.Value()
			if v.Found {
				if !anchor.Time.After(v.Anchor.Time) {
					continue
				}
				if !v.ValidUntil.IsZero() && !anchor.Time.After(v.ValidUntil) {
					validThrough = v.ValidUntil
				}
			}
		}
		srv.anchorCache.Set(key, aiAnchorCacheValue{Anchor: anchor, Found: true, ValidUntil: validThrough}, aiAnchorCacheTTl)
	}
}

// ReattributeAIHeartbeats returns a new chronologically sorted slice with AI heartbeats normalized and forward-filled from seedAnchors
func ReattributeAIHeartbeats(hbs []*models.Heartbeat, seedAnchors map[string]AIAnchor, timeout time.Duration) ([]*models.Heartbeat, map[string]AIAnchor) {
	hbsOrdered := make([]*models.Heartbeat, len(hbs))
	copy(hbsOrdered, hbs)

	sort.SliceStable(hbsOrdered, func(i, j int) bool {
		return compareHeartbeat(hbsOrdered[i], hbsOrdered[j])
	})

	anchors := make(map[string]AIAnchor, len(seedAnchors))
	maps.Copy(anchors, seedAnchors)

	result := make([]*models.Heartbeat, len(hbsOrdered))
	for i, hb := range hbsOrdered {
		if hb.IsAIHeartbeat() {
			anchor, ok := anchors[hb.Project]
			ok = ok && isValidAIAnchor(anchor, hb.Time.T(), timeout)
			normalized := reattributeAIHeartbeat(hb, anchor, ok, timeout)
			result[i] = normalized
			if isAIAnchorCandidate(normalized) && shouldReplaceAnchor(anchors[normalized.Project], normalized) {
				anchors[normalized.Project] = mapAnchorFromHeartbeat(normalized)
			}
		} else {
			result[i] = hb
			if hb.Type == models.HeartbeatTypeFile && shouldReplaceAnchor(anchors[hb.Project], hb) {
				anchors[hb.Project] = mapAnchorFromHeartbeat(hb)
			}
		}
	}

	return result, anchors
}

// reattributeAIHeartbeat returns a shallow copy of hb with its entity normalized and empty language / branch fields forward-filled from anchor if it is within timeout
func reattributeAIHeartbeat(hb *models.Heartbeat, anchor AIAnchor, hasAnchor bool, timeout time.Duration) *models.Heartbeat {
	normalized := *hb
	normalized.Entity = models.UnassignedAIAgentSessionEntity
	if hasAnchor && isValidAIAnchor(anchor, hb.Time.T(), timeout) {
		// hash deliberately left untouched (dedup key derived from the original client payload)
		if normalized.Language == "" {
			normalized.Language = anchor.Language
		}
		if normalized.Branch == "" {
			normalized.Branch = anchor.Branch
		}
	}
	return &normalized
}

func compareHeartbeat(a, b *models.Heartbeat) bool {
	ta, tb := a.Time.T(), b.Time.T()
	if !ta.Equal(tb) {
		return ta.Before(tb)
	}
	// prefer file heartbeats over AI heartbeats at same timestamp
	aIsFile, bIsFile := a.Type == models.HeartbeatTypeFile, b.Type == models.HeartbeatTypeFile
	if aIsFile != bIsFile {
		return aIsFile
	}
	return a.ID < b.ID
}

func mapAnchorFromHeartbeat(hb *models.Heartbeat) AIAnchor {
	return AIAnchor{Time: hb.Time.T(), Language: hb.Language, Branch: hb.Branch}
}

func isAIAnchorCandidate(hb *models.Heartbeat) bool {
	if hb.Type == models.HeartbeatTypeFile {
		return true
	}
	return hb.IsNormalizedAIHeartbeat() && (hb.Language != "" || hb.Branch != "")
}

func shouldReplaceAnchor(current AIAnchor, hb *models.Heartbeat) bool {
	t := hb.Time.T()
	if current.Time.IsZero() || t.After(current.Time) {
		return true
	}
	return t.Equal(current.Time) && hb.Type == models.HeartbeatTypeFile
}

func isValidAIAnchor(anchor AIAnchor, at time.Time, timeout time.Duration) bool {
	return !anchor.Time.IsZero() && !anchor.Time.After(at) && at.Sub(anchor.Time) <= timeout
}

// isSingleProjectFilter tells whether the given repository filter map consists of exactly one entry, which is a single project value
func isSingleProjectFilter(columnMap map[string][]string) (string, bool) {
	if len(columnMap) != 1 {
		return "", false
	}
	values, isProject := columnMap[models.GetEntityColumn(models.SummaryProject)]
	if !isProject || len(values) != 1 {
		return "", false
	}
	return values[0], true
}

func cloneHeartbeat(heartbeat *models.Heartbeat) *models.Heartbeat {
	clone := *heartbeat
	return &clone
}
