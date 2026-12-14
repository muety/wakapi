package middlewares

import (
	"crypto/subtle"
	"errors"
	"fmt"
	"net"
	"net/http"
	"strings"
	"uuid"

	"github.com/duke-git/lancet/v2/slice"

	conf "github.com/muety/wakapi/config"
	"github.com/muety/wakapi/models"
	routeutils "github.com/muety/wakapi/routes/utils"
	"github.com/muety/wakapi/services"
	"github.com/muety/wakapi/utils"
)

const (
	// queryApiKey is the query parameter name for api key.
	queryApiKey = "api_key"
)

var (
	errEmptyKey        = fmt.Errorf("the api_key is empty")
	errUnauthenticated = errors.New("no authentication modality succeeded")
)

type AuthModality uint8

const (
	AuthModalityCookie AuthModality = 1 << iota
	AuthModalityOidc
	AuthModalityApiKey
	AuthModalityTrustedHeader
)

const authModalityAll = AuthModalityCookie | AuthModalityOidc | AuthModalityApiKey | AuthModalityTrustedHeader

type AuthenticateMiddleware struct {
	config               *conf.Config
	userSrvc             services.IUserService
	optionalForPaths     []string
	optionalForMethods   []string
	redirectTarget       string // optional
	redirectErrorMessage string // optional
	requireFullAccessKey bool   // true only for heartbeat routes
	allowedModalities    AuthModality
}

func NewAuthenticateMiddleware(userService services.IUserService) *AuthenticateMiddleware {
	return &AuthenticateMiddleware{
		config:               conf.Get(),
		userSrvc:             userService,
		optionalForPaths:     []string{},
		optionalForMethods:   []string{},
		requireFullAccessKey: false,
		allowedModalities:    authModalityAll,
	}
}

func NewWebAuthenticateMiddleware(userService services.IUserService) *AuthenticateMiddleware {
	return NewAuthenticateMiddleware(userService).WithModalities(AuthModalityCookie, AuthModalityOidc, AuthModalityTrustedHeader)
}

func NewApiAuthenticateMiddleware(userService services.IUserService) *AuthenticateMiddleware {
	return NewAuthenticateMiddleware(userService).WithModalities(AuthModalityCookie, AuthModalityOidc, AuthModalityApiKey, AuthModalityTrustedHeader)
}

func (m *AuthenticateMiddleware) WithModalities(modalities ...AuthModality) *AuthenticateMiddleware {
	m.allowedModalities = 0
	for _, modality := range modalities {
		m.allowedModalities |= modality
	}
	return m
}

func (m *AuthenticateMiddleware) allows(modality AuthModality) bool {
	return m.allowedModalities&modality != 0
}

func (m *AuthenticateMiddleware) WithOptionalFor(paths ...string) *AuthenticateMiddleware {
	m.optionalForPaths = paths
	return m
}

func (m *AuthenticateMiddleware) WithOptionalForMethods(methods ...string) *AuthenticateMiddleware {
	m.optionalForMethods = methods
	return m
}

func (m *AuthenticateMiddleware) WithRedirectTarget(path string) *AuthenticateMiddleware {
	m.redirectTarget = path
	return m
}

func (m *AuthenticateMiddleware) WithRedirectErrorMessage(message string) *AuthenticateMiddleware {
	m.redirectErrorMessage = message
	return m
}

func (m *AuthenticateMiddleware) WithFullAccessOnly(requireFullAccess bool) *AuthenticateMiddleware {
	m.requireFullAccessKey = requireFullAccess
	return m
}

func (m *AuthenticateMiddleware) Handler(h http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		m.ServeHTTP(w, r, h.ServeHTTP)
	})
}

func (m *AuthenticateMiddleware) ServeHTTP(w http.ResponseWriter, r *http.Request, next http.HandlerFunc) {
	var user *models.User
	err := errUnauthenticated

	if m.allows(AuthModalityCookie) {
		user, err = m.tryGetUserByCookie(w, r)
	}
	if err != nil && m.allows(AuthModalityOidc) {
		user, err = m.tryGetUserByOidc(w, r)
	}
	if err != nil && m.allows(AuthModalityApiKey) {
		user, err = m.tryGetUserByApiKeyHeader(r)
	}
	if err != nil && m.allows(AuthModalityApiKey) {
		user, err = m.tryGetUserByApiKeyQuery(r)
	}
	if err != nil && m.allows(AuthModalityTrustedHeader) && m.config.Security.TrustedHeaderAuth {
		user, err = m.tryGetUserByTrustedHeader(r, m.config.Security.TrustedHeaderAuthAllowSignup)
	}

	if err != nil || user == nil {
		if m.isOptional(r) {
			next(w, r)
			return
		}

		if m.redirectTarget == "" {
			w.WriteHeader(http.StatusUnauthorized)
			w.Write([]byte(conf.ErrUnauthorized))
		} else {
			if m.redirectErrorMessage != "" {
				session, _ := conf.GetSessionStore().Get(r, conf.CookieKeySession)
				session.AddFlash(m.redirectErrorMessage, "error")
				session.Save(r, w)
			}
			http.SetCookie(w, m.config.GetClearCookie(models.AuthCookieKey))
			http.SetCookie(w, m.config.GetClearCookie(models.OidcProviderCookieKey))
			http.SetCookie(w, m.config.GetClearCookie(models.OidcIdTokenCookieKey))
			http.SetCookie(w, m.config.GetClearCookie(models.OidcRefreshTokenCookieKey))
			http.Redirect(w, r, m.redirectTarget, http.StatusFound)
		}
		return
	}

	SetPrincipal(r, user)
	next(w, r)
}

