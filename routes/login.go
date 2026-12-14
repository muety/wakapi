package routes

import (
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/dchest/captcha"
	"github.com/duke-git/lancet/v2/random"
	"github.com/duke-git/lancet/v2/slice"
	"github.com/go-chi/chi/v5"
	"github.com/go-chi/chi/v5/middleware"
	"github.com/go-chi/httprate"
	"github.com/go-webauthn/webauthn/protocol"
	"github.com/go-webauthn/webauthn/webauthn"
	conf "github.com/muety/wakapi/config"
	"github.com/muety/wakapi/middlewares"
	"github.com/muety/wakapi/models"
	"github.com/muety/wakapi/models/view"
	routeutils "github.com/muety/wakapi/routes/utils"
	"github.com/muety/wakapi/services"
	"github.com/muety/wakapi/utils"
	"golang.org/x/oauth2"
)

// TODO(oidc): tests (not only for oidc, but login in general)

type LoginHandler struct {
	config       *conf.Config
	userSrvc     services.IUserService
	mailSrvc     services.IMailService
	keyValueSrvc services.IKeyValueService
	webAuthnSrvc services.IWebAuthnService
}

func NewLoginHandler(userService services.IUserService, mailService services.IMailService, keyValueService services.IKeyValueService, webAuthnService services.IWebAuthnService) *LoginHandler {
	return &LoginHandler{
		config:       conf.Get(),
		userSrvc:     userService,
		mailSrvc:     mailService,
		keyValueSrvc: keyValueService,
		webAuthnSrvc: webAuthnService,
	}
}

func (h *LoginHandler) RegisterRoutes(router chi.Router) {
	router.Get("/login", h.GetIndex)

	loginLimit, loginWindow := h.config.Security.GetLoginMaxRate()
	router.
		With(httprate.LimitBy(loginLimit, loginWindow, func(r *http.Request) (string, error) {
			return httprate.CanonicalizeIP(middleware.GetClientIP(r.Context())), nil
		})).
		Post("/login", h.PostLogin)

	router.Get("/signup", h.GetSignup)

	signupLimit, signupWindow := h.config.Security.GetSignupMaxRate()
	router.
		With(httprate.LimitBy(signupLimit, signupWindow, func(r *http.Request) (string, error) {
			return httprate.CanonicalizeIP(middleware.GetClientIP(r.Context())), nil
		})).
		Post("/signup", h.PostSignup)

	router.Get("/set-password", h.GetSetPassword)
	router.Post("/set-password", h.PostSetPassword)

	router.Get("/reset-password", h.GetResetPassword)

	resetLimit, resetWindow := h.config.Security.GetPasswordResetMaxRate()
	router.
		With(httprate.LimitBy(resetLimit, resetWindow, func(r *http.Request) (string, error) {
			return httprate.CanonicalizeIP(middleware.GetClientIP(r.Context())), nil
		})).
		Post("/reset-password", h.PostResetPassword)
	router.Get("/oidc/{provider}/login", h.GetOidcLogin)
	router.Get("/oidc/{provider}/callback", h.GetOidcCallback)

	if !h.config.Security.DisableWebAuthn {
		router.Get("/webauthn/options", h.GetWebAuthnOptions)
		router.Post("/webauthn/login", h.PostLoginWebAuthn)
	}

	authMiddleware := middlewares.NewWebAuthenticateMiddleware(h.userSrvc).
		WithRedirectTarget(defaultErrorRedirectTarget()).
		WithRedirectErrorMessage("unauthorized").
		WithOptionalFor("/logout")

	logoutRouter := chi.NewRouter()
	logoutRouter.Use(authMiddleware.Handler)
	logoutRouter.Post("/", h.PostLogout)
	router.Mount("/logout", logoutRouter)
}

