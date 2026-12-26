package services

import (
	"fmt"
	"log/slog"
	"strconv"
	"strings"
	"time"

	"github.com/jellydator/ttlcache/v3"
	"github.com/leandro-lugaresi/hub"
	"github.com/muety/artifex/v2"
	"github.com/muety/wakapi/config"
	"github.com/muety/wakapi/helpers"
	"github.com/muety/wakapi/models"
	"github.com/muety/wakapi/repositories"
	"github.com/muety/wakapi/utils"
)

type LeaderboardService struct {
	config         *config.Config
	cache          *ttlcache.Cache[string, any]
	eventBus       *hub.Hub
	repository     repositories.ILeaderboardRepository
	summaryService ISummaryService
	userService    IUserService
	queueDefault   *artifex.Dispatcher
	queueWorkers   *artifex.Dispatcher
	defaultScope   *models.IntervalKey
}

func NewLeaderboardService(leaderboardRepo repositories.ILeaderboardRepository, summaryService ISummaryService, userService IUserService) *LeaderboardService {
	c := ttlcache.New[string, any](
		ttlcache.WithTTL[string, any](6*time.Hour),
		ttlcache.WithDisableTouchOnHit[string, any](),
	)
	go c.Start()

	srv := &LeaderboardService{
		config:         config.Get(),
		cache:          c,
		eventBus:       config.EventBus(),
		repository:     leaderboardRepo,
		summaryService: summaryService,
		userService:    userService,
		queueDefault:   config.GetDefaultQueue(),
		queueWorkers:   config.GetQueue(config.QueueProcessing),
	}

	scope, err := helpers.ParseInterval(srv.config.App.LeaderboardScope)
	if err != nil {
		config.Log().Fatal(err.Error())
	}
	srv.defaultScope = scope

	onUserUpdate := srv.eventBus.Subscribe(0, config.EventUserUpdate)
	go func(sub *hub.Subscription) {
		for m := range sub.Receiver {

			// regenerate leaderboard for updated user, if leaderboard enabled and none present, yet
			user := m.Fields[config.FieldPayload].(*models.User)

			exists, err := srv.ExistsAnyByUser(user.ID)
			if err != nil {
				config.Log().Error("failed to check existing leaderboards upon user update", "error", err)
			}

			if user.PublicLeaderboard && !exists {
				slog.Info("generating leaderboard after settings update", "userID", user.ID)
				srv.ComputeLeaderboard([]*models.User{user}, srv.defaultScope, []uint8{models.SummaryLanguage})
			} else if !user.PublicLeaderboard && exists {
				slog.Info("clearing leaderboard after settings update", "userID", user.ID)
				if err := srv.repository.DeleteByUser(user.ID); err != nil {
					config.Log().Error("failed to clear leaderboard for user", "userID", user.ID, "error", err)
				}
				srv.cache.DeleteAll()
			}
		}
	}(&onUserUpdate)

	return srv
}

func (srv *LeaderboardService) GetDefaultScope() *models.IntervalKey {
	return srv.defaultScope
}

func (srv *LeaderboardService) Schedule() {
	slog.Info("scheduling leaderboard generation")

	generate := func() {
		users, err := srv.userService.GetAllByLeaderboard(true)
		if err != nil {
			config.Log().Error("failed to get users for leaderboard generation", "error", err)
			return
		}
		srv.ComputeLeaderboard(users, srv.defaultScope, []uint8{models.SummaryLanguage})
	}

	for _, cronExp := range srv.config.App.GetLeaderboardGenerationTimeCron() {
		if _, err := srv.queueDefault.DispatchCron(generate, cronExp); err != nil {
			config.Log().Error("failed to schedule leaderboard generation", "cronExpression", cronExp, "error", err)
		}
	}
}

func (srv *LeaderboardService) ComputeLeaderboard(users []*models.User, interval *models.IntervalKey, by []uint8) error {
	slog.Info("generating leaderboard", "interval", (*interval)[0], "userCount", len(users), "aggregationCount", len(by))

	for _, user := range users {
		if err := srv.repository.DeleteByUserAndInterval(user.ID, interval); err != nil {
			config.Log().Error("failed to delete leaderboard items for user", "userID", user.ID, "interval", (*interval)[0], "error", err)
			continue
		}

		item, err := srv.GenerateByUser(user, interval)
		if err != nil {
			config.Log().Error("failed to regenerate general leaderboard for user", "userID", user.ID, "error", err)
			continue
		}

		if err := srv.repository.InsertBatch([]*models.LeaderboardItem{item}); err != nil {
			config.Log().Error("failed to persist general leaderboard for user", "userID", user.ID, "error", err)
			continue
		}

		for _, by := range by {
			items, err := srv.GenerateAggregatedByUser(user, interval, by)
			if err != nil {
				config.Log().Error("failed to regenerate aggregated leaderboard for user", "aggregatedBy", models.GetEntityColumn(by), "userID", user.ID, "error", err)
				continue
			}

			if len(items) == 0 {
				continue
			}

			if err := srv.repository.InsertBatch(items); err != nil {
				config.Log().Error("failed to persist aggregated leaderboard for user", "aggregatedBy", models.GetEntityColumn(by), "userID", user.ID, "error", err)
				continue
			}
		}
	}

	srv.cache.DeleteAll()
	slog.Info("finished leaderboard generation")
	return nil
}

func (srv *LeaderboardService) ExistsAnyByUser(userId string) (bool, error) {
	count, err := srv.repository.CountAllByUser(userId)
	return count > 0, err
}

