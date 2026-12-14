package middlewares

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/securecookie"
	"github.com/oauth2-proxy/mockoidc"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"

	"github.com/muety/wakapi/config"
	"github.com/muety/wakapi/mocks"
	"github.com/muety/wakapi/models"
	routeutils "github.com/muety/wakapi/routes/utils"
	testutils "github.com/muety/wakapi/utils/test"
)

func TestAuthenticateMiddleware_ServeHTTP_ApiKeyRejectedForWebModality(t *testing.T) {
	config.Set(config.Empty())

	testApiKey := "z5uig69cn9ut93n"
	testToken := base64.StdEncoding.EncodeToString([]byte(testApiKey))

	r := httptest.NewRequest(http.MethodGet, "/summary", nil)
	r.Header.Set("Authorization", fmt.Sprintf("Basic %s", testToken))
	w := httptest.NewRecorder()

	userServiceMock := new(mocks.UserServiceMock)

	sut := NewWebAuthenticateMiddleware(userServiceMock)
	nextCalled := false
	sut.ServeHTTP(w, r, func(_ http.ResponseWriter, _ *http.Request) {
		nextCalled = true
	})

	assert.Equal(t, http.StatusUnauthorized, w.Code)
	assert.False(t, nextCalled)
	userServiceMock.AssertNotCalled(t, "GetUserByKey")
}

func TestAuthenticateMiddleware_ServeHTTP_ApiKeyQueryRejectedForWebModality(t *testing.T) {
	config.Set(config.Empty())

	testApiKey := "z5uig69cn9ut93n"

	r := httptest.NewRequest(http.MethodGet, fmt.Sprintf("/summary?api_key=%s", testApiKey), nil)
	w := httptest.NewRecorder()

	userServiceMock := new(mocks.UserServiceMock)

	sut := NewWebAuthenticateMiddleware(userServiceMock)
	nextCalled := false
	sut.ServeHTTP(w, r, func(_ http.ResponseWriter, _ *http.Request) {
		nextCalled = true
	})

	assert.Equal(t, http.StatusUnauthorized, w.Code)
	assert.False(t, nextCalled)
	userServiceMock.AssertNotCalled(t, "GetUserByKey")
}

func TestAuthenticateMiddleware_ServeHTTP_ApiKeyAcceptedForApiModality(t *testing.T) {
	config.Set(config.Empty())

	testApiKey := "z5uig69cn9ut93n"
	testToken := base64.StdEncoding.EncodeToString([]byte(testApiKey))
	testUser := &models.User{ID: "user01", ApiKey: testApiKey}

	r := httptest.NewRequest(http.MethodGet, "/api/summary", nil)
	r.Header.Set("Authorization", fmt.Sprintf("Basic %s", testToken))
	r = r.WithContext(context.WithValue(r.Context(), config.KeySharedData, config.NewSharedData()))
	w := httptest.NewRecorder()

	userServiceMock := new(mocks.UserServiceMock)
	userServiceMock.On("GetUserByKey", testApiKey, false).Return(testUser, nil)

	sut := NewApiAuthenticateMiddleware(userServiceMock)
	nextCalled := false
	var principal *models.User
	sut.ServeHTTP(w, r, func(_ http.ResponseWriter, req *http.Request) {
		nextCalled = true
		principal = GetPrincipal(req)
	})

	assert.Equal(t, http.StatusOK, w.Code)
	assert.True(t, nextCalled)
	assert.Equal(t, testUser, principal)
}

func TestAuthenticateMiddleware_ServeHTTP_CookieAcceptedForWebModality(t *testing.T) {
	cfg := config.Empty()
	cfg.Security.CookieKeyBytes = securecookie.GenerateRandomKey(128)
	config.Set(cfg)
	config.InitializeCookies()

	testUser := &models.User{ID: "user01", Password: "password-hash"}

	authCookie, err := routeutils.CreateAuthCookie(testUser.ID, testUser.Password)
	assert.NoError(t, err)

	r := httptest.NewRequest(http.MethodGet, "/summary", nil)
	r.AddCookie(authCookie)
	r = r.WithContext(context.WithValue(r.Context(), config.KeySharedData, config.NewSharedData()))
	w := httptest.NewRecorder()

	userServiceMock := new(mocks.UserServiceMock)
	userServiceMock.On("GetUserById", testUser.ID).Return(testUser, nil)

	sut := NewWebAuthenticateMiddleware(userServiceMock)
	nextCalled := false
	var principal *models.User
	sut.ServeHTTP(w, r, func(_ http.ResponseWriter, req *http.Request) {
		nextCalled = true
		principal = GetPrincipal(req)
	})

	assert.Equal(t, http.StatusOK, w.Code)
	assert.True(t, nextCalled)
	assert.Equal(t, testUser, principal)
}

