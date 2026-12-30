package services

import (
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"github.com/duke-git/lancet/v2/condition"
	datastructure "github.com/duke-git/lancet/v2/datastructure/set"
	"github.com/duke-git/lancet/v2/datetime"
	"github.com/duke-git/lancet/v2/maputil"
	"github.com/duke-git/lancet/v2/slice"
	"github.com/duke-git/lancet/v2/tuple"
	"github.com/jellydator/ttlcache/v3"
	"github.com/leandro-lugaresi/hub"
	"github.com/muety/artifex/v2"
	"github.com/muety/wakapi/config"
	"github.com/muety/wakapi/models"
	"github.com/muety/wakapi/repositories"
)

const heartbeatPadding = 0 * time.Second
const generateDurationsInterval = 12 * time.Hour

// keep in sync with the fields read by NewDurationFromHeartbeat and IsExcludedFromDurations
// related to the perf improvement proposed in https://github.com/muety/wakapi/issues/1025
var heartbeatDurationColumns = []string{
	"user_id", "time", "type", "category", "project", "language", "editor", "branch", "entity", "operating_system", "machine", "ai_model",
}

type DurationService struct {
	config                 *config.Config
	eventBus               *hub.Hub
	repository             repositories.IDurationRepository
	heartbeatService       IHeartbeatService
	userService            IUserService
	languageMappingService ILanguageMappingService
	lastUserJob            map[string]time.Time
	dirtyFrom              *ttlcache.Cache[string, time.Time] // earliest heartbeat per user after which no durations exist yet
	queue                  *artifex.Dispatcher
	pendingLock            sync.Mutex
	pending                datastructure.Set[string] // currently running per-user regeneration jobs
}

func NewDurationService(durationRepository repositories.IDurationRepository, heartbeatService IHeartbeatService, userService IUserService, languageMappingService ILanguageMappingService) *DurationService {
	dirtyFrom := ttlcache.New[string, time.Time](
		ttlcache.WithTTL[string, time.Time](6*time.Hour),
		ttlcache.WithDisableTouchOnHit[string, time.Time](),
	)
	go dirtyFrom.Start()

	srv := &DurationService{
		config:                 config.Get(),
		eventBus:               config.EventBus(),
		heartbeatService:       heartbeatService,
		userService:            userService,
		languageMappingService: languageMappingService,
		repository:             durationRepository,
		dirtyFrom:              dirtyFrom,
		lastUserJob:            make(map[string]time.Time),
		queue:                  config.GetQueue(config.QueueProcessing),
		pending:                datastructure.New[string](),
	}

	// TODO: refactor to updating durations on-the-fly as heartbeats flow in, instead of batch-wise
	sub1 := srv.eventBus.Subscribe(32, config.EventHeartbeatCreate)
	go func(sub *hub.Subscription) {
		for m := range sub.Receiver {
			heartbeat := m.Fields[config.FieldPayload].(*models.Heartbeat)
			user := heartbeat.User

			// clear already existing durations if incoming heartbeat is older
			// this is more or less the durations equivalent of what's being done on a summary level in the summary service's event receiver
			dirtyFromKey := srv.getDirtyFromCacheKey(user.ID)
			dirtyFromItem := srv.dirtyFrom.Get(dirtyFromKey)
			if dirtyFromItem == nil || heartbeat.Time.T().Before(dirtyFromItem.Value()) {
				if err := srv.repository.DeleteByUserAfter(user, heartbeat.Time.T()); err != nil {
					slog.Error("failed to delete durations newer than latest received heartbeat", "error", err, "user_id", user.ID, "heartbeat_id", heartbeat.ID)
				} else {
					srv.dirtyFrom.Set(dirtyFromKey, heartbeat.Time.T(), ttlcache.DefaultTTL)
				}
			}

			// generate new durations every couple of hours
			if t, ok := srv.lastUserJob[user.ID]; !ok || time.Now().Sub(t) > generateDurationsInterval {
				srv.queue.Dispatch(func() {
					srv.Regenerate(user, false)
				})
				srv.lastUserJob[user.ID] = time.Now()
			}
		}
	}(&sub1)

	return srv
}

