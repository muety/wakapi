package routes

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gorilla/securecookie"
	"github.com/muety/wakapi/config"
	"github.com/muety/wakapi/mocks"
	"github.com/muety/wakapi/models"
	"github.com/muety/wakapi/models/types"
	routeutils "github.com/muety/wakapi/routes/utils"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/suite"
)

type SettingsHandlerTestSuite struct {
	suite.Suite
	Cfg                    *config.Config
	Sut                    *SettingsHandler
	IsLockedMockCall       *mock.Call
	UserService            *mocks.UserServiceMock
	HeartbeatService       *mocks.HeartbeatServiceMock
	DurationService        *mocks.DurationServiceMock
	SummaryService         *mocks.SummaryServiceMock
	AliasService           *mocks.AliasServiceMock
	AggregationService     *mocks.AggregationServiceMock
	LanguageMappingService *mocks.LanguageMappingServiceMock
	ProjectLabelService    *mocks.ProjectLabelServiceMock
	KeyValueService        *mocks.KeyValueServiceMock
	MailService            *mocks.MailServiceMock
	ApiKeyService          *mocks.MockApiKeyService
	WebAuthnService        *mocks.WebAuthnServiceMock
}

func TestSettingsHandlerTestSuite(t *testing.T) {
	suite.Run(t, new(SettingsHandlerTestSuite))
}

func (suite *SettingsHandlerTestSuite) BeforeTest(suiteName, testName string) {
	suite.Cfg = config.Empty()
	suite.Cfg.Env = "production"
	config.Set(suite.Cfg)

	suite.UserService = new(mocks.UserServiceMock)
	suite.HeartbeatService = new(mocks.HeartbeatServiceMock)
	suite.DurationService = new(mocks.DurationServiceMock)
	suite.SummaryService = new(mocks.SummaryServiceMock)
	suite.AliasService = new(mocks.AliasServiceMock)
	suite.AggregationService = new(mocks.AggregationServiceMock)
	suite.LanguageMappingService = new(mocks.LanguageMappingServiceMock)
	suite.ProjectLabelService = new(mocks.ProjectLabelServiceMock)
	suite.KeyValueService = new(mocks.KeyValueServiceMock)
	suite.MailService = new(mocks.MailServiceMock)
	suite.ApiKeyService = new(mocks.MockApiKeyService)
	suite.WebAuthnService = new(mocks.WebAuthnServiceMock)

	suite.Sut = NewSettingsHandler(
		suite.UserService,
		suite.HeartbeatService,
		suite.DurationService,
		suite.SummaryService,
		suite.AliasService,
		suite.AggregationService,
		suite.LanguageMappingService,
		suite.ProjectLabelService,
		suite.KeyValueService,
		suite.MailService,
		suite.ApiKeyService,
		suite.WebAuthnService,
	)

	suite.IsLockedMockCall = suite.AggregationService.On("IsLocked", mock.Anything).Return(false).Maybe()
}

func (suite *SettingsHandlerTestSuite) TestSettingsHandler_TryLockAggregation() {
	user := "user123"

	suite.False(suite.Sut.isAggregationLocked(user))

	suite.True(suite.Sut.tryLockAggregation(user))
	suite.True(suite.Sut.isAggregationLocked(user))
	suite.False(suite.Sut.tryLockAggregation(user))

	suite.True(suite.Sut.tryLockAggregation("otherUser"))

	suite.Sut.toggleAggregationLock(user, false)
	suite.False(suite.Sut.isAggregationLocked(user))
	suite.True(suite.Sut.isAggregationLocked("otherUser"))

	suite.True(suite.Sut.tryLockAggregation(user))
}

func (suite *SettingsHandlerTestSuite) TestSettingsHandler_TryLockAggregation_ServiceLocked() {
	suite.IsLockedMockCall.Unset()
	suite.AggregationService.On("IsLocked", "serviceUser").Return(true).Maybe()
	suite.AggregationService.On("IsLocked", mock.Anything).Return(false).Maybe()

	suite.False(suite.Sut.tryLockAggregation("serviceUser"))
	suite.True(suite.Sut.isAggregationLocked("serviceUser"))

	suite.True(suite.Sut.tryLockAggregation("freeUser"))
}