func TestAuthenticateMiddleware_ServeHTTP_ApiKeyQueryAcceptedForApiModality(t *testing.T) {
	config.Set(config.Empty())

	testApiKey := "z5uig69cn9ut93n"
	testUser := &models.User{ID: "user01", ApiKey: testApiKey}

	r := httptest.NewRequest(http.MethodGet, fmt.Sprintf("/api/summary?api_key=%s", testApiKey), nil)
	r = r.WithContext(context.WithValue(r.Context(), config.KeySharedData, config.NewSharedData()))
	w := httptest.NewRecorder()

	userServiceMock := new(mocks.UserServiceMock)
	userServiceMock.On("GetUserByKey", testApiKey, false).Return(testUser, nil)

	sut := NewApiAuthenticateMiddleware(userServiceMock)
	nextCalled := false
	var principal *models.User
	sut.ServeHTTP(w, r, func(_ http.ResponseWriter, req *http.Request) {
		nextCalled = true
		principal = GetPrincipal(req)
	})

	assert.Equal(t, http.StatusOK, w.Code)
	assert.True(t, nextCalled)
	assert.Equal(t, testUser, principal)
}

func TestAuthenticateMiddleware_WithModalities(t *testing.T) {
	userServiceMock := new(mocks.UserServiceMock)

	sut := NewAuthenticateMiddleware(userServiceMock)
	assert.True(t, sut.allows(AuthModalityCookie))
	assert.True(t, sut.allows(AuthModalityOidc))
	assert.True(t, sut.allows(AuthModalityApiKey))
	assert.True(t, sut.allows(AuthModalityTrustedHeader))

	sut.WithModalities(AuthModalityApiKey)
	assert.False(t, sut.allows(AuthModalityCookie))
	assert.False(t, sut.allows(AuthModalityOidc))
	assert.True(t, sut.allows(AuthModalityApiKey))
	assert.False(t, sut.allows(AuthModalityTrustedHeader))

	sut.WithModalities()
	assert.False(t, sut.allows(AuthModalityCookie))
	assert.False(t, sut.allows(AuthModalityOidc))
	assert.False(t, sut.allows(AuthModalityApiKey))
	assert.False(t, sut.allows(AuthModalityTrustedHeader))
}

func TestAuthenticateMiddleware_tryGetUserByApiKeyHeader_Success(t *testing.T) {
	testApiKey := "z5uig69cn9ut93n"
	testToken := base64.StdEncoding.EncodeToString([]byte(testApiKey))
	testUser := &models.User{ApiKey: testApiKey}
	// In the case of the API Key from User Model - it's always full access
	testApiKeyRequireFullAccess := false

	mockRequest := &http.Request{
		Header: http.Header{
			"Authorization": []string{fmt.Sprintf("Basic %s", testToken)},
		},
	}

	userServiceMock := new(mocks.UserServiceMock)
	userServiceMock.On("GetUserByKey", testApiKey, testApiKeyRequireFullAccess).Return(testUser, nil)

	sut := NewAuthenticateMiddleware(userServiceMock)

	result, err := sut.tryGetUserByApiKeyHeader(mockRequest)

	assert.Nil(t, err)
	assert.Equal(t, testUser, result)
}

func TestAuthenticateMiddleware_tryGetUserByApiKeyHeader_Invalid(t *testing.T) {
	testApiKey := "z5uig69cn9ut93n"
	testToken := base64.StdEncoding.EncodeToString([]byte(testApiKey))

	mockRequest := &http.Request{
		Header: http.Header{
			// 'Basic' prefix missing here
			"Authorization": []string{fmt.Sprintf("%s", testToken)},
		},
	}

	userServiceMock := new(mocks.UserServiceMock)

	sut := NewAuthenticateMiddleware(userServiceMock)
	sut.WithFullAccessOnly(false)

	result, err := sut.tryGetUserByApiKeyHeader(mockRequest)

	assert.Error(t, err)
	assert.Nil(t, result)
}

func TestAuthenticateMiddleware_tryGetUserByApiKeyHeaderWithReadOnlyKey_Invalid(t *testing.T) {
	testApiKey := "read-only-additional-key"
	testToken := base64.StdEncoding.EncodeToString([]byte(testApiKey))

	mockRequest := &http.Request{
		Header: http.Header{
			"Authorization": []string{fmt.Sprintf("Basic %s", testToken)},
		},
	}

	userServiceMock := new(mocks.UserServiceMock)
	userServiceMock.On("GetUserByKey", testApiKey, true).Return(nil, errors.New("forbidden: requires full access"))

	sut := NewAuthenticateMiddleware(userServiceMock)
	sut.WithFullAccessOnly(true)

	result, err := sut.tryGetUserByApiKeyHeader(mockRequest)

	assert.Error(t, err)
	assert.Nil(t, result)
}