func (h *LoginHandler) GetIndex(w http.ResponseWriter, r *http.Request) {
	if h.config.IsDev() {
		loadTemplates()
	}

	if cookie, err := r.Cookie(models.AuthCookieKey); err == nil && cookie.Value != "" {
		http.Redirect(w, r, fmt.Sprintf("%s/summary", h.config.Server.BasePath), http.StatusFound)
		return
	}

	if !routeutils.HasErrorMessages(r) && h.config.Security.DisableLocalAuth && len(h.config.Security.OidcProviders) == 1 {
		http.Redirect(w, r, fmt.Sprintf("%s/oidc/%s/login", h.config.Server.BasePath, strings.ToLower(h.config.Security.OidcProviders[0].Name)), http.StatusFound)
		return
	}

	if h.config.Security.DisableLocalAuth && len(h.config.Security.OidcProviders) == 0 {
		routeutils.SetError(r, w, "No authentication method is enabled or configured on this server.")
	}

	templates[conf.LoginTemplate].Execute(w, h.buildViewModel(r, w, false))
}

func (h *LoginHandler) PostLogin(w http.ResponseWriter, r *http.Request) {
	if h.config.IsDev() {
		loadTemplates()
	}

	if cookie, err := r.Cookie(models.AuthCookieKey); err == nil && cookie.Value != "" {
		http.Redirect(w, r, fmt.Sprintf("%s/summary", h.config.Server.BasePath), http.StatusFound)
		return
	}

	if h.config.Security.DisableLocalAuth {
		w.WriteHeader(http.StatusForbidden)
		templates[conf.LoginTemplate].Execute(w, h.buildViewModel(r, w, h.config.Security.SignupCaptcha).WithError("local authentication is disabled on this server"))
		return
	}

	var login models.Login
	if err := r.ParseForm(); err != nil {
		w.WriteHeader(http.StatusBadRequest)
		templates[conf.LoginTemplate].Execute(w, h.buildViewModel(r, w, false).WithError("missing parameters"))
		return
	}
	if err := loginDecoder.Decode(&login, r.PostForm); err != nil || login.Username == "" || login.Password == "" {
		w.WriteHeader(http.StatusBadRequest)
		templates[conf.LoginTemplate].Execute(w, h.buildViewModel(r, w, false).WithError("missing parameters"))
		return
	}

	user, err := h.userSrvc.GetUserById(login.Username)
	if err != nil {
		// try to get by email if given username is an email address (checked inside service)
		if user, err = h.userSrvc.GetUserByEmail(login.Username); err != nil {
			w.WriteHeader(http.StatusNotFound)
			templates[conf.LoginTemplate].Execute(w, h.buildViewModel(r, w, false).WithError("resource not found"))
			return
		}
	}

	if !utils.ComparePassword(user.Password, login.Password, h.config.Security.PasswordSalt) {
		w.WriteHeader(http.StatusUnauthorized)
		templates[conf.LoginTemplate].Execute(w, h.buildViewModel(r, w, false).WithError("invalid credentials"))
		return
	}

	h.finishUserLogin(user, r, w, true)
	http.Redirect(w, r, fmt.Sprintf("%s/summary", h.config.Server.BasePath), http.StatusFound)
}

func (h *LoginHandler) PostLogout(w http.ResponseWriter, r *http.Request) {
	if h.config.IsDev() {
		loadTemplates()
	}

	if user := middlewares.GetPrincipal(r); user != nil {
		h.userSrvc.FlushUserCache(user.ID)
	}
	routeutils.ClearSession(r, w)                                                // clear all session data
	http.SetCookie(w, h.config.GetClearCookie(models.AuthCookieKey))             // clear auth token
	http.SetCookie(w, h.config.GetClearCookie(models.OidcIdTokenCookieKey))      // clear oidc id token
	http.SetCookie(w, h.config.GetClearCookie(models.OidcRefreshTokenCookieKey)) // clear oidc refresh token
	http.SetCookie(w, h.config.GetClearCookie(models.OidcProviderCookieKey))     // clear oidc provider cookie
	http.Redirect(w, r, fmt.Sprintf("%s/", h.config.Server.BasePath), http.StatusFound)
}