func (suite *SettingsHandlerTestSuite) TestSettingsHandler_TryLockAggregation_Concurrent() {
	user := "concurrentUser"
	const goroutines = 50
	var successCount atomic.Int32
	var wg sync.WaitGroup

	wg.Add(goroutines)
	for range goroutines {
		go func() {
			defer wg.Done()
			if suite.Sut.tryLockAggregation(user) {
				successCount.Add(1)
			}
		}()
	}
	wg.Wait()

	suite.Equal(int32(1), successCount.Load())
	suite.True(suite.Sut.isAggregationLocked(user))
}

func (suite *SettingsHandlerTestSuite) TestSettingsHandler_ActionRegenerateSummaries_Conflict() {
	suite.Sut.tryLockAggregation("test_user")

	sharedData := config.NewSharedData()
	sharedData.Set(config.MiddlewareKeyPrincipal, &models.User{ID: "test_user"})
	ctx := context.WithValue(context.Background(), config.KeySharedData, sharedData)
	req := httptest.NewRequest(http.MethodPost, "/settings", nil).WithContext(ctx)
	w := httptest.NewRecorder()

	result := suite.Sut.actionRegenerateSummaries(w, req)
	suite.Equal(http.StatusConflict, result.code)
	suite.Contains(result.error, "already in progress")
}

func (suite *SettingsHandlerTestSuite) TestSettingsHandler_FinalizeImport_NormalizesBeforeRegeneration() {
	user := &models.User{ID: "import_user"}
	minImported := time.Date(2026, 12, 21, 12, 0, 0, 0, time.UTC)
	maxImported := minImported.Add(time.Hour)

	var calls []string
	suite.HeartbeatService.
		On("NormalizeAIHeartbeats", user, minImported, maxImported.Add(time.Millisecond)).
		Run(func(args mock.Arguments) { calls = append(calls, "normalize") }).
		Return(1, nil).Once()
	suite.SummaryService.
		On("DeleteByUser", user.ID).
		Run(func(args mock.Arguments) { calls = append(calls, "regenerate") }).
		Return(nil).Once()
	suite.AggregationService.
		On("AggregateSummaries", mock.Anything, types.DurationsRegenerationFull).
		Return(nil).Once()

	suite.Sut.finalizeImport(user, httptest.NewRequest(http.MethodPost, "/settings", nil), minImported, maxImported)

	suite.Equal([]string{"normalize", "regenerate"}, calls)
	suite.HeartbeatService.AssertExpectations(suite.T())
	suite.SummaryService.AssertExpectations(suite.T())
	suite.AggregationService.AssertExpectations(suite.T())
}

func (suite *SettingsHandlerTestSuite) TestSettingsHandler_FinalizeImport_NormalizesWhileAggregationLocked() {
	user := &models.User{ID: "import_user"}
	minImported := time.Date(2026, 12, 21, 12, 0, 0, 0, time.UTC)
	maxImported := minImported.Add(time.Hour)
	suite.Sut.tryLockAggregation(user.ID)
	defer suite.Sut.toggleAggregationLock(user.ID, false)

	suite.HeartbeatService.
		On("NormalizeAIHeartbeats", user, minImported, maxImported.Add(time.Millisecond)).
		Return(1, nil).Once()

	suite.Sut.finalizeImport(user, httptest.NewRequest(http.MethodPost, "/settings", nil), minImported, maxImported)

	suite.HeartbeatService.AssertExpectations(suite.T())
	suite.SummaryService.AssertNotCalled(suite.T(), "DeleteByUser", mock.Anything)
	suite.AggregationService.AssertNotCalled(suite.T(), "AggregateSummaries", mock.Anything, mock.Anything)
}