func TestAuthenticateMiddleware_tryGetUserByApiKeyQuery_Success(t *testing.T) {
	testApiKey := "z5uig69cn9ut93n"
	testUser := &models.User{ApiKey: testApiKey}
	// In the case of the API Key from User Model - it's always full access
	testApiKeyRequireFullAccess := true

	params := url.Values{}
	params.Add("api_key", testApiKey)
	mockRequest := &http.Request{
		URL: &url.URL{
			RawQuery: params.Encode(),
		},
	}

	userServiceMock := new(mocks.UserServiceMock)
	userServiceMock.On("GetUserByKey", testApiKey, testApiKeyRequireFullAccess).Return(testUser, nil)

	sut := NewAuthenticateMiddleware(userServiceMock)
	sut.WithFullAccessOnly(true)

	result, err := sut.tryGetUserByApiKeyQuery(mockRequest)

	assert.Nil(t, err)
	assert.Equal(t, testUser, result)
}

func TestAuthenticateMiddleware_tryGetUserByApiKeyQuery_Invalid(t *testing.T) {
	testApiKey := "z5uig69cn9ut93n"

	params := url.Values{}
	params.Add("token", testApiKey)
	mockRequest := &http.Request{
		URL: &url.URL{
			RawQuery: params.Encode(),
		},
	}

	userServiceMock := new(mocks.UserServiceMock)

	sut := NewAuthenticateMiddleware(userServiceMock)

	result, actualErr := sut.tryGetUserByApiKeyQuery(mockRequest)

	assert.Error(t, actualErr)
	assert.Equal(t, errEmptyKey, actualErr)
	assert.Nil(t, result)
}

func TestAuthenticateMiddleware_tryGetUserByTrustedHeader_Disabled(t *testing.T) {
	cfg := config.Empty()
	cfg.Security.TrustedHeaderAuth = false
	cfg.Security.TrustedHeaderAuthKey = "Remote-User"
	cfg.Security.TrustReverseProxyIps = "127.0.0.1,::1"
	cfg.Security.ParseTrustReverseProxyIPs()
	config.Set(cfg)

	testUser := &models.User{ID: "user01"}

	mockRequest := &http.Request{
		Header:     http.Header{"Remote-User": []string{testUser.ID}},
		RemoteAddr: "127.0.0.1:54654",
	}

	userServiceMock := new(mocks.UserServiceMock)
	userServiceMock.On("GetUserById", testUser.ID).Return(testUser, nil)

	sut := NewAuthenticateMiddleware(userServiceMock)

	result, actualErr := sut.tryGetUserByTrustedHeader(mockRequest, false)
	assert.Error(t, actualErr)
	assert.Nil(t, result)
}

func TestAuthenticateMiddleware_tryGetUserByTrustedHeader_Untrusted(t *testing.T) {
	cfg := config.Empty()
	cfg.Security.TrustedHeaderAuth = true
	cfg.Security.TrustedHeaderAuthKey = "Remote-User"
	cfg.Security.TrustReverseProxyIps = "127.0.0.1,::1,192.168.0.1,192.168.178.0/24,33b7:08d8:c07a:c2ee:0fac:cb95:dadc:dafb,1ddc:e2d6:dcce:ab6c::1/64"
	cfg.Security.ParseTrustReverseProxyIPs()
	config.Set(cfg)

	testIps := []string{"192.168.0.2", "192.168.179.35", "[33b7:08d8:c07a:c2ee:0fac:cb95:dadc:dafa]", "[1ddc:e2d6:dcce:ab6b:1ba7:7aaa:58dc:a42b]"} // none of these should be authorized
	testUser := &models.User{ID: "user01"}

	for _, ip := range testIps {
		mockRequest := &http.Request{
			Header: http.Header{
				"Remote-User":     []string{testUser.ID},
				"X-Forwarded-For": []string{"192.168.0.1"}, // forward for some trusted ip -> header should be ignored for auth. checks, because only actual reverse proxy must be legitimized
			},
			RemoteAddr: fmt.Sprintf("%s:54654", ip),
		}

		userServiceMock := new(mocks.UserServiceMock)
		userServiceMock.On("GetUserById", testUser.ID).Return(testUser, nil)

		sut := NewAuthenticateMiddleware(userServiceMock)

		result, actualErr := sut.tryGetUserByTrustedHeader(mockRequest, false)
		assert.Error(t, actualErr)
		assert.Nil(t, result)
	}
}