func (srv *LeaderboardService) CountUsers(excludeZero bool) (int64, error) {
	// check cache
	cacheKey := fmt.Sprintf("count_total_%v", excludeZero)
	if item := srv.cache.Get(cacheKey); item != nil {
		return item.Value().(int64), nil
	}

	count, err := srv.repository.CountUsers(excludeZero)
	if err != nil {
		srv.cache.Set(cacheKey, count, ttlcache.DefaultTTL)
	}
	return count, err
}

func (srv *LeaderboardService) GetByInterval(interval *models.IntervalKey, pageParams *utils.PageParams, resolveUsers bool) (models.Leaderboard, error) {
	return srv.GetAggregatedByInterval(interval, nil, pageParams, resolveUsers)
}

func (srv *LeaderboardService) GetByIntervalAndUser(interval *models.IntervalKey, userId string, resolveUser bool) (models.Leaderboard, error) {
	return srv.GetAggregatedByIntervalAndUser(interval, userId, nil, resolveUser)
}

func (srv *LeaderboardService) GetAggregatedByInterval(interval *models.IntervalKey, by *uint8, pageParams *utils.PageParams, resolveUsers bool) (models.Leaderboard, error) {
	// check cache
	cacheKey := srv.getHash(interval, by, "", pageParams)
	if item := srv.cache.Get(cacheKey); item != nil {
		return item.Value().([]*models.LeaderboardItemRanked), nil
	}

	items, err := srv.repository.GetAllAggregatedByInterval(interval, by, pageParams.Limit(), pageParams.Offset())
	if err != nil {
		return nil, err
	}

	if resolveUsers {
		users, err := srv.userService.GetManyMapped(models.Leaderboard(items).UserIDs())
		if err != nil {
			config.Log().Error("failed to resolve users for leaderboard item", "error", err)
		} else {
			for _, item := range items {
				if u, ok := users[item.UserID]; ok {
					item.User = u
				}
			}
		}
	}

	srv.cache.Set(cacheKey, items, ttlcache.DefaultTTL)
	return items, nil
}

func (srv *LeaderboardService) GetAggregatedByIntervalAndUser(interval *models.IntervalKey, userId string, by *uint8, resolveUser bool) (models.Leaderboard, error) {
	// check cache
	cacheKey := srv.getHash(interval, by, userId, nil)
	if item := srv.cache.Get(cacheKey); item != nil {
		return item.Value().([]*models.LeaderboardItemRanked), nil
	}

	items, err := srv.repository.GetAggregatedByUserAndInterval(userId, interval, by, 0, 0)
	if err != nil {
		return nil, err
	}

	if resolveUser {
		u, err := srv.userService.GetUserById(userId)
		if err != nil {
			config.Log().Error("failed to resolve user for leaderboard item", "error", err)
		} else {
			for _, item := range items {
				item.User = u
			}
		}
	}

	srv.cache.Set(cacheKey, items, ttlcache.DefaultTTL)
	return items, nil
}

func (srv *LeaderboardService) GenerateByUser(user *models.User, interval *models.IntervalKey) (*models.LeaderboardItem, error) {
	err, from, to := helpers.ResolveIntervalTZ(interval, user.TZ(), user.StartOfWeekDay())
	if err != nil {
		return nil, err
	}

	timeout := models.DefaultHeartbeatsTimeout
	summary, err := srv.summaryService.Aliased(from, to, user, srv.summaryService.Retrieve, nil, &timeout, false)
	if err != nil {
		return nil, err
	}

	// exclude unknown language (will also exclude browsing time by chrome-wakatime plugin)
	total := summary.TotalTime() - summary.TotalTimeByKey(models.SummaryLanguage, models.UnknownSummaryKey)
	return &models.LeaderboardItem{
		User:     user,
		UserID:   user.ID,
		Interval: (*interval)[0],
		Total:    total,
	}, nil
}

func (srv *LeaderboardService) GenerateAggregatedByUser(user *models.User, interval *models.IntervalKey, by uint8) ([]*models.LeaderboardItem, error) {
	err, from, to := helpers.ResolveIntervalTZ(interval, user.TZ(), user.StartOfWeekDay())
	if err != nil {
		return nil, err
	}

	summary, err := srv.summaryService.Aliased(from, to, user, srv.summaryService.Retrieve, nil, nil, false)
	if err != nil {
		return nil, err
	}

	summaryItems := *summary.GetByType(by)
	items := make([]*models.LeaderboardItem, 0, summaryItems.Len())

	for _, item := range summaryItems {
		// explicitly exclude unknown languages from leaderboard
		if item.Key == models.UnknownSummaryKey {
			continue
		}

		items = append(items, &models.LeaderboardItem{
			User:     user,
			UserID:   user.ID,
			Interval: (*interval)[0],
			By:       &by,
			Total:    summary.TotalTimeByKey(by, item.Key),
			Key:      &item.Key,
		})
	}

	return items, nil
}

func (srv *LeaderboardService) getHash(interval *models.IntervalKey, by *uint8, user string, pageParams *utils.PageParams) string {
	var b strings.Builder
	appendPart := func(part string) {
		b.WriteString(strconv.Itoa(len(part)))
		b.WriteByte(':')
		b.WriteString(part)
	}

	if pageParams != nil {
		appendPart("agg")
	} else {
		appendPart("user")
	}
	for _, alias := range *interval {
		appendPart(alias)
	}
	appendPart(user)
	if by != nil {
		appendPart("by")
		appendPart(models.GetEntityColumn(*by))
	}
	if pageParams != nil {
		appendPart(strconv.Itoa(pageParams.Page))
		appendPart(strconv.Itoa(pageParams.PageSize))
	}
	return b.String()
}