func (h *LoginHandler) GetSignup(w http.ResponseWriter, r *http.Request) {
	if h.config.IsDev() {
		loadTemplates()
	}

	if cookie, err := r.Cookie(models.AuthCookieKey); err == nil && cookie.Value != "" {
		http.Redirect(w, r, fmt.Sprintf("%s/summary", h.config.Server.BasePath), http.StatusFound)
		return
	}

	templates[conf.SignupTemplate].Execute(w, h.buildViewModel(r, w, h.config.Security.SignupCaptcha))
}

func (h *LoginHandler) PostSignup(w http.ResponseWriter, r *http.Request) {
	if h.config.IsDev() {
		loadTemplates()
	}

	var signup models.Signup
	if err := r.ParseForm(); err != nil {
		w.WriteHeader(http.StatusBadRequest)
		templates[conf.SignupTemplate].Execute(w, h.buildViewModel(r, w, h.config.Security.SignupCaptcha).WithError("missing parameters"))
		return
	}
	if err := signupDecoder.Decode(&signup, r.PostForm); err != nil {
		w.WriteHeader(http.StatusBadRequest)
		templates[conf.SignupTemplate].Execute(w, h.buildViewModel(r, w, h.config.Security.SignupCaptcha).WithError("missing parameters"))
		return
	}

	if !h.config.IsDev() && !h.config.Security.AllowSignup && (!h.config.Security.InviteCodes || signup.InviteCode == "") {
		w.WriteHeader(http.StatusForbidden)
		templates[conf.SignupTemplate].Execute(w, h.buildViewModel(r, w, h.config.Security.SignupCaptcha).WithError("registration is disabled on this server"))
		return
	}

	if h.config.Security.DisableLocalAuth {
		w.WriteHeader(http.StatusForbidden)
		templates[conf.LoginTemplate].Execute(w, h.buildViewModel(r, w, h.config.Security.SignupCaptcha).WithError("local authentication is disabled on this server. Registration is not available"))
		return
	}

	if cookie, err := r.Cookie(models.AuthCookieKey); err == nil && cookie.Value != "" {
		http.Redirect(w, r, fmt.Sprintf("%s/summary", h.config.Server.BasePath), http.StatusFound)
		return
	}

	var invitedBy string
	var invitedDate time.Time
	var inviteCodeKey = fmt.Sprintf("%s_%s", conf.KeyInviteCode, signup.InviteCode)

	if signup.InviteCode != "" {
		if kv, _ := h.keyValueSrvc.GetString(inviteCodeKey); kv != nil && kv.Value != "" {
			if parts := strings.Split(kv.Value, ","); len(parts) == 2 {
				invitedBy = parts[0]
				invitedDate, _ = time.Parse(time.RFC3339, parts[1])
			}

			if err := h.keyValueSrvc.DeleteString(inviteCodeKey); err != nil {
				conf.Log().Error("failed to revoke invite code", "inviteCodeKey", inviteCodeKey, "error", err)
			}
		}
	}

	if signup.InviteCode != "" && time.Since(invitedDate) > 24*time.Hour {
		w.WriteHeader(http.StatusForbidden)
		templates[conf.SignupTemplate].Execute(w, h.buildViewModel(r, w, h.config.Security.SignupCaptcha).WithError("invite code invalid or expired"))
		return
	}

	signup.InvitedBy = invitedBy

	if !signup.IsValid() {
		w.WriteHeader(http.StatusBadRequest)
		errMsg := "invalid parameters"
		if !models.ValidateUsername(signup.Username) {
			errMsg = "User name is invalid"
		}
		templates[conf.SignupTemplate].Execute(w, h.buildViewModel(r, w, h.config.Security.SignupCaptcha).WithError(errMsg))
		return
	}

	numUsers, _ := h.userSrvc.Count()

	_, created, err := h.userSrvc.CreateOrGet(&signup, numUsers == 0)
	if err != nil {
		w.WriteHeader(http.StatusInternalServerError)
		conf.Log().Request(r).Error("failed to create new user", "error", err)
		templates[conf.SignupTemplate].Execute(w, h.buildViewModel(r, w, h.config.Security.SignupCaptcha).WithError("failed to create new user (username or e-mail already existing?)"))
		return
	}
	if !created {
		w.WriteHeader(http.StatusConflict)
		templates[conf.SignupTemplate].Execute(w, h.buildViewModel(r, w, h.config.Security.SignupCaptcha).WithError("user already existing"))
		return
	}

	routeutils.SetSuccess(r, w, "account created successfully")
	http.Redirect(w, r, h.config.Server.BasePath, http.StatusFound)
}