func TestAuthenticateMiddleware_tryGetUserByTrustedHeader_Success(t *testing.T) {
	cfg := config.Empty()
	cfg.Security.TrustedHeaderAuth = true
	cfg.Security.TrustedHeaderAuthKey = "Remote-User"
	cfg.Security.TrustReverseProxyIps = "127.0.0.1,::1,192.168.0.1,192.168.178.0/24,33b7:08d8:c07a:c2ee:0fac:cb95:dadc:dafb,1ddc:e2d6:dcce:ab6c::1/64"
	cfg.Security.ParseTrustReverseProxyIPs()
	config.Set(cfg)

	testIps := []string{"127.0.0.1", "[::1]", "192.168.0.1", "192.168.178.1", "192.168.178.35", "[33b7:08d8:c07a:c2ee:0fac:cb95:dadc:dafb]", "[1ddc:e2d6:dcce:ab6c:2ba7:7aaa:58dc:a42b]", "[1ddc:e2d6:dcce:ab6c:1ba7:7aaa:58dc:a42b]"} // all of these should be authorized
	testUser := &models.User{ID: "user01"}

	for _, ip := range testIps {
		mockRequest := &http.Request{
			Header:     http.Header{"Remote-User": []string{testUser.ID}},
			RemoteAddr: fmt.Sprintf("%s:54654", ip),
		}

		userServiceMock := new(mocks.UserServiceMock)
		userServiceMock.On("GetUserById", testUser.ID).Return(testUser, nil)

		sut := NewAuthenticateMiddleware(userServiceMock)

		result, actualErr := sut.tryGetUserByTrustedHeader(mockRequest, false)
		assert.Equal(t, testUser, result)
		assert.Nil(t, actualErr)
	}
}

func TestAuthenticateMiddleware_tryGetUserByTrustedHeader_NoSignup(t *testing.T) {
	cfg := config.Empty()
	cfg.Security.TrustedHeaderAuth = true
	cfg.Security.TrustedHeaderAuthAllowSignup = false
	cfg.Security.TrustedHeaderAuthKey = "Remote-User"
	cfg.Security.TrustReverseProxyIps = "127.0.0.1,::1,192.168.0.1,192.168.178.0/24,33b7:08d8:c07a:c2ee:0fac:cb95:dadc:dafb,1ddc:e2d6:dcce:ab6c::1/64"
	cfg.Security.ParseTrustReverseProxyIPs()
	config.Set(cfg)

	testIps := []string{"127.0.0.1", "[::1]", "192.168.0.1", "192.168.178.1", "192.168.178.35", "[33b7:08d8:c07a:c2ee:0fac:cb95:dadc:dafb]", "[1ddc:e2d6:dcce:ab6c:2ba7:7aaa:58dc:a42b]", "[1ddc:e2d6:dcce:ab6c:1ba7:7aaa:58dc:a42b]"} // all of these should be authorized
	testUser := &models.User{ID: "nonexisting"}

	for _, ip := range testIps {
		mockRequest := &http.Request{
			Header:     http.Header{"Remote-User": []string{testUser.ID}},
			RemoteAddr: fmt.Sprintf("%s:54654", ip),
		}

		userServiceMock := new(mocks.UserServiceMock)
		userServiceMock.On("GetUserById", testUser.ID).Return(nil, errors.New("record not found"))

		sut := NewAuthenticateMiddleware(userServiceMock)

		result, actualErr := sut.tryGetUserByTrustedHeader(mockRequest, false)
		assert.Error(t, actualErr)
		assert.Nil(t, result)
		userServiceMock.AssertNumberOfCalls(t, "GetUserById", 1)
	}
}

func TestAuthenticateMiddleware_tryGetUserByTrustedHeader_Signup(t *testing.T) {
	cfg := config.Empty()
	cfg.Security.TrustedHeaderAuth = true
	cfg.Security.TrustedHeaderAuthAllowSignup = true
	cfg.Security.TrustedHeaderAuthKey = "Remote-User"
	cfg.Security.TrustReverseProxyIps = "127.0.0.1,::1,192.168.0.1,192.168.178.0/24,33b7:08d8:c07a:c2ee:0fac:cb95:dadc:dafb,1ddc:e2d6:dcce:ab6c::1/64"
	cfg.Security.ParseTrustReverseProxyIPs()
	config.Set(cfg)

	testIps := []string{"127.0.0.1", "[::1]", "192.168.0.1", "192.168.178.1", "192.168.178.35", "[33b7:08d8:c07a:c2ee:0fac:cb95:dadc:dafb]", "[1ddc:e2d6:dcce:ab6c:2ba7:7aaa:58dc:a42b]", "[1ddc:e2d6:dcce:ab6c:1ba7:7aaa:58dc:a42b]"} // all of these should be authorized
	testUser := &models.User{ID: "tobecreated"}

	for _, ip := range testIps {
		mockRequest := &http.Request{
			Header:     http.Header{"Remote-User": []string{testUser.ID}},
			RemoteAddr: fmt.Sprintf("%s:54654", ip),
		}

		userServiceMock := new(mocks.UserServiceMock)
		userServiceMock.On("GetUserById", testUser.ID).Return(nil, errors.New("record not found"))
		userServiceMock.On("CreateOrGet", mock.Anything, false).Return(testUser, true, nil)
		userServiceMock.On("GetUserById", testUser.ID).Return(testUser, nil)

		sut := NewAuthenticateMiddleware(userServiceMock)

		result, actualErr := sut.tryGetUserByTrustedHeader(mockRequest, true)
		assert.Error(t, actualErr)
		assert.Nil(t, result)
		userServiceMock.AssertNumberOfCalls(t, "GetUserById", 2)
	}
}