func (m *AuthenticateMiddleware) isOptional(r *http.Request) bool {
	for _, p := range m.optionalForPaths {
		if strings.HasPrefix(r.URL.Path, p) || r.URL.Path == p {
			return true
		}
	}
	for _, m := range m.optionalForMethods {
		if r.Method == strings.ToUpper(m) {
			return true
		}
	}
	return false
}

func (m *AuthenticateMiddleware) tryGetUserByApiKeyHeader(r *http.Request) (*models.User, error) {
	key, err := utils.ExtractBearerAuth(r)
	if err != nil {
		return nil, err
	}

	var user *models.User
	userKey := strings.TrimSpace(key)
	user, err = m.userSrvc.GetUserByKey(userKey, m.requireFullAccessKey)
	if err != nil {
		return nil, err
	}
	return user, nil
}

func (m *AuthenticateMiddleware) tryGetUserByApiKeyQuery(r *http.Request) (*models.User, error) {
	key := r.URL.Query().Get(queryApiKey)
	var user *models.User
	userKey := strings.TrimSpace(key)
	if userKey == "" {
		return nil, errEmptyKey
	}
	user, err := m.userSrvc.GetUserByKey(userKey, m.requireFullAccessKey)
	if err != nil {
		return nil, err
	}
	return user, nil
}

func (m *AuthenticateMiddleware) tryGetUserByTrustedHeader(r *http.Request, create bool) (*models.User, error) {
	if !m.config.Security.TrustedHeaderAuth {
		return nil, errors.New("trusted header auth disabled")
	}
	create = create && m.config.Security.TrustedHeaderAuthAllowSignup // double-check

	remoteUser := r.Header.Get(m.config.Security.TrustedHeaderAuthKey)
	if remoteUser == "" {
		return nil, errors.New("trusted header field empty")
	}
	if addr, err := net.ResolveTCPAddr("tcp", r.RemoteAddr); err != nil || !slice.ContainBy[net.IPNet](m.config.Security.TrustReverseProxyIPs(), func(ipNet net.IPNet) bool {
		return ipNet.Contains(addr.IP) // if err != nil, addr is nil
	}) {
		return nil, errors.New("reverse proxy not trusted")
	}

	user, err := m.userSrvc.GetUserById(remoteUser)
	if err == nil {
		return user, nil
	}

	if err.Error() != "record not found" || !create {
		return nil, err
	}

	// register new user solely based on upstream provided username (see https://github.com/muety/wakapi/issues/808)
	signup := &models.Signup{
		Username: remoteUser,
		Password: uuid.NewV4().String(), // throwaway random string as password
	}

	conf.Log().Request(r).Warn("registering new remotely authenticated user based on trusted header auth", "user_id", remoteUser)
	if _, _, err := m.userSrvc.CreateOrGet(signup, false); err != nil {
		return nil, err
	}
	return m.userSrvc.GetUserById(remoteUser)
}

func (m *AuthenticateMiddleware) tryGetUserByCookie(w http.ResponseWriter, r *http.Request) (*models.User, error) {
	cookieData, err := routeutils.ExtractCookieAuthData(r)
	if err != nil {
		return nil, err
	}

	user, err := m.userSrvc.GetUserById(cookieData.Username)
	if err != nil {
		return nil, err
	}

	// empty password shouldn't happen (oidc users get no wakapi_auth cookie at all), but nonetheless guard against that here to prevent
	// "stale login cookie account takeover" (see https://github.com/muety/wakapi/issues/1020)
	if user.Password == "" || subtle.ConstantTimeCompare([]byte(cookieData.PasswordHash), []byte(routeutils.HashPasswordBinding(user.Password))) != 1 {
		return nil, errors.New("invalid password hash") // users with identical password still won't have same hash thanks to argon2id
	}

	if routeutils.ShouldRefreshCookie(cookieData.Expiry) {
		if cookie, err := routeutils.CreateAuthCookie(user.ID, user.Password); err == nil {
			http.SetCookie(w, cookie)
		}
		_ = routeutils.RefreshSession(r, w)
	}

	return user, nil
}

func (m *AuthenticateMiddleware) tryGetUserByOidc(w http.ResponseWriter, r *http.Request) (*models.User, error) {
	idTokenPayload, err := routeutils.ExtractOidcAuth(w, r)
	if err != nil {
		return nil, err
	}
	user, err := m.userSrvc.GetUserByOidc(idTokenPayload.ProviderName, idTokenPayload.Subject)
	if err != nil {
		return nil, err
	}

	return user, nil
}