func (h *LoginHandler) GetResetPassword(w http.ResponseWriter, r *http.Request) {
	if h.config.IsDev() {
		loadTemplates()
	}
	templates[conf.ResetPasswordTemplate].Execute(w, h.buildViewModel(r, w, false))
}

func (h *LoginHandler) GetSetPassword(w http.ResponseWriter, r *http.Request) {
	if h.config.IsDev() {
		loadTemplates()
	}

	values, _ := url.ParseQuery(r.URL.RawQuery)
	token := values.Get("token")
	if token == "" {
		w.WriteHeader(http.StatusUnauthorized)
		templates[conf.SetPasswordTemplate].Execute(w, h.buildViewModel(r, w, false).WithError("invalid or missing token"))
		return
	}

	vm := &view.SetPasswordViewModel{
		LoginViewModel: *h.buildViewModel(r, w, false),
		Token:          token,
	}

	templates[conf.SetPasswordTemplate].Execute(w, vm)
}

func (h *LoginHandler) PostSetPassword(w http.ResponseWriter, r *http.Request) {
	if h.config.IsDev() {
		loadTemplates()
	}

	var setRequest models.SetPasswordRequest
	if err := r.ParseForm(); err != nil {
		w.WriteHeader(http.StatusBadRequest)
		templates[conf.SetPasswordTemplate].Execute(w, h.buildViewModel(r, w, false).WithError("missing parameters"))
		return
	}
	if err := signupDecoder.Decode(&setRequest, r.PostForm); err != nil {
		w.WriteHeader(http.StatusBadRequest)
		templates[conf.SetPasswordTemplate].Execute(w, h.buildViewModel(r, w, false).WithError("missing parameters"))
		return
	}

	user, err := h.userSrvc.GetUserByResetToken(setRequest.Token)
	if err != nil {
		w.WriteHeader(http.StatusUnauthorized)
		templates[conf.SetPasswordTemplate].Execute(w, h.buildViewModel(r, w, false).WithError("invalid token"))
		return
	}

	if !setRequest.IsValid() {
		w.WriteHeader(http.StatusBadRequest)
		templates[conf.SetPasswordTemplate].Execute(w, h.buildViewModel(r, w, false).WithError("invalid parameters"))
		return
	}

	user.Password = setRequest.Password
	user.ResetToken = ""
	if hash, err := utils.HashPassword(user.Password, h.config.Security.PasswordSalt); err != nil {
		w.WriteHeader(http.StatusInternalServerError)
		conf.Log().Request(r).Error("failed to set new password", "error", err)
		templates[conf.SetPasswordTemplate].Execute(w, h.buildViewModel(r, w, false).WithError("failed to set new password"))
		return
	} else {
		user.Password = hash
	}

	if _, err := h.userSrvc.Update(user); err != nil {
		w.WriteHeader(http.StatusInternalServerError)
		conf.Log().Request(r).Error("failed to save new password", "error", err)
		templates[conf.SetPasswordTemplate].Execute(w, h.buildViewModel(r, w, false).WithError("failed to save new password"))
		return
	}

	routeutils.SetSuccess(r, w, "password updated successfully")
	http.Redirect(w, r, fmt.Sprintf("%s/login", h.config.Server.BasePath), http.StatusFound)
}

