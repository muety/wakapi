package api

import (
	"fmt"
	"net/http"
	"regexp"
	"time"

	"github.com/duke-git/lancet/v2/maputil"
	"github.com/duke-git/lancet/v2/slice"
	"github.com/go-chi/chi/v5"
	"github.com/jellydator/ttlcache/v3"
	conf "github.com/muety/wakapi/config"
	"github.com/muety/wakapi/middlewares"
	"github.com/muety/wakapi/models"
	v1 "github.com/muety/wakapi/models/compat/shields/v1"
	routeutils "github.com/muety/wakapi/routes/utils"
	"github.com/muety/wakapi/services"
	"github.com/muety/wakapi/utils"
	"github.com/narqo/go-badge"
)

const (
	badgeCacheTtl       = time.Hour
	badgeCacheCapacity  = 2048
	maxBadgeLabelLength = 128
	maxBadgeColorLength = 32
)

var badgeColorPattern = regexp.MustCompile(`^#[0-9a-fA-F]{3,8}$`)

type BadgeHandler struct {
	config      *conf.Config
	cache       *ttlcache.Cache[string, v1.BadgeData]
	userSrvc    services.IUserService
	summarySrvc services.ISummaryService
}

func NewBadgeHandler(userService services.IUserService, summaryService services.ISummaryService) *BadgeHandler {
	cache := ttlcache.New[string, v1.BadgeData](
		ttlcache.WithTTL[string, v1.BadgeData](badgeCacheTtl),
		ttlcache.WithCapacity[string, v1.BadgeData](badgeCacheCapacity),
		ttlcache.WithDisableTouchOnHit[string, v1.BadgeData](),
	)
	go cache.Start()

	return &BadgeHandler{
		config:      conf.Get(),
		cache:       cache,
		userSrvc:    userService,
		summarySrvc: summaryService,
	}
}

func (h *BadgeHandler) RegisterRoutes(router chi.Router) {
	r := chi.NewRouter()
	r.Use(middlewares.NewApiAuthenticateMiddleware(h.userSrvc).WithOptionalFor("/api/badge/").Handler)
	r.Get("/{user}/*", h.Get)
	router.Mount("/badge", r)
}

func (h *BadgeHandler) Get(w http.ResponseWriter, r *http.Request) {
	authorizedUser := middlewares.GetPrincipal(r)
	user, err := h.userSrvc.GetUserById(chi.URLParam(r, "user"))
	if err != nil {
		w.WriteHeader(http.StatusNotFound)
		return
	}

	interval, filters, err := routeutils.GetBadgeParams(r.URL.Path, authorizedUser, user)
	if err != nil {
		w.WriteHeader(http.StatusForbidden)
		w.Write([]byte(err.Error()))
		return
	}
	filters.WithSelectFilteredOnly()

	customLabel := r.URL.Query().Get("label")
	if len(customLabel) > maxBadgeLabelLength {
		w.WriteHeader(http.StatusBadRequest)
		w.Write([]byte("badge label too long"))
		return
	}

	customColor := r.URL.Query().Get("color")
	if len(customColor) > maxBadgeColorLength {
		w.WriteHeader(http.StatusBadRequest)
		w.Write([]byte("badge color too long"))
		return
	}

	if customColor != "" {
		customColor = normalizeBadgeColor(customColor)
		if !isValidBadgeColor(customColor) {
			w.WriteHeader(http.StatusBadRequest)
			w.Write([]byte("invalid badge color"))
			return
		}
	}

	cacheKey := fmt.Sprintf("%s_%v_%s", user.ID, *interval.Key, filters.Hash())
	noCache := utils.IsNoCache(r, badgeCacheTtl)

	var badgeData v1.BadgeData
	if cacheItem := h.cache.Get(cacheKey); cacheItem != nil && !noCache {
		badgeData = cacheItem.Value()
	} else {
		params := &models.SummaryParams{
			From:    interval.Start,
			To:      interval.End,
			User:    user,
			Filters: filters,
		}

		summary, err, status := routeutils.LoadUserSummaryByParams(h.summarySrvc, params)
		if err != nil {
			w.WriteHeader(status)
			w.Write([]byte(err.Error()))
			return
		}

		badgeData = *v1.NewBadgeDataFrom(summary)
		h.cache.Set(cacheKey, badgeData, badgeCacheTtl)
	}

	if customLabel != "" {
		badgeData.Label = customLabel
	}
	if customColor != "" {
		badgeData.Color = customColor
	}
	badgeData.Color = normalizeBadgeColor(badgeData.Color)

	badgeSvg, err := badge.RenderBytes(badgeData.Label, badgeData.Message, badge.Color(badgeData.Color))
	if err != nil {
		w.WriteHeader(http.StatusInternalServerError)
		w.Write([]byte(err.Error()))
		return
	}
	respondSvg(w, badgeSvg)
}

func normalizeBadgeColor(color string) string {
	if color[0:1] != "#" && !slice.Contain(maputil.Keys(badge.ColorScheme), color) {
		return "#" + color
	}
	return color
}

func isValidBadgeColor(color string) bool {
	return slice.Contain(maputil.Keys(badge.ColorScheme), color) || badgeColorPattern.MatchString(color)
}

func respondSvg(w http.ResponseWriter, data []byte) {
	w.Header().Set("Content-Type", "image/svg+xml")
	w.Header().Set("Cache-Control", "max-age=3600")
	w.WriteHeader(http.StatusOK)
	w.Write(data)
}