func (suite *SettingsHandlerTestSuite) TestSettingsHandler_FinalizeImport_SkipsNormalizationWithoutHeartbeats() {
	user := &models.User{ID: "import_user"}
	suite.SummaryService.On("DeleteByUser", user.ID).Return(nil).Once()
	suite.AggregationService.On("AggregateSummaries", mock.Anything, types.DurationsRegenerationFull).Return(nil).Once()

	suite.Sut.finalizeImport(user, httptest.NewRequest(http.MethodPost, "/settings", nil), time.Time{}, time.Time{})

	suite.HeartbeatService.AssertNotCalled(suite.T(), "NormalizeAIHeartbeats", mock.Anything, mock.Anything, mock.Anything)
	suite.SummaryService.AssertExpectations(suite.T())
	suite.AggregationService.AssertExpectations(suite.T())
}

func (suite *SettingsHandlerTestSuite) TestSettingsHandler_ActionSetWakatimeApiKey_DoesNotFollowRedirects() {
	suite.Cfg.Env = "dev" // to allow plain http and loopback addresses in ValidateWakatimeUrl
	suite.Cfg.Server.PublicNetUrl, _ = url.Parse("http://localhost:3000")

	var redirectTargetHits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case config.WakatimeApiUserUrl:
			http.Redirect(w, r, "/redirected", http.StatusFound)
		case "/redirected":
			redirectTargetHits.Add(1) // must never be hit
			w.WriteHeader(http.StatusOK)
		default:
			w.WriteHeader(http.StatusUnauthorized)
		}
	}))
	defer srv.Close()

	user := &models.User{ID: "test_user"}
	result := suite.Sut.actionSetWakatimeApiKey(httptest.NewRecorder(), newWakatimeSettingsRequest(user, "some_key", srv.URL))

	suite.Equal(http.StatusBadRequest, result.code)
	suite.Zero(redirectTargetHits.Load()) // the 3xx must be returned as-is, rather than being followed
	suite.Empty(result.success)
	suite.Contains(result.error, "WakaTime")
	suite.UserService.AssertNotCalled(suite.T(), "SetWakatimeApiCredentials", mock.Anything, mock.Anything, mock.Anything)
}

func (suite *SettingsHandlerTestSuite) TestSettingsHandler_ActionSetWakatimeApiKey_AcceptsSuccessfulHealthcheck() {
	suite.Cfg.Env = "dev"
	suite.Cfg.Server.PublicNetUrl, _ = url.Parse("http://localhost:3000")

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == config.WakatimeApiUserUrl {
			w.WriteHeader(http.StatusOK)
		} else {
			w.WriteHeader(http.StatusUnauthorized)
		}
	}))
	defer srv.Close()

	user := &models.User{ID: "test_user"}
	suite.UserService.On("SetWakatimeApiCredentials", user, "some_key", srv.URL).Return(user, nil).Once()

	result := suite.Sut.actionSetWakatimeApiKey(httptest.NewRecorder(), newWakatimeSettingsRequest(user, "some_key", srv.URL))

	suite.Equal(http.StatusOK, result.code)
	suite.Empty(result.error)
	suite.UserService.AssertNumberOfCalls(suite.T(), "SetWakatimeApiCredentials", 1)
}