func TestAuthenticateMiddleware_tryGetUserByOidc_NoToken(t *testing.T) {
	config.Set(config.Empty())

	userServiceMock := new(mocks.UserServiceMock)

	r := httptest.NewRequest(http.MethodGet, "/summary", nil)
	w := httptest.NewRecorder()

	sut := NewAuthenticateMiddleware(userServiceMock)

	result, err := sut.tryGetUserByOidc(w, r)

	assert.Error(t, err)
	assert.Nil(t, result)
}

func TestAuthenticateMiddleware_tryGetUserByOidc_ValidToken(t *testing.T) {
	const (
		testProvider = "mock"
		testSub      = "testsub"
		testEmail    = "test@example.com"
	)
	var testUser = &models.User{ID: "testuser"}

	oidcMock, _ := mockoidc.Run()
	defer oidcMock.Shutdown()

	cfg := config.Empty()
	config.Set(cfg)
	config.WithOidcProvider(cfg, testProvider, oidcMock.ClientID, oidcMock.ClientSecret, oidcMock.Addr()+"/oidc", "")

	r := httptest.NewRequest(http.MethodGet, "/summary", nil)
	w := httptest.NewRecorder()

	session, err := oidcMock.SessionStore.NewSession(
		"openid profile email",
		"",
		&mockoidc.MockUser{
			Subject:           testSub,
			Email:             testEmail,
			PreferredUsername: testUser.ID,
		},
		"code",
		"method",
	)
	assert.NoError(t, err)

	idToken, err := session.IDToken(oidcMock.Config(), oidcMock.Keypair, time.Now())
	assert.NoError(t, err)

	r.AddCookie(cfg.CreateCookie(config.CookieKeyOidcProvider, testProvider))
	r.AddCookie(cfg.CreateCookie(config.CookieKeyOidcIdToken, idToken))

	userServiceMock := new(mocks.UserServiceMock)
	userServiceMock.On("GetUserByOidc", testProvider, testSub).Return(testUser, nil)

	sut := NewAuthenticateMiddleware(userServiceMock)

	result, err := sut.tryGetUserByOidc(w, r)
	assert.NoError(t, err)
	assert.Equal(t, testUser, result)
}

func TestAuthenticateMiddleware_tryGetUserByOidc_ExpiredTokenNoRefreshToken(t *testing.T) {
	const (
		testProvider = "mock"
		testSub      = "testsub"
		testEmail    = "test@example.com"
	)
	var testUser = &models.User{ID: "testuser"}

	oidcMock, _ := mockoidc.Run()
	defer oidcMock.Shutdown()

	cfg := config.Empty()
	config.Set(cfg)
	config.WithOidcProvider(cfg, testProvider, oidcMock.ClientID, oidcMock.ClientSecret, oidcMock.Addr()+"/oidc", "")

	r := httptest.NewRequest(http.MethodGet, "/summary", nil)
	w := httptest.NewRecorder()

	session, err := oidcMock.SessionStore.NewSession(
		"openid profile email",
		"",
		&mockoidc.MockUser{
			Subject:           testSub,
			Email:             testEmail,
			PreferredUsername: testUser.ID,
		},
		"code",
		"method",
	)
	assert.NoError(t, err)

	oidcMockConfig := oidcMock.Config()
	// Ensure the token is expired
	tokenIssuedTime := time.Now().Add(-oidcMockConfig.AccessTTL * 2)

	idToken, err := session.IDToken(oidcMockConfig, oidcMock.Keypair, tokenIssuedTime)
	assert.NoError(t, err)

	r.AddCookie(cfg.CreateCookie(config.CookieKeyOidcProvider, testProvider))
	r.AddCookie(cfg.CreateCookie(config.CookieKeyOidcIdToken, idToken))

	userServiceMock := new(mocks.UserServiceMock)
	userServiceMock.On("GetUserByOidc", testProvider, testSub).Return(testUser, nil)

	sut := NewAuthenticateMiddleware(userServiceMock)

	_, err = sut.tryGetUserByOidc(w, r)
	assert.Error(t, err)
}