func (srv *DurationService) Get(from, to time.Time, user *models.User, filters *models.Filters, customTimeout *time.Duration, skipCache bool) (durations models.Durations, err error) {
	// note about "multi-level" durations at different intervals:
	// while durations themselves store the interval (aka. heartbeats timeout) they were computed for, we currently don't support actually storing durations at different intervals
	// if an interval different from the user's preference is requested, recompute durations live from heartbeats and skip cache
	effectiveTimeout := getEffectiveTimeout(user, customTimeout)
	skipCache = skipCache || effectiveTimeout != user.HeartbeatsTimeout() || filters.IsProjectDetails() // related: https://github.com/muety/wakapi/issues/876

	// recompute live
	if skipCache {
		durations, err = srv.getLive(from, to, user, effectiveTimeout, filters.IsProjectDetails())
		if err != nil {
			return nil, err
		}

		languageMappings, _ := srv.languageMappingService.ResolveByUser(user.ID)
		return srv.filter(durations.Augmented(languageMappings), user, filters), nil
	}

	// get cached
	cached, err := srv.getCached(from, to, user, filters)
	if err != nil {
		config.Log().Error("failed to get cached durations", "user", user.ID, "from", from, "to", to, "error", err)
		cached = models.Durations{}
	}
	durations = cached

	// fill missing
	// for simplicity, we assume no missing durations before 'from' or between 'from' and 'to'
	latestTime := srv.getLatestTime(user, cached, filters)
	var (
		missingFrom time.Time
		needLive    bool
	)
	if latestTime.IsZero() {
		if len(cached) == 0 {
			missingFrom = from // everything's missing, recompute everything live from start to end (even if start is zero time)
			needLive = true
		}
	} else if latestTime.Before(to) {
		missingFrom = condition.Ternary(from.After(latestTime), from, latestTime.Add(time.Second)) // some parts are missing
		needLive = true
	} else {
		//nothing missing, cache is complete
	}

	if needLive && (missingFrom.IsZero() || missingFrom.Before(to)) {
		missing, err := srv.getLive(missingFrom, to, user, effectiveTimeout, filters.IsProjectDetails())
		if err != nil {
			return nil, err
		}

		languageMappings, _ := srv.languageMappingService.ResolveByUser(user.ID)
		augmented := missing.Augmented(languageMappings)

		if len(cached) == 0 {
			durations = augmented
		} else {
			durations, err = srv.merge(cached, augmented, user)
			if err != nil {
				return nil, err
			}
		}
	}

	return srv.filter(durations, user, filters), nil
}

func (srv *DurationService) Regenerate(user *models.User, forceAll bool) {
	// regeneration jobs may run concurrently across queues (heartbeat event listener, aggregation, RegenerateAll)
	if !srv.acquirePending(user.ID) {
		config.Log().Warn("skipping regeneration of durations for user, because already running", "user", user.ID)
		return
	}
	defer srv.releasePending(user.ID)

	var from time.Time
	latest, err := srv.repository.GetLatestByUser(user)
	if err == nil && latest != nil && !forceAll {
		from = latest.TimeEnd()
	}

	// short-circuit regeneration for users that have neither persisted durations nor any heartbeats at all
	if !forceAll && from.IsZero() {
		if latestHeartbeat, err := srv.heartbeatService.GetLatestByUser(user, false); err == nil && (latestHeartbeat == nil || latestHeartbeat.Time.T().IsZero()) {
			slog.Info("skipping duration regeneration, because user has neither durations nor heartbeats", "user", user.ID)
			return
		}
	}

	slog.Info("generating ephemeral durations for user up until now", "user", user.ID, "from", from)

	durations, err := srv.Get(from, time.Now(), user, nil, nil, forceAll)
	if err != nil {
		config.Log().Error("failed to regenerate ephemeral durations for user up until now", "user", user.ID, "error", err)
		return
	}
	if len(durations) > 0 && durations[0].Time.T().Before(from) && !forceAll {
		config.Log().Warn("got generated duration before requested min date", "user", user.ID, "time", durations[0].Time.T(), "group_hash", durations[0].GroupHash, "min_date", from)
	}

	if forceAll {
		if err := srv.repository.DeleteByUser(user); err != nil {
			config.Log().Error("failed to delete old durations while generating ephemeral new ones", "user", user.ID, "error", err)
			return
		}
	}

	if err := srv.repository.InsertBatch(durations); err != nil {
		config.Log().Error("failed to persist new ephemeral durations for user", "user", user.ID, "error", err)
		return
	}

	srv.dirtyFrom.Delete(srv.getDirtyFromCacheKey(user.ID))
}

func (srv *DurationService) RegenerateAll() {
	slog.Info("regenerating all durations for all users, this may take a long while")

	users, err := srv.userService.GetAll()
	if err != nil {
		config.Log().Error("failed to fetch users for durations regeneration", "error", err)
		return
	}

	for _, u := range users {
		srv.queue.Dispatch(func() {
			srv.Regenerate(u, true)
		})
	}
}

func (srv *DurationService) DeleteByUser(user *models.User) error {
	return srv.repository.DeleteByUser(user)
}

func (srv *DurationService) DeleteByUserBefore(user *models.User, t time.Time) error {
	return srv.repository.DeleteByUserBefore(user, t)
}

func (srv *DurationService) DeleteByUserAfter(user *models.User, t time.Time) error {
	return srv.repository.DeleteByUserAfter(user, t)
}