func newWakatimeSettingsRequest(user *models.User, apiKey string, apiUrl string) *http.Request {
	form := url.Values{
		"api_key": {apiKey},
		"api_url": {apiUrl},
	}
	req := httptest.NewRequest(http.MethodPost, "/settings", strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")

	sharedData := config.NewSharedData()
	sharedData.Set(config.MiddlewareKeyPrincipal, user)
	return req.WithContext(context.WithValue(req.Context(), config.KeySharedData, sharedData))
}

const (
	testWakatimeOauthClientId     = "test-client-id"
	testWakatimeOauthClientSecret = "test-client-secret"
	testWakatimeOauthState        = "some-state"
	testWakatimeOauthCode         = "some-code"
	testWakatimeOauthAccessToken  = "waka_tok_123"
	testWakatimeOauthRefreshToken = "waka_ref_456"
)

func (suite *SettingsHandlerTestSuite) TestSettingsHandler_WakatimeOauthConfig_DisabledByDefault() {
	suite.Nil(suite.Sut.getWakatimeOauthConfig())
}

func (suite *SettingsHandlerTestSuite) TestSettingsHandler_WakatimeOauthConfig() {
	suite.setupWakatimeOauth()

	oauthConfig := suite.Sut.getWakatimeOauthConfig()

	suite.NotNil(oauthConfig)
	suite.Equal(testWakatimeOauthClientId, oauthConfig.ClientID)
	suite.Equal(testWakatimeOauthClientSecret, oauthConfig.ClientSecret)
	suite.Equal(config.WakatimeOAuthScopes, oauthConfig.Scopes)
	suite.Equal(config.WakatimeOAuthAuthUrl, oauthConfig.Endpoint.AuthURL)
	suite.Equal(config.WakatimeOAuthTokenUrl, oauthConfig.Endpoint.TokenURL)
	suite.Equal("http://localhost:3000/settings/oauth/wakatime/callback", oauthConfig.RedirectURL)
}

func (suite *SettingsHandlerTestSuite) TestSettingsHandler_ActionConnectWakatime_NotConfigured() {
	user := &models.User{ID: "test_user"}
	r := newWakatimeOauthRequest(user, http.MethodPost, "/settings")
	w := httptest.NewRecorder()

	result := suite.Sut.actionConnectWakatime(w, r)

	suite.Equal(http.StatusForbidden, result.code)
	suite.Contains(result.error, "not configured")
	suite.UserService.AssertNotCalled(suite.T(), "SetWakatimeOAuthCredentials", mock.Anything, mock.Anything, mock.Anything)
}

func (suite *SettingsHandlerTestSuite) TestSettingsHandler_ActionConnectWakatime_RedirectsToAuthorizeEndpoint() {
	suite.setupWakatimeOauth()
	user := &models.User{ID: "test_user"}
	r := newWakatimeOauthRequest(user, http.MethodPost, "/settings")
	w := httptest.NewRecorder()

	result := suite.Sut.actionConnectWakatime(w, r)

	suite.Equal(-1, result.code) // action responded itself by redirecting

	location, err := url.Parse(w.Header().Get("Location"))
	suite.NoError(err)
	suite.Equal(config.WakatimeOAuthAuthUrl, location.Scheme+"://"+location.Host+location.Path)
	suite.Equal(testWakatimeOauthClientId, location.Query().Get("client_id"))
	suite.Equal("code", location.Query().Get("response_type"))
	suite.Equal("http://localhost:3000/settings/oauth/wakatime/callback", location.Query().Get("redirect_uri"))
	suite.NotEmpty(location.Query().Get("state"))

	// a fresh state must have been stored in the user's session for later validation
	session, _ := config.GetSessionStore().Get(r, config.CookieKeySession)
	suite.Equal(location.Query().Get("state"), session.Values[config.SessionValueWakatimeOauthState])
}

func (suite *SettingsHandlerTestSuite) TestSettingsHandler_OauthCallback_NotConfigured() {
	user := &models.User{ID: "test_user"}
	r := newWakatimeOauthRequest(user, http.MethodGet, "/settings/oauth/wakatime/callback?code=some-code&state=some-state")
	w := httptest.NewRecorder()

	suite.Sut.GetWakatimeOauthCallback(w, r)

	suite.Equal(http.StatusFound, w.Code)
	suite.Equal("/settings", w.Header().Get("Location"))
	suite.Equal("WakaTime OAuth is not configured on this server", suite.getSessionError(r))
	suite.UserService.AssertNotCalled(suite.T(), "SetWakatimeOAuthCredentials", mock.Anything, mock.Anything, mock.Anything)
}

func (suite *SettingsHandlerTestSuite) TestSettingsHandler_OauthCallback_InvalidState() {
	suite.setupWakatimeOauth()
	user := &models.User{ID: "test_user"}
	r := newWakatimeOauthRequest(user, http.MethodGet, "/settings/oauth/wakatime/callback?code=some-code&state=tampered-state")
	w := httptest.NewRecorder()
	routeutils.SetWakatimeOauthState(testWakatimeOauthState, r, w)

	suite.Sut.GetWakatimeOauthCallback(w, r)

	suite.Equal(http.StatusFound, w.Code)
	suite.Equal("/settings", w.Header().Get("Location"))
	suite.Equal("suspicious operation, got invalid state in wakatime oauth callback", suite.getSessionError(r))
	suite.UserService.AssertNotCalled(suite.T(), "SetWakatimeOAuthCredentials", mock.Anything, mock.Anything, mock.Anything)
}

func (suite *SettingsHandlerTestSuite) TestSettingsHandler_OauthCallback_DeniedAccess() {
	suite.setupWakatimeOauth()
	user := &models.User{ID: "test_user"}
	r := newWakatimeOauthRequest(user, http.MethodGet, "/settings/oauth/wakatime/callback?error=access_denied")
	w := httptest.NewRecorder()

	suite.Sut.GetWakatimeOauthCallback(w, r)

	suite.Equal(http.StatusFound, w.Code)
	suite.Equal("/settings", w.Header().Get("Location"))
	suite.Equal("connection to WakaTime failed or was denied", suite.getSessionError(r))
	suite.UserService.AssertNotCalled(suite.T(), "SetWakatimeOAuthCredentials", mock.Anything, mock.Anything, mock.Anything)
}

func (suite *SettingsHandlerTestSuite) TestSettingsHandler_OauthCallback_ExchangeFailure() {
	suite.setupWakatimeOauth()
	restore := suite.mockWakatimeOauthTokenEndpoint(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = w.Write([]byte(`{"error": "server_error"}`))
	}))
	defer restore()

	user := &models.User{ID: "test_user"}
	r := newWakatimeOauthRequest(user, http.MethodGet, "/settings/oauth/wakatime/callback?code="+testWakatimeOauthCode+"&state="+testWakatimeOauthState)
	w := httptest.NewRecorder()
	routeutils.SetWakatimeOauthState(testWakatimeOauthState, r, w)

	suite.Sut.GetWakatimeOauthCallback(w, r)

	suite.Equal(http.StatusFound, w.Code)
	suite.Equal("/settings", w.Header().Get("Location"))
	suite.Equal("failed to exchange authorization code for access token", suite.getSessionError(r))
	suite.UserService.AssertNotCalled(suite.T(), "SetWakatimeOAuthCredentials", mock.Anything, mock.Anything, mock.Anything)
}