func (h *LoginHandler) PostResetPassword(w http.ResponseWriter, r *http.Request) {
	if h.config.IsDev() {
		loadTemplates()
	}

	if !h.config.Mail.Enabled {
		w.WriteHeader(http.StatusNotImplemented)
		templates[conf.ResetPasswordTemplate].Execute(w, h.buildViewModel(r, w, false).WithError("mailing is disabled on this server"))
		return
	}

	var resetRequest models.ResetPasswordRequest
	if err := r.ParseForm(); err != nil {
		w.WriteHeader(http.StatusBadRequest)
		templates[conf.ResetPasswordTemplate].Execute(w, h.buildViewModel(r, w, false).WithError("missing parameters"))
		return
	}
	if err := resetPasswordDecoder.Decode(&resetRequest, r.PostForm); err != nil {
		w.WriteHeader(http.StatusBadRequest)
		templates[conf.ResetPasswordTemplate].Execute(w, h.buildViewModel(r, w, false).WithError("missing parameters"))
		return
	}

	if user, err := h.userSrvc.GetUserByEmail(resetRequest.Email); user != nil && err == nil {
		if user.AuthType != "local" {
			conf.Log().Request(r).Warn("non-local user tried to reset password", "user", user.ID)
			w.WriteHeader(http.StatusInternalServerError)
			templates[conf.ResetPasswordTemplate].Execute(w, h.buildViewModel(r, w, false).WithError("failed to proceed with password reset"))
			return
		}

		if u, err := h.userSrvc.GenerateResetToken(user); err != nil {
			w.WriteHeader(http.StatusInternalServerError)
			conf.Log().Request(r).Error("failed to generate password reset token", "error", err)
			templates[conf.ResetPasswordTemplate].Execute(w, h.buildViewModel(r, w, false).WithError("failed to generate password reset token"))
			return
		} else {
			go func(user *models.User, r *http.Request) {
				link := fmt.Sprintf("%s/set-password?token=%s", h.config.Server.GetPublicUrl(), user.ResetToken)
				if err := h.mailSrvc.SendPasswordReset(user, link); err != nil {
					conf.Log().Request(r).Error("failed to send password reset mail", "userID", user.ID, "error", err)
				} else {
					slog.Info("sent password reset mail", "userID", user.ID)
				}
			}(u, r)
		}
	} else {
		conf.Log().Request(r).Warn("password reset requested for unregistered address", "email", resetRequest.Email)
	}

	routeutils.SetSuccess(r, w, "an e-mail was sent to you in case your e-mail address was registered")
	http.Redirect(w, r, h.config.Server.BasePath, http.StatusFound)
}

func (h *LoginHandler) GetOidcLogin(w http.ResponseWriter, r *http.Request) {
	provider := h.getOidcProvider(w, r)
	if provider == nil {
		return // redirect done in previous method
	}
	state := routeutils.SetNewOidcState(r, w) // encoding state into session is fine, because session cookie is encrypted

	var authCodeOpts []oauth2.AuthCodeOption
	if provider.UsePKCE {
		verifier := oauth2.GenerateVerifier()
		routeutils.SetOidcVerifier(verifier, r, w)
		authCodeOpts = append(authCodeOpts, oauth2.S256ChallengeOption(verifier))
	}

	http.Redirect(w, r, provider.OAuth2.AuthCodeURL(state, authCodeOpts...), http.StatusFound)
}