func TestAuthenticateMiddleware_tryGetUserByOidc_ExpiredTokenWithRefreshToken(t *testing.T) {
	const (
		testProvider = "mock"
		testSub      = "testsub"
		testEmail    = "test@example.com"
	)
	var testUser = &models.User{ID: "testuser"}

	oidcMock, _ := mockoidc.Run()
	defer oidcMock.Shutdown()

	cfg := config.Empty()
	config.Set(cfg)
	config.WithOidcProvider(cfg, testProvider, oidcMock.ClientID, oidcMock.ClientSecret, oidcMock.Addr()+"/oidc", "")

	r := httptest.NewRequest(http.MethodGet, "/summary", nil)
	w := httptest.NewRecorder()

	session, err := oidcMock.SessionStore.NewSession(
		"openid profile email",
		"",
		&mockoidc.MockUser{
			Subject:           testSub,
			Email:             testEmail,
			PreferredUsername: testUser.ID,
		},
		"code",
		"method",
	)
	assert.NoError(t, err)

	oidcMockConfig := oidcMock.Config()
	// Ensure the token is expired
	tokenIssuedTime := time.Now().Add(-oidcMockConfig.AccessTTL * 2)

	idToken, err := session.IDToken(oidcMockConfig, oidcMock.Keypair, tokenIssuedTime)
	assert.NoError(t, err)
	refreshToken, err := session.RefreshToken(oidcMockConfig, oidcMock.Keypair, tokenIssuedTime)
	assert.NoError(t, err)

	r.AddCookie(cfg.CreateCookie(config.CookieKeyOidcProvider, testProvider))
	r.AddCookie(cfg.CreateCookie(config.CookieKeyOidcIdToken, idToken))
	r.AddCookie(cfg.CreateCookie(config.CookieKeyOidcRefreshToken, refreshToken))

	userServiceMock := new(mocks.UserServiceMock)
	userServiceMock.On("GetUserByOidc", testProvider, testSub).Return(testUser, nil)

	sut := NewAuthenticateMiddleware(userServiceMock)

	result, err := sut.tryGetUserByOidc(w, r)
	assert.NoError(t, err)
	assert.Equal(t, testUser, result)

	// Check that refresh token and id token are set
	testutils.AssertContainsHeaderMatching(t, w.Header(), "Set-Cookie", func(value string) bool {
		return strings.Contains(value, "oidc_id_token=")
	}, "OIDC id_token cookie not set in response")
	testutils.AssertContainsHeaderMatching(t, w.Header(), "Set-Cookie", func(value string) bool {
		return strings.Contains(value, "oidc_refresh_token=")
	})
}
func TestAuthenticateMiddleware_tryGetUserByCookie_ValidYoungSession(t *testing.T) {
	cfg := config.Empty()
	cfg.Security.CookieKeyBytes = securecookie.GenerateRandomKey(128)
	cfg.Security.CookieMaxAgeSec = 3600
	config.Set(cfg)
	config.InitializeCookies()

	testUser := &models.User{ID: "testuser01", Password: "password-hash"}
	// 50 minutes remaining (> 30 minute half threshold) -> should not refresh
	authCookie, err := routeutils.CreateAuthCookieWithExpiry(testUser.ID, "password-hash", time.Now().Add(50*time.Minute))
	assert.NoError(t, err)

	r := httptest.NewRequest(http.MethodGet, "/summary", nil)
	r.AddCookie(authCookie)
	w := httptest.NewRecorder()

	userServiceMock := new(mocks.UserServiceMock)
	userServiceMock.On("GetUserById", testUser.ID).Return(testUser, nil)

	sut := NewWebAuthenticateMiddleware(userServiceMock)
	user, err := sut.tryGetUserByCookie(w, r)

	assert.NoError(t, err)
	assert.Equal(t, testUser, user)
	assert.Empty(t, w.Header().Values("Set-Cookie"))
}

func TestAuthenticateMiddleware_tryGetUserByCookie_ValidSessionPastThresholdRefreshes(t *testing.T) {
	cfg := config.Empty()
	cfg.Security.CookieKeyBytes = securecookie.GenerateRandomKey(128)
	cfg.Security.CookieMaxAgeSec = 3600
	config.Set(cfg)
	config.InitializeCookies()

	testUser := &models.User{ID: "testuser01", Password: "password-hash"}
	// 20 minutes remaining (<= 30 minute half threshold) -> should refresh
	authCookie, err := routeutils.CreateAuthCookieWithExpiry(testUser.ID, "password-hash", time.Now().Add(20*time.Minute))
	assert.NoError(t, err)

	r := httptest.NewRequest(http.MethodGet, "/summary", nil)
	r.AddCookie(authCookie)
	w := httptest.NewRecorder()

	userServiceMock := new(mocks.UserServiceMock)
	userServiceMock.On("GetUserById", testUser.ID).Return(testUser, nil)

	sut := NewWebAuthenticateMiddleware(userServiceMock)
	user, err := sut.tryGetUserByCookie(w, r)

	assert.NoError(t, err)
	assert.Equal(t, testUser, user)

	cookies := w.Result().Cookies()
	var refreshedCookie *http.Cookie
	for _, c := range cookies {
		if c.Name == config.CookieKeyAuth {
			refreshedCookie = c
			break
		}
	}
	assert.NotNil(t, refreshedCookie)
	assert.Equal(t, 3600, refreshedCookie.MaxAge)

	var refreshedData routeutils.CookieKeyData
	err = config.GetAuthCookie().Decode(config.CookieKeyAuth, refreshedCookie.Value, &refreshedData)
	assert.NoError(t, err)
	assert.Equal(t, testUser.ID, refreshedData.Username)
	assert.True(t, time.Unix(refreshedData.Expiry, 0).After(time.Now().Add(50*time.Minute)))
}