func (srv *DurationService) getLatestTime(user *models.User, existingDurations models.Durations, filters *models.Filters) time.Time {
	if filters != nil && !filters.IsEmpty() {
		if latest, err := srv.repository.GetLatestByUser(user); err == nil && latest != nil {
			return latest.TimeEnd()
		}
	}
	if len(existingDurations) > 0 {
		return existingDurations.Last().TimeEnd()
	}
	return time.Time{}
}

func (srv *DurationService) getCached(from, to time.Time, user *models.User, filters *models.Filters) (models.Durations, error) {
	languageMappings, err := srv.languageMappingService.ResolveByUser(user.ID)
	if err != nil {
		return nil, err
	}
	durations, err := srv.repository.GetAllWithinByFilters(from, to, user, srv.filtersToColumnMap(filters))
	if err != nil {
		return nil, err
	}
	return models.Durations(durations).Augmented(languageMappings).Sorted(), nil
}

func (srv *DurationService) getLive(from, to time.Time, user *models.User, interval time.Duration, includeEntities bool) (models.Durations, error) {
	heartbeatsTimeout := interval

	heartbeats, err := srv.heartbeatService.StreamAllWithinRaw(from, to, user, repositories.WithColumns(heartbeatDurationColumns...))
	if err != nil {
		return nil, err
	}

	// Note: (app, ai coding) and (file, ai coding) heartbeats may merge into the same duration group when their remaining metadata matches.
	// This is intended: app heartbeats inherit language / branch from nearby anchor within the timeout and can be considered to represent the same agent activity

	// Aggregation
	// The below logic is approximately (no filtering, no "same day"-check) equivalent to the SQL query at scripts/aggregate_durations_mysql.sql.
	// A Postgres-compatible script was contributed by @cwilby and is available at scripts/aggregate_durations_postgres.sql
	// I'm hesitant to replicate that logic for sqlite (because probably painful to impossible), but we could think about
	// adding a distinction here to use pure-sql aggregation for MySQL and Postgres, and traditional, programmatic aggregation for all other databases.
	var count int
	var latest *models.Duration

	mapping := make(map[string][]*models.Duration)
	entityDurations := make(map[tuple.Tuple2[string, string]]time.Duration)

	for h := range heartbeats {
		if h.IsExcludedFromDurations() {
			continue // keep excluding legacy un-migrated (app, ai coding) heartbeats (see #999).
		}

		if h.User == nil {
			h.User = user
		}

		d1 := models.NewDurationFromHeartbeat(h).WithTimeout(interval)
		if !includeEntities { // related to https://github.com/muety/wakapi/issues/876
			d1 = d1.WithEntityIgnored()
		}
		d1 = d1.Hashed()

		// initialize map entry
		if list, ok := mapping[d1.GroupHash]; !ok || len(list) < 1 {
			mapping[d1.GroupHash] = []*models.Duration{}
		}

		// first heartbeat
		if latest == nil {
			mapping[d1.GroupHash] = append(mapping[d1.GroupHash], d1)
			latest = d1
			continue
		}

		// Skip heartbeats that span across two adjacent summaries (assuming there are no more than 1 summary per day).
		// This is relevant to prevent the time difference between generating summaries from raw heartbeats and aggregating pre-generated summaries.
		// For the latter case, the very last heartbeat of a day won't be counted, so we don't want to count it here either
		sameDay := datetime.BeginOfDay(d1.Time.T().In(user.TZ())).Equal(datetime.BeginOfDay(latest.Time.T().In(user.TZ())))
		dur := condition.Ternary[bool, time.Duration](sameDay, d1.Time.T().Sub(latest.Time.T().Add(latest.Duration)), 0)
		latest.Duration += condition.Ternary[bool, time.Duration](dur < heartbeatsTimeout, dur, heartbeatPadding)

		// Start new "group" if:
		// (a) heartbeats were too far apart each other or,
		// (b) they are of a different entity or,
		// (c) they span across two days
		if dur >= heartbeatsTimeout || latest.GroupHash != d1.GroupHash || !sameDay {
			mapping[d1.GroupHash] = append(mapping[d1.GroupHash], d1)
			latest = d1
		} else {
			latest.NumHeartbeats++
			// TODO: think about how to fix this properly
			// Problem: we don't consider entities (aka. file names) when distinguishing between durations, that is, in other words,
			// durations essentially aggregate heartbeats by (a) by time (squash all heartbeats within <heartbeatsTimeout> and (b) by entity.
			// This conflicts with file-level summaries (as shown on the project details page), because fine-grained file information is lost.
			// As a heuristic, for each duration we keep the file (entity) that was "most prominent" (i.e. was coded on most) with the duration.
			// However, when you code for 10 minutes straight, where you work 6 minutes on file A and 4 minutes on file B, the latter still won't show up in the summary at all.
			// This is a tricky trade-off, because if we changed durations to respect entities as well, we'd end up with much higher cardinality, thus much less "compression" in comparison to raw heartbeats and thus higher compute- and storage load.
			latest = updateDurationEntity(latest, h, entityDurations) // dirty hack
		}

		count++
	}

	durations := slice.Flatten(maputil.Values[string, []*models.Duration](mapping)).([]*models.Duration)

	if len(heartbeats) == 1 && len(durations) == 1 {
		durations[0].Duration = heartbeatPadding
	}

	// note: no need to do language augmentation here, because already done while retrieving heartbeats
	return models.Durations(durations).Sorted(), nil
}