func (h *LoginHandler) GetOidcCallback(w http.ResponseWriter, r *http.Request) {
	provider := h.getOidcProvider(w, r)
	if provider == nil {
		return // redirect done in previous method
	}

	code := r.URL.Query().Get("code")
	state := r.URL.Query().Get("state")

	// validate oauth state param
	savedState := routeutils.GetOidcState(r)
	if state == "" || savedState != state {
		errMsg := "suspicious operation, got invalid state in oidc callback"
		conf.Log().Request(r).Error(errMsg, "saved_state", savedState, "state", state, "provider", provider.Name)
		routeutils.SetError(r, w, errMsg)
		http.Redirect(w, r, fmt.Sprintf("%s/login", h.config.Server.BasePath), http.StatusFound)
		return
	}
	verifier := routeutils.GetOidcVerifier(r)
	if provider.UsePKCE && verifier == "" {
		conf.Log().Request(r).Warn("pkce enabled for oidc provider, but no code verifier found in session", "provider", provider.Name)
	}
	routeutils.ClearOidcState(r, w)

	// exchange auth code for access token and id token
	var exchangeOpts []oauth2.AuthCodeOption
	if provider.UsePKCE && verifier != "" {
		exchangeOpts = append(exchangeOpts, oauth2.VerifierOption(verifier))
	}
	authToken, err := provider.OAuth2.Exchange(conf.GetOidcContext(r.Context()), code, exchangeOpts...)
	if err != nil {
		errMsg := "failed to exchange authorization code for access token"
		conf.Log().Request(r).Error(errMsg, "provider", provider.Name)
		routeutils.SetError(r, w, errMsg)
		http.Redirect(w, r, fmt.Sprintf("%s/login", h.config.Server.BasePath), http.StatusFound)
		return
	}

	// extract id token
	rawIdToken, ok := authToken.Extra("id_token").(string)
	if !ok {
		errMsg := "failed to extract id_token"
		conf.Log().Request(r).Error(errMsg, "provider", provider.Name)
		routeutils.SetError(r, w, errMsg)
		http.Redirect(w, r, fmt.Sprintf("%s/login", h.config.Server.BasePath), http.StatusFound)
		return
	}

	// verify id token
	idTokenPayload, err := routeutils.DecodeOidcIdToken(rawIdToken, provider, conf.GetOidcContext(r.Context()))
	if err != nil || idTokenPayload == nil {
		errMsg := "failed to verify and decode id_token"
		conf.Log().Request(r).Error(errMsg, "provider", provider.Name, "id_token", rawIdToken) // save to log, because does not grant any access
		routeutils.SetError(r, w, errMsg)
		http.Redirect(w, r, fmt.Sprintf("%s/login", h.config.Server.BasePath), http.StatusFound)
		return
	}

	user, err := h.userSrvc.GetUserByOidc(provider.Name, idTokenPayload.Subject)
	if err != nil {
		// create new user account
		if !h.config.IsDev() && !h.config.Security.OidcAllowSignup {
			routeutils.SetError(r, w, "registration is disabled on this server")
			http.Redirect(w, r, fmt.Sprintf("%s/login", h.config.Server.BasePath), http.StatusFound)
			return
		}

		signup := models.SignupFromOidcIdToken(idTokenPayload)
		if !signup.IsValid() {
			routeutils.SetError(r, w, "invalid parameters (invalid username?)")
			http.Redirect(w, r, fmt.Sprintf("%s/login", h.config.Server.BasePath), http.StatusFound)
			return
		}

		if newUsername := h.coalesceExistingUser(signup.Username); newUsername != signup.Username {
			slog.Warn("username from id token already exist, using suffixed one instead", "username", newUsername)
			signup.Username = newUsername
		}

		slog.Info("creating new user from successful oidc authentication",
			"provider", signup.OidcProvider,
			"username", signup.Username,
			"email", signup.Email,
			"sub", signup.OidcSubject,
		)

		newUser, created, err := h.userSrvc.CreateOrGet(signup, false)
		if err != nil || !created {
			conf.Log().Request(r).Error("failed to create new user", "error", err, "provider", signup.OidcProvider, "username", signup.Username, "email", signup.Email)
			routeutils.SetError(r, w, "failed to create new user (username or e-mail already existing?)")
			http.Redirect(w, r, fmt.Sprintf("%s/login", h.config.Server.BasePath), http.StatusFound)
			return
		}
		user = newUser
	}

	http.SetCookie(w, h.config.CreateCookie(models.OidcIdTokenCookieKey, rawIdToken))
	if authToken.RefreshToken != "" {
		http.SetCookie(w, h.config.CreateCookie(models.OidcRefreshTokenCookieKey, authToken.RefreshToken))
	}
	http.SetCookie(w, h.config.CreateCookie(models.OidcProviderCookieKey, provider.Name))

	h.finishUserLogin(user, r, w, false)
	http.Redirect(w, r, fmt.Sprintf("%s/summary", h.config.Server.BasePath), http.StatusFound)
}