func (suite *SettingsHandlerTestSuite) TestSettingsHandler_OauthCallback_Success() {
	suite.setupWakatimeOauth()

	tokenRequestForm := make(chan url.Values, 1)
	restore := suite.mockWakatimeOauthTokenEndpoint(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if err := r.ParseForm(); err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		tokenRequestForm <- r.PostForm
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"access_token": "` + testWakatimeOauthAccessToken + `", "refresh_token": "` + testWakatimeOauthRefreshToken + `", "token_type": "bearer"}`))
	}))
	defer restore()

	user := &models.User{ID: "test_user"}
	r := newWakatimeOauthRequest(user, http.MethodGet, "/settings/oauth/wakatime/callback?code="+testWakatimeOauthCode+"&state="+testWakatimeOauthState)
	w := httptest.NewRecorder()
	routeutils.SetWakatimeOauthState(testWakatimeOauthState, r, w)

	suite.UserService.On("SetWakatimeOAuthCredentials", user, testWakatimeOauthAccessToken, testWakatimeOauthRefreshToken).Return(user, nil).Once()

	suite.Sut.GetWakatimeOauthCallback(w, r)

	suite.Equal(http.StatusFound, w.Code)
	suite.Equal("/settings", w.Header().Get("Location"))
	suite.Equal("Successfully connected your WakaTime account", suite.getSessionSuccess(r))
	suite.UserService.AssertCalled(suite.T(), "SetWakatimeOAuthCredentials", user, testWakatimeOauthAccessToken, testWakatimeOauthRefreshToken)
	suite.UserService.AssertNumberOfCalls(suite.T(), "SetWakatimeOAuthCredentials", 1)

	// the token endpoint must have been called with the expected OAuth 2.0 parameters
	form := <-tokenRequestForm
	suite.Equal("authorization_code", form.Get("grant_type"))
	suite.Equal(testWakatimeOauthCode, form.Get("code"))
	suite.Equal(testWakatimeOauthClientId, form.Get("client_id"))
	suite.Equal(testWakatimeOauthClientSecret, form.Get("client_secret"))
	suite.Equal("http://localhost:3000/settings/oauth/wakatime/callback", form.Get("redirect_uri"))
}

func (suite *SettingsHandlerTestSuite) TestSettingsHandler_ActionSetWakatimeApiKey_ConflictWithOauth() {
	user := &models.User{ID: "test_user", WakatimeAccessToken: testWakatimeOauthAccessToken}

	result := suite.Sut.actionSetWakatimeApiKey(httptest.NewRecorder(), newWakatimeSettingsRequest(user, "some_key", "https://wakatime.com/api/v1"))

	suite.Equal(http.StatusConflict, result.code)
	suite.Contains(result.error, "OAuth")
	suite.UserService.AssertNotCalled(suite.T(), "SetWakatimeApiCredentials", mock.Anything, mock.Anything, mock.Anything)
}

func (suite *SettingsHandlerTestSuite) TestSettingsHandler_ActionSetWakatimeApiKey_DisconnectAllowedDespiteOauth() {
	user := &models.User{ID: "test_user", WakatimeAccessToken: testWakatimeOauthAccessToken}
	suite.UserService.On("SetWakatimeApiCredentials", user, "", "").Return(user, nil).Once()

	result := suite.Sut.actionSetWakatimeApiKey(httptest.NewRecorder(), newWakatimeSettingsRequest(user, "", "https://wakatime.com/api/v1"))

	suite.Equal(http.StatusOK, result.code)
	suite.UserService.AssertNumberOfCalls(suite.T(), "SetWakatimeApiCredentials", 1)
}

func (suite *SettingsHandlerTestSuite) TestSettingsHandler_ActionConnectWakatime_ConflictWithApiKey() {
	suite.setupWakatimeOauth()
	user := &models.User{ID: "test_user", WakatimeApiKey: "some_key"}
	r := newWakatimeOauthRequest(user, http.MethodPost, "/settings")
	w := httptest.NewRecorder()

	result := suite.Sut.actionConnectWakatime(w, r)

	suite.Equal(http.StatusConflict, result.code)
	suite.Contains(result.error, "API key")
	suite.UserService.AssertNotCalled(suite.T(), "SetWakatimeOAuthCredentials", mock.Anything, mock.Anything, mock.Anything)
}

func (suite *SettingsHandlerTestSuite) TestSettingsHandler_OauthCallback_ConflictWithApiKey() {
	suite.setupWakatimeOauth()
	user := &models.User{ID: "test_user", WakatimeApiKey: "some_key"}
	r := newWakatimeOauthRequest(user, http.MethodGet, "/settings/oauth/wakatime/callback?code="+testWakatimeOauthCode+"&state="+testWakatimeOauthState)
	w := httptest.NewRecorder()
	routeutils.SetWakatimeOauthState(testWakatimeOauthState, r, w)

	suite.Sut.GetWakatimeOauthCallback(w, r)

	suite.Equal(http.StatusFound, w.Code)
	suite.Equal("/settings", w.Header().Get("Location"))
	suite.Equal("cannot connect to WakaTime via OAuth while being connected to another instance via API key - please disconnect first", suite.getSessionError(r))
	suite.UserService.AssertNotCalled(suite.T(), "SetWakatimeOAuthCredentials", mock.Anything, mock.Anything, mock.Anything)
}

func (suite *SettingsHandlerTestSuite) TestSettingsHandler_OauthDisconnect_NotConfigured() {
	user := &models.User{ID: "test_user", WakatimeAccessToken: testWakatimeOauthAccessToken}
	r := newWakatimeOauthRequest(user, http.MethodPost, "/settings")
	w := httptest.NewRecorder()

	result := suite.Sut.actionDisconnectWakatime(w, r)

	suite.Equal(http.StatusForbidden, result.code)
	suite.UserService.AssertNotCalled(suite.T(), "SetWakatimeOAuthCredentials", mock.Anything, mock.Anything, mock.Anything)
}

func (suite *SettingsHandlerTestSuite) TestSettingsHandler_OauthDisconnect_NotConnected() {
	suite.setupWakatimeOauth()
	user := &models.User{ID: "test_user"}
	r := newWakatimeOauthRequest(user, http.MethodPost, "/settings")
	w := httptest.NewRecorder()

	result := suite.Sut.actionDisconnectWakatime(w, r)

	suite.Equal(http.StatusBadRequest, result.code)
	suite.UserService.AssertNotCalled(suite.T(), "SetWakatimeOAuthCredentials", mock.Anything, mock.Anything, mock.Anything)
}

func (suite *SettingsHandlerTestSuite) TestSettingsHandler_OauthDisconnect_Success() {
	suite.setupWakatimeOauth()

	revokeForm := make(chan url.Values, 1)
	restore := suite.mockWakatimeOauthRevokeEndpoint(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if err := r.ParseForm(); err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		revokeForm <- r.PostForm
		w.WriteHeader(http.StatusOK)
	}))
	defer restore()

	user := &models.User{ID: "test_user", WakatimeAccessToken: testWakatimeOauthAccessToken, WakatimeRefreshToken: testWakatimeOauthRefreshToken}
	suite.UserService.On("SetWakatimeOAuthCredentials", user, "", "").Return(user, nil).Once()

	result := suite.Sut.actionDisconnectWakatime(httptest.NewRecorder(), newWakatimeOauthRequest(user, http.MethodPost, "/settings"))

	suite.Equal(http.StatusOK, result.code)
	suite.Equal("Successfully disconnected your WakaTime account", result.success)
	suite.UserService.AssertCalled(suite.T(), "SetWakatimeOAuthCredentials", user, "", "")
	suite.UserService.AssertNumberOfCalls(suite.T(), "SetWakatimeOAuthCredentials", 1)

	// the revocation endpoint must have been called with the expected OAuth 2.0 parameters
	form := <-revokeForm
	suite.Equal(testWakatimeOauthClientId, form.Get("client_id"))
	suite.Equal(testWakatimeOauthClientSecret, form.Get("client_secret"))
	suite.Equal(testWakatimeOauthAccessToken, form.Get("token"))
}

func (suite *SettingsHandlerTestSuite) TestSettingsHandler_OauthDisconnect_RevocationFailure() {
	suite.setupWakatimeOauth()
	restore := suite.mockWakatimeOauthRevokeEndpoint(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer restore()

	user := &models.User{ID: "test_user", WakatimeAccessToken: testWakatimeOauthAccessToken}

	result := suite.Sut.actionDisconnectWakatime(httptest.NewRecorder(), newWakatimeOauthRequest(user, http.MethodPost, "/settings"))

	suite.Equal(http.StatusInternalServerError, result.code)
	suite.Contains(result.error, "failed to revoke")
	suite.UserService.AssertNotCalled(suite.T(), "SetWakatimeOAuthCredentials", mock.Anything, mock.Anything, mock.Anything)
}

func (suite *SettingsHandlerTestSuite) TestSettingsHandler_OauthDisconnect_PurgesOnBadRequest() {
	suite.testPurgesOnRevokeRejection(http.StatusBadRequest)
}

func (suite *SettingsHandlerTestSuite) TestSettingsHandler_OauthDisconnect_PurgesOnUnauthorized() {
	suite.testPurgesOnRevokeRejection(http.StatusUnauthorized)
}

func (suite *SettingsHandlerTestSuite) TestSettingsHandler_OauthDisconnect_PurgesOnForbidden() {
	suite.testPurgesOnRevokeRejection(http.StatusForbidden)
}

// if wakatime rejects the revocation with a 4xx client error (400, 401, 403), the token is considered dead on
// their end and the local tokens should be purged, rather than leaving the user stuck with a defunct connection
func (suite *SettingsHandlerTestSuite) testPurgesOnRevokeRejection(status int) {
	suite.setupWakatimeOauth()
	restore := suite.mockWakatimeOauthRevokeEndpoint(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(status)
	}))
	defer restore()

	user := &models.User{ID: "test_user", WakatimeAccessToken: testWakatimeOauthAccessToken}
	suite.UserService.On("SetWakatimeOAuthCredentials", user, "", "").Return(user, nil).Once()

	result := suite.Sut.actionDisconnectWakatime(httptest.NewRecorder(), newWakatimeOauthRequest(user, http.MethodPost, "/settings"))

	suite.Equal(http.StatusOK, result.code)
	suite.Equal("Successfully disconnected your WakaTime account", result.success)
	suite.UserService.AssertNumberOfCalls(suite.T(), "SetWakatimeOAuthCredentials", 1)
}

// sets the app config's WakaTime OAuth client credentials and (re)initializes the cookie-based session store
func (suite *SettingsHandlerTestSuite) setupWakatimeOauth() {
	suite.Cfg.Security.CookieKeyBytes = securecookie.GenerateRandomKey(128)
	suite.Cfg.Server.PublicUrl = "http://localhost:3000"
	suite.Cfg.App.WakatimeClientId = testWakatimeOauthClientId
	suite.Cfg.App.WakatimeClientSecret = testWakatimeOauthClientSecret
	config.InitializeCookies()
}

// points WakaTime's token endpoint to a throwaway test server and returns a function restoring the original endpoint
func (suite *SettingsHandlerTestSuite) mockWakatimeOauthTokenEndpoint(handler http.HandlerFunc) (restore func()) {
	srv := httptest.NewServer(handler)
	oldTokenUrl := config.WakatimeOAuthTokenUrl
	config.WakatimeOAuthTokenUrl = srv.URL
	return func() {
		config.WakatimeOAuthTokenUrl = oldTokenUrl
		srv.Close()
	}
}

// points WakaTime's revocation endpoint to a throwaway test server and returns a function restoring the original endpoint
func (suite *SettingsHandlerTestSuite) mockWakatimeOauthRevokeEndpoint(handler http.HandlerFunc) (restore func()) {
	srv := httptest.NewServer(handler)
	oldRevokeUrl := config.WakatimeOAuthRevokeUrl
	config.WakatimeOAuthRevokeUrl = srv.URL
	return func() {
		config.WakatimeOAuthRevokeUrl = oldRevokeUrl
		srv.Close()
	}
}

func newWakatimeOauthRequest(user *models.User, method string, target string) *http.Request {
	req := httptest.NewRequest(method, target, nil)
	sharedData := config.NewSharedData()
	sharedData.Set(config.MiddlewareKeyPrincipal, user)
	return req.WithContext(context.WithValue(req.Context(), config.KeySharedData, sharedData))
}

func (suite *SettingsHandlerTestSuite) getSessionError(r *http.Request) string {
	session, _ := config.GetSessionStore().Get(r, config.CookieKeySession)
	if errors := session.Flashes("error"); len(errors) > 0 {
		return errors[0].(string)
	}
	return ""
}

func (suite *SettingsHandlerTestSuite) getSessionSuccess(r *http.Request) string {
	session, _ := config.GetSessionStore().Get(r, config.CookieKeySession)
	if successes := session.Flashes("success"); len(successes) > 0 {
		return successes[0].(string)
	}
	return ""
}