func (srv *DurationService) filter(durations []*models.Duration, user *models.User, filters *models.Filters) models.Durations {
	filtered := make([]*models.Duration, 0, len(durations))

	for _, d := range durations {
		// Even when filters are applied, we'll still have to compute the whole summary first and then filter out non-matching durations.
		// If we fetched only matching heartbeats in the first place, there will be false positive gaps (see heartbeatsTimeout)
		// in case the user worked on different projects in parallel.
		// See https://github.com/muety/wakapi/issues/535, https://github.com/muety/wakapi/issues/716
		if filters != nil && !filters.MatchDuration(d) {
			continue
		}
		if user.ExcludeUnknownProjects && d.Project == "" {
			continue
		}

		filtered = append(filtered, d)
	}

	return filtered
}

func (srv *DurationService) merge(d1, d2 models.Durations, user *models.User) (models.Durations, error) {
	if len(d1) == 0 {
		return d2, nil
	}
	if len(d2) == 0 {
		return d1, nil
	}

	// d1 and d2 are assumed to be sorted by time and distinct
	middleLeft, middleRight := d1.Last(), d2.First()
	if middleRight.Time.T().Before(middleLeft.TimeEnd()) {
		return nil, errors.New("failed to merge durations due to overlap")
	}

	merged := make(models.Durations, 0, len(d1)+len(d2))
	merged = append(merged, d1[0:len(d1)-1]...)

	if diff := middleRight.Time.T().Sub(middleLeft.TimeEnd()); diff < user.HeartbeatsTimeout() {
		if middleLeft.GroupHash == middleRight.GroupHash {
			middleMerged := &(*middleLeft)
			middleMerged.Duration += diff + middleRight.Duration
			middleMerged.NumHeartbeats += middleRight.NumHeartbeats
			middleMerged.Hashed()
			merged = append(merged, middleMerged) // left and right are merged into one
		} else {
			middleLeft.Duration += diff
			middleLeft.Hashed()
			merged = append(merged, middleLeft, middleRight) // left is extended, right is kept
		}
	} else {
		merged = append(merged, middleLeft, middleRight) // both are kept as is
	}

	if len(d2) > 1 {
		merged = append(merged, d2[1:]...)
	}
	return merged, nil
}

func (srv *DurationService) filtersToColumnMap(filters *models.Filters) map[string][]string {
	columnMap := map[string][]string{}

	if filters == nil {
		return columnMap
	}

	for _, t := range models.NativeSummaryTypes() {
		f := filters.ResolveType(t)
		if len(*f) > 0 {
			columnMap[models.GetEntityColumn(t)] = *f
		}
	}

	return columnMap
}

func (srv *DurationService) acquirePending(userId string) bool {
	srv.pendingLock.Lock()
	defer srv.pendingLock.Unlock()

	if srv.pending.Contain(userId) {
		return false
	}
	srv.pending.Add(userId)
	return true
}

func (srv *DurationService) releasePending(userId string) {
	srv.pendingLock.Lock()
	defer srv.pendingLock.Unlock()

	srv.pending.Delete(userId)
}

func getEffectiveTimeout(user *models.User, overrideTimeout *time.Duration) time.Duration {
	if overrideTimeout == nil {
		return user.HeartbeatsTimeout()
	}
	return *overrideTimeout
}

func updateDurationEntity(d *models.Duration, h *models.Heartbeat, entityDurations map[tuple.Tuple2[string, string]]time.Duration) *models.Duration {
	// check if total time for the entity of the given heartbeat exceeds the duration's entity's total time
	// if yes, update duration entity so that it always reflect the "most prominent" entity of this group
	key1 := tuple.NewTuple2(d.GroupHash, h.Entity)
	key2 := tuple.NewTuple2(d.GroupHash, d.Entity)
	if _, ok := entityDurations[key1]; !ok {
		entityDurations[key1] = time.Duration(0)
	}
	entityDurations[key1] += d.Duration
	dur1 := entityDurations[key1]
	dur2 := entityDurations[key2]
	if dur1 > dur2 {
		d.Entity = h.Entity
	}
	return d
}

func (srv *DurationService) getDirtyFromCacheKey(userId string) string {
	return fmt.Sprintf("dirty_from_%s", userId)
}