func (h *LoginHandler) GetWebAuthnOptions(w http.ResponseWriter, r *http.Request) {
	if h.config.Security.DisableWebAuthn {
		w.WriteHeader(http.StatusForbidden)
		templates[conf.LoginTemplate].Execute(w, h.buildViewModel(r, w, false).WithError("webauthn is disabled on this server"))
		return
	}

	options, sessionData, err := conf.WebAuthn.BeginDiscoverableLogin()
	if err != nil {
		conf.Log().Request(r).Error("failed to begin webauthn login", "error", err)
		routeutils.RespondJSONError(w, http.StatusInternalServerError, "failed to begin login")
		return
	}
	if routeutils.SetWebAuthnSession(sessionData, r, w) != nil {
		routeutils.RespondJSONError(w, http.StatusInternalServerError, "failed to set session")
		return
	}
	routeutils.RespondJSON(w, http.StatusOK, options)
}

func (h *LoginHandler) PostLoginWebAuthn(w http.ResponseWriter, r *http.Request) {
	if h.config.IsDev() {
		loadTemplates()
	}

	if h.config.Security.DisableWebAuthn {
		w.WriteHeader(http.StatusForbidden)
		templates[conf.LoginTemplate].Execute(w, h.buildViewModel(r, w, false).WithError("webauthn authentication is disabled on this server"))
		return
	}

	assertionJson := r.FormValue("assertion_json")
	if assertionJson == "" {
		w.WriteHeader(http.StatusBadRequest)
		templates[conf.LoginTemplate].Execute(w, h.buildViewModel(r, w, false).WithError("missing assertion"))
		return
	}

	sessionData, err := routeutils.GetWebAuthnSession(r)
	if err != nil {
		w.WriteHeader(http.StatusBadRequest)
		templates[conf.LoginTemplate].Execute(w, h.buildViewModel(r, w, false).WithError("session expired"))
		return
	}

	par, err := protocol.ParseCredentialRequestResponseBytes([]byte(assertionJson))
	if err != nil {
		w.WriteHeader(http.StatusBadRequest)
		templates[conf.LoginTemplate].Execute(w, h.buildViewModel(r, w, false).WithError("invalid assertion format"))
		return
	}
	userHandler := func(rawID, userHandle []byte) (webauthn.User, error) {
		userHandleStr := string(userHandle)
		user, err := h.userSrvc.GetUserByWebAuthnID(userHandleStr)
		if err != nil || user == nil {
			return nil, fmt.Errorf("no user found for webauthn id: %s", userHandleStr)
		}

		if err := h.webAuthnSrvc.LoadCredentialIntoUser(user); err != nil {
			return nil, fmt.Errorf("failed to load credential for webauthn id %s: %w", userHandleStr, err)
		}

		return user, nil
	}
	userInterface, credential, err := conf.WebAuthn.ValidatePasskeyLogin(userHandler, *sessionData, par)
	if err != nil {
		w.WriteHeader(http.StatusUnauthorized)
		conf.Log().Request(r).Error("webauthn login validation failed", "error", err)
		templates[conf.LoginTemplate].Execute(w, h.buildViewModel(r, w, false).WithError("authentication failed"))
		return
	}

	user := userInterface.(*models.User)

	if credential.Authenticator.CloneWarning {
		// TODO: may block login?
		// log clone warning, but allow login
		conf.Log().Request(r).Warn("possible cloned authenticator detected during webauthn login", "userID", user.ID, "credentialID", credential.ID)
	}

	if user.AuthType != "local" {
		w.WriteHeader(http.StatusUnauthorized)
		templates[conf.LoginTemplate].Execute(w, h.buildViewModel(r, w, false).WithError("non-local user cannot be authenticated with webauthn"))
		return
	}

	err = h.webAuthnSrvc.UpdateCredential(credential)
	if err != nil {
		w.WriteHeader(http.StatusInternalServerError)
		conf.Log().Request(r).Error("failed to update webauthn credential after login", "userID", user.ID, "error", err)
		templates[conf.LoginTemplate].Execute(w, h.buildViewModel(r, w, false).WithError("internal server error"))
		return
	}

	h.finishUserLogin(user, r, w, true)
	http.Redirect(w, r, fmt.Sprintf("%s/summary", h.config.Server.BasePath), http.StatusFound)
}

