package v1

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"

	conf "github.com/muety/wakapi/config"
	"github.com/muety/wakapi/middlewares"
	"github.com/muety/wakapi/mocks"
	"github.com/muety/wakapi/models"
)

// users shown in the leaderboard, but only id / username / avatar may ever be exposed to other users
var (
	leadersSelf = &models.User{
		ID:             "SelfUser",
		ApiKey:         "self-user-api-key",
		Email:          "self@user.com",
		Location:       "Europe/Berlin",
		CreatedAt:      models.CustomTime(time.Date(2022, 2, 2, 22, 22, 22, 1, time.UTC)),
		LastLoggedInAt: models.CustomTime(time.Date(2022, 2, 2, 22, 22, 22, 2, time.UTC)),
	}

	leadersOther = &models.User{
		ID:             "OtherUser",
		ApiKey:         "other-user-api-key",
		Email:          "other@user.com",
		Location:       "America/New_York",
		CreatedAt:      models.CustomTime(time.Date(2022, 2, 2, 22, 22, 22, 3, time.UTC)),
		LastLoggedInAt: models.CustomTime(time.Date(2022, 2, 2, 22, 22, 22, 4, time.UTC)),
	}
)

func TestLeadersHandler_RegisterRoutes(t *testing.T) {
	t.Run("when leaderboard_require_auth is enabled", func(t *testing.T) {
		t.Run("should respond with 401 unauthorized if not authenticated", func(t *testing.T) {
			router, _, _ := newLeadersTestRouter(t, true)

			rec := httptest.NewRecorder()
			router.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/compat/wakatime/v1/leaders", nil))

			assert.Equal(t, http.StatusUnauthorized, rec.Result().StatusCode)
			assert.Equal(t, conf.ErrUnauthorized, rec.Body.String())
		})

		t.Run("should respond with 200 if authenticated", func(t *testing.T) {
			router, _, _ := newLeadersTestRouter(t, true)

			rec := httptest.NewRecorder()
			router.ServeHTTP(rec, newLeadersRequest(leadersSelf))

			assert.Equal(t, http.StatusOK, rec.Result().StatusCode)
		})
	})

	t.Run("when leaderboard_require_auth is disabled", func(t *testing.T) {
		t.Run("should respond with 200 if not authenticated", func(t *testing.T) {
			router, _, _ := newLeadersTestRouter(t, false)

			rec := httptest.NewRecorder()
			router.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/compat/wakatime/v1/leaders", nil))

			assert.Equal(t, http.StatusOK, rec.Result().StatusCode)
		})
	})
}

func TestLeadersHandler_Get_ExcludesPrivateData(t *testing.T) {
	router, _, _ := newLeadersTestRouter(t, true)

	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, newLeadersRequest(leadersSelf))
	body := rec.Body.String()

	var vm map[string]any
	require.NoError(t, json.Unmarshal([]byte(body), &vm), "unexpected response: %s", body)
	data, ok := vm["data"].([]any)
	require.True(t, ok)
	require.Len(t, data, 2)

	// other users are rendered with the public view model only
	for _, item := range data {
		user := item.(map[string]any)["user"].(map[string]any)
		assert.Equal(t, user["id"], user["username"], "public user data should be limited to id, username and photo")
		assert.Empty(t, user["email"])
		assert.Empty(t, user["timezone"])
		assert.Empty(t, user["photo"], "an email-based avatar url must be unset for other users")
		assert.True(t, isZeroTime(t, user["created_at"]), "created_at must not be exposed for other users")
		assert.True(t, isZeroTime(t, user["modified_at"]), "modified_at must not be exposed for other users")
	}

	// ... and their private data must not show up anywhere in the response, not even indirectly via the avatar url
	assert.NotContains(t, body, leadersOther.Email)
	assert.NotContains(t, body, leadersOther.Location)
	assert.NotContains(t, body, leadersOther.ApiKey)

	// the requesting user's own entry is rendered as before, including private data, because they know it anyway
	currentUser := vm["current_user"].(map[string]any)["user"].(map[string]any)
	assert.Equal(t, leadersSelf.Email, currentUser["email"])
	assert.Equal(t, "Europe/Berlin", currentUser["timezone"])
	assert.Equal(t, "https://www.gravatar.com/avatar/"+leadersSelf.Email, currentUser["photo"])
}

func newLeadersTestRouter(t *testing.T, requireAuth bool) (http.Handler, *mocks.UserServiceMock, *mocks.LeaderboardServiceMock) {
	cfg := conf.Empty()
	cfg.App.LeaderboardRequireAuth = requireAuth
	cfg.Server.BasePath = "/api"
	cfg.Server.PublicUrl = "http://localhost:3000"
	cfg.App.AvatarURLTemplate = "https://www.gravatar.com/avatar/{email}"
	conf.Set(cfg)

	by := models.SummaryLanguage
	goKey := "Go"
	userLang := func(user *models.User, total time.Duration) *models.LeaderboardItemRanked {
		return &models.LeaderboardItemRanked{
			LeaderboardItem: models.LeaderboardItem{User: user, UserID: user.ID, By: &by, Key: &goKey, Total: total},
			Rank:            1,
		}
	}
	userTotal := func(user *models.User, total time.Duration, rank uint) *models.LeaderboardItemRanked {
		return &models.LeaderboardItemRanked{
			LeaderboardItem: models.LeaderboardItem{User: user, UserID: user.ID, Total: total},
			Rank:            rank,
		}
	}

	userServiceMock := new(mocks.UserServiceMock)
	userServiceMock.On("GetUserByKey", leadersSelf.ApiKey, false).Return(leadersSelf, nil)

	leaderboardServiceMock := new(mocks.LeaderboardServiceMock)
	leaderboardServiceMock.On("GetDefaultScope").Return(models.IntervalPast7Days)
	leaderboardServiceMock.On("GetByInterval", models.IntervalPast7Days, mock.Anything, true).
		Return(models.Leaderboard{
			userTotal(leadersSelf, 4*time.Hour, 1),
			userTotal(leadersOther, 3*time.Hour, 2),
		}, nil)
	leaderboardServiceMock.On("GetAggregatedByInterval", models.IntervalPast7Days, mock.Anything, mock.Anything, true).
		Return(models.Leaderboard{
			userLang(leadersSelf, 4*time.Hour),
			userLang(leadersOther, 3*time.Hour),
		}, nil)
	leaderboardServiceMock.On("CountUsers", true).Return(int64(2), nil)

	router := chi.NewRouter()
	apiRouter := chi.NewRouter()
	apiRouter.Use(middlewares.NewSharedDataMiddleware())
	router.Mount("/api", apiRouter)

	NewLeadersHandler(userServiceMock, leaderboardServiceMock).RegisterRoutes(apiRouter)
	return router, userServiceMock, leaderboardServiceMock
}

func newLeadersRequest(user *models.User) *http.Request {
	req := httptest.NewRequest(http.MethodGet, "/api/compat/wakatime/v1/leaders", nil)
	req.Header.Add("Authorization", fmt.Sprintf("Bearer %s", base64.StdEncoding.EncodeToString([]byte(user.ApiKey))))
	return req
}

func isZeroTime(t *testing.T, val any) bool {
	t.Helper()
	str, ok := val.(string)
	if !ok {
		return false
	}
	ts, err := time.Parse(time.RFC3339, str)
	require.NoError(t, err)
	return ts.IsZero()
}