func TestAuthenticateMiddleware_tryGetUserByCookie_WithSessionCookieRefreshesBoth(t *testing.T) {
	cfg := config.Empty()
	cfg.Security.CookieKeyBytes = securecookie.GenerateRandomKey(128)
	cfg.Security.CookieMaxAgeSec = 3600
	config.Set(cfg)
	config.InitializeCookies()

	testUser := &models.User{ID: "testuser01", Password: "password-hash"}
	authCookie, err := routeutils.CreateAuthCookieWithExpiry(testUser.ID, "password-hash", time.Now().Add(15*time.Minute))
	assert.NoError(t, err)

	r := httptest.NewRequest(http.MethodGet, "/summary", nil)
	r.AddCookie(authCookie)

	session, err := config.GetSessionStore().Get(r, config.CookieKeySession)
	assert.NoError(t, err)
	session.Values["session_data"] = "test"
	wInit := httptest.NewRecorder()
	assert.NoError(t, session.Save(r, wInit))

	for _, c := range wInit.Result().Cookies() {
		if c.Name == config.CookieKeySession {
			r.AddCookie(c)
			break
		}
	}

	w := httptest.NewRecorder()
	userServiceMock := new(mocks.UserServiceMock)
	userServiceMock.On("GetUserById", testUser.ID).Return(testUser, nil)

	sut := NewWebAuthenticateMiddleware(userServiceMock)
	user, err := sut.tryGetUserByCookie(w, r)

	assert.NoError(t, err)
	assert.Equal(t, testUser, user)

	cookies := w.Result().Cookies()
	var hasAuth, hasSession bool
	for _, c := range cookies {
		if c.Name == config.CookieKeyAuth {
			hasAuth = true
		}
		if c.Name == config.CookieKeySession {
			hasSession = true
		}
	}
	assert.True(t, hasAuth)
	assert.True(t, hasSession)
}

func TestAuthenticateMiddleware_tryGetUserByCookie_Expired(t *testing.T) {
	cfg := config.Empty()
	cfg.Security.CookieKeyBytes = securecookie.GenerateRandomKey(128)
	cfg.Security.CookieMaxAgeSec = 3600
	config.Set(cfg)
	config.InitializeCookies()

	testUser := &models.User{ID: "testuser01", Password: "password-hash"}
	authCookie, err := routeutils.CreateAuthCookieWithExpiry(testUser.ID, "password-hash", time.Now().Add(-10*time.Minute))
	assert.NoError(t, err)

	r := httptest.NewRequest(http.MethodGet, "/summary", nil)
	r.AddCookie(authCookie)
	w := httptest.NewRecorder()

	userServiceMock := new(mocks.UserServiceMock)
	sut := NewWebAuthenticateMiddleware(userServiceMock)
	user, err := sut.tryGetUserByCookie(w, r)

	assert.Error(t, err)
	assert.Contains(t, err.Error(), "cookie is expired")
	assert.Nil(t, user)
	assert.Empty(t, w.Header().Values("Set-Cookie"))
	userServiceMock.AssertNotCalled(t, "GetUserById")
}

func TestAuthenticateMiddleware_tryGetUserByCookie_Invalid(t *testing.T) {
	cfg := config.Empty()
	cfg.Security.CookieKeyBytes = securecookie.GenerateRandomKey(128)
	config.Set(cfg)
	config.InitializeCookies()

	r := httptest.NewRequest(http.MethodGet, "/summary", nil)
	r.AddCookie(&http.Cookie{Name: config.CookieKeyAuth, Value: "malformed.cookie.value"})
	w := httptest.NewRecorder()

	userServiceMock := new(mocks.UserServiceMock)
	sut := NewWebAuthenticateMiddleware(userServiceMock)
	user, err := sut.tryGetUserByCookie(w, r)

	assert.Error(t, err)
	assert.Contains(t, err.Error(), "cookie is invalid")
	assert.Nil(t, user)
	assert.Empty(t, w.Header().Values("Set-Cookie"))
}