func (h *LoginHandler) buildViewModel(r *http.Request, w http.ResponseWriter, withCaptcha bool) *view.LoginViewModel {
	numUsers, _ := h.userSrvc.Count()

	vm := &view.LoginViewModel{
		SharedViewModel:  view.NewSharedViewModel(h.config, nil),
		TotalUsers:       int(numUsers),
		AllowSignup:      h.config.IsDev() || h.config.Security.AllowSignup,
		InviteCode:       r.URL.Query().Get("invite"),
		DisableLocalAuth: h.config.Security.DisableLocalAuth,
		DisableWebAuthn:  h.config.Security.DisableWebAuthn,
		OidcProviders: slice.Map(h.config.Security.ListOidcProviders(), func(i int, providerName string) view.LoginViewModelOidcProvider {
			provider, _ := conf.GetOidcProvider(providerName) // no error, because only using registered provider names
			return view.LoginViewModelOidcProvider{
				Name:        provider.Name,
				DisplayName: provider.DisplayName,
			}
		}),
	}

	if withCaptcha {
		vm.CaptchaId = captcha.New()
	}

	return routeutils.WithSessionMessages(vm, r, w)
}

func (h *LoginHandler) getOidcProvider(w http.ResponseWriter, r *http.Request) *conf.OidcProvider {
	providerName := chi.URLParam(r, "provider")
	provider, err := conf.GetOidcProvider(providerName)
	if err != nil {
		routeutils.SetError(r, w, fmt.Sprintf("oidc provider \"%s\" not registered", providerName))
		http.Redirect(w, r, fmt.Sprintf("%s/login", h.config.Server.BasePath), http.StatusFound)
		return nil
	}
	return provider
}

func (h *LoginHandler) finishUserLogin(user *models.User, r *http.Request, w http.ResponseWriter, setAuthCookie bool) {
	if setAuthCookie {
		cookie, err := routeutils.CreateAuthCookie(user.ID, user.Password)
		if err != nil {
			w.WriteHeader(http.StatusInternalServerError)
			conf.Log().Request(r).Error("failed to encode secure cookie", "error", err)
			templates[conf.LoginTemplate].Execute(w, h.buildViewModel(r, w, false).WithError("internal server error"))
			return
		}
		http.SetCookie(w, cookie)
	}

	user.LastLoggedInAt = models.CustomTime(time.Now())
	h.userSrvc.Update(user)
}

func (h *LoginHandler) coalesceExistingUser(username string) string {
	if u, _ := h.userSrvc.GetUserById(username); u != nil {
		return fmt.Sprintf("%s-%s", username, strings.ToLower(random.RandString(6)))
	}
	return username
}
