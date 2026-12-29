package api

import (
	"encoding/xml"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/muety/wakapi/config"
	"github.com/muety/wakapi/helpers"
	"github.com/muety/wakapi/middlewares"
	"github.com/muety/wakapi/mocks"
	"github.com/muety/wakapi/models"
	"github.com/muety/wakapi/services"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
)

func TestActivityHandler_LinksToDays(t *testing.T) {
	config.Set(config.Empty())

	// far ahead of UTC, to ensure days are resolved in the user's time zone
	user := &models.User{ID: "user1", Location: "Pacific/Kiritimati", ShareActivityChart: true}

	userServiceMock := new(mocks.UserServiceMock)
	userServiceMock.On("GetUserById", user.ID).Return(user, nil)
	userServiceMock.On("GetUserByKey", "user1-key", false).Return(user, nil)
	userServiceMock.On("GetUserByKey", "user2-key", false).Return(&models.User{ID: "user2"}, nil)

	summaryServiceMock := new(mocks.SummaryServiceMock)
	summaryServiceMock.On("Retrieve", mock.Anything, mock.Anything, user, mock.Anything, mock.Anything).Return(models.NewEmptySummary(), nil)

	router := chi.NewRouter()
	apiRouter := chi.NewRouter()
	apiRouter.Use(middlewares.NewSharedDataMiddleware())
	router.Mount("/api", apiRouter)
	NewActivityApiHandler(userServiceMock, services.NewActivityService(summaryServiceMock)).RegisterRoutes(apiRouter)

	getChart := func(query string) string {
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/activity/chart/user1.svg?"+query, nil))
		assert.Equal(t, http.StatusOK, rec.Code)
		assert.Nil(t, xml.Unmarshal(rec.Body.Bytes(), &struct{}{})) // well-formed
		return rec.Body.String()
	}

	chart := getChart("links&api_key=user1-key")
	today := time.Now().In(user.TZ())
	for _, day := range []time.Time{today, today.AddDate(0, 0, -1), today.AddDate(0, -6, 0)} {
		assert.Equal(t, 1, strings.Count(chart, `<a xlink:href="summary?from=`+helpers.FormatDate(day)+`&amp;to=`+helpers.FormatDate(day.AddDate(0, 0, 1))+`"`))
	}

	assert.NotContains(t, chart, "from="+helpers.FormatDate(today.AddDate(0, 0, 1)))

	// no links by default, nor for anyone but the owner
	for _, query := range []string{"api_key=user1-key", "links=false&api_key=user1-key", "links&api_key=user2-key", "links"} {
		assert.NotContains(t, getChart(query), "<a ", query)
	}
}