func TestAuthenticateMiddleware_tryGetUserByCookie_Missing(t *testing.T) {
	cfg := config.Empty()
	config.Set(cfg)

	r := httptest.NewRequest(http.MethodGet, "/summary", nil)
	w := httptest.NewRecorder()

	userServiceMock := new(mocks.UserServiceMock)
	sut := NewWebAuthenticateMiddleware(userServiceMock)
	user, err := sut.tryGetUserByCookie(w, r)

	assert.Error(t, err)
	assert.Contains(t, err.Error(), "missing authentication")
	assert.Nil(t, user)
}

func TestAuthenticateMiddleware_tryGetUserByCookie_UserNotFound(t *testing.T) {
	cfg := config.Empty()
	cfg.Security.CookieKeyBytes = securecookie.GenerateRandomKey(128)
	cfg.Security.CookieMaxAgeSec = 3600
	config.Set(cfg)
	config.InitializeCookies()

	authCookie, err := routeutils.CreateAuthCookieWithExpiry("deleted_user", "password-hash", time.Now().Add(10*time.Minute))
	assert.NoError(t, err)

	r := httptest.NewRequest(http.MethodGet, "/summary", nil)
	r.AddCookie(authCookie)
	w := httptest.NewRecorder()

	userServiceMock := new(mocks.UserServiceMock)
	userServiceMock.On("GetUserById", "deleted_user").Return(nil, errors.New("record not found"))

	sut := NewWebAuthenticateMiddleware(userServiceMock)
	user, err := sut.tryGetUserByCookie(w, r)

	assert.Error(t, err)
	assert.Nil(t, user)
	// Refreshed cookie must not be set if user does not exist in DB
	assert.Empty(t, w.Header().Values("Set-Cookie"))
}

func TestAuthenticateMiddleware_ServeHTTP_CookieAutoRefreshEndToEnd(t *testing.T) {
	cfg := config.Empty()
	cfg.Security.CookieKeyBytes = securecookie.GenerateRandomKey(128)
	cfg.Security.CookieMaxAgeSec = 3600
	config.Set(cfg)
	config.InitializeCookies()

	testUser := &models.User{ID: "active_user", Password: "password-hash"}
	authCookie, err := routeutils.CreateAuthCookieWithExpiry(testUser.ID, "password-hash", time.Now().Add(10*time.Minute))
	assert.NoError(t, err)

	r := httptest.NewRequest(http.MethodGet, "/summary", nil)
	r.AddCookie(authCookie)
	r = r.WithContext(context.WithValue(r.Context(), config.KeySharedData, config.NewSharedData()))
	w := httptest.NewRecorder()

	userServiceMock := new(mocks.UserServiceMock)
	userServiceMock.On("GetUserById", testUser.ID).Return(testUser, nil)

	sut := NewWebAuthenticateMiddleware(userServiceMock).WithRedirectTarget("/login")
	nextCalled := false
	var principal *models.User
	sut.ServeHTTP(w, r, func(_ http.ResponseWriter, req *http.Request) {
		nextCalled = true
		principal = GetPrincipal(req)
	})

	assert.True(t, nextCalled)
	assert.Equal(t, testUser, principal)

	var refreshedCookie *http.Cookie
	for _, c := range w.Result().Cookies() {
		if c.Name == config.CookieKeyAuth {
			refreshedCookie = c
			break
		}
	}
	assert.NotNil(t, refreshedCookie)
	assert.Equal(t, 3600, refreshedCookie.MaxAge)
}

func TestAuthenticateMiddleware_ServeHTTP_CookieExpiredRedirectsAndClears(t *testing.T) {
	cfg := config.Empty()
	cfg.Security.CookieKeyBytes = securecookie.GenerateRandomKey(128)
	cfg.Security.CookieMaxAgeSec = 3600
	config.Set(cfg)
	config.InitializeCookies()

	authCookie, err := routeutils.CreateAuthCookieWithExpiry("expired_user", "password-hash", time.Now().Add(-5*time.Minute))
	assert.NoError(t, err)

	r := httptest.NewRequest(http.MethodGet, "/summary", nil)
	r.AddCookie(authCookie)
	w := httptest.NewRecorder()

	userServiceMock := new(mocks.UserServiceMock)
	sut := NewWebAuthenticateMiddleware(userServiceMock).
		WithRedirectTarget("/login").
		WithRedirectErrorMessage("unauthorized")

	nextCalled := false
	sut.ServeHTTP(w, r, func(_ http.ResponseWriter, _ *http.Request) {
		nextCalled = true
	})

	assert.False(t, nextCalled)
	assert.Equal(t, http.StatusFound, w.Code)
	assert.Equal(t, "/login", w.Header().Get("Location"))

	// Verify that auth cookie is cleared (MaxAge -1)
	var clearedAuthCookie *http.Cookie
	for _, c := range w.Result().Cookies() {
		if c.Name == config.CookieKeyAuth {
			clearedAuthCookie = c
			break
		}
	}
	assert.NotNil(t, clearedAuthCookie)
	assert.Equal(t, -1, clearedAuthCookie.MaxAge)
}
