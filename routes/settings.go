package routes

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
	"uuid"

	"github.com/duke-git/lancet/v2/condition"
	datastructure "github.com/duke-git/lancet/v2/datastructure/set"
	"github.com/go-chi/chi/v5"
	"github.com/go-webauthn/webauthn/protocol"
	"github.com/go-webauthn/webauthn/webauthn"
	"github.com/gorilla/schema"
	"github.com/leandro-lugaresi/hub"
	v1 "github.com/muety/wakapi/models/compat/wakatime/v1"
	"golang.org/x/oauth2"

	conf "github.com/muety/wakapi/config"
	"github.com/muety/wakapi/helpers"
	"github.com/muety/wakapi/middlewares"
	"github.com/muety/wakapi/models"
	"github.com/muety/wakapi/models/types"
	"github.com/muety/wakapi/models/view"
	routeutils "github.com/muety/wakapi/routes/utils"
	"github.com/muety/wakapi/services"
	"github.com/muety/wakapi/services/imports"
	"github.com/muety/wakapi/utils"
)

const criticalError = "a critical error has occurred, sorry"

type SettingsHandler struct {
	config                *conf.Config
	userSrvc              services.IUserService
	summarySrvc           services.ISummaryService
	heartbeatSrvc         services.IHeartbeatService
	durationSrvc          services.IDurationService
	aliasSrvc             services.IAliasService
	aggregationSrvc       services.IAggregationService
	languageMappingSrvc   services.ILanguageMappingService
	projectLabelSrvc      services.IProjectLabelService
	keyValueSrvc          services.IKeyValueService
	mailSrvc              services.IMailService
	apiKeySrvc            services.IApiKeyService
	WebAuthnSrvc          services.IWebAuthnService
	httpClient            *http.Client
	aggregationLocks      map[string]bool
	aggregationLocksMutex sync.RWMutex
}

type action func(w http.ResponseWriter, r *http.Request) actionResult

type actionResult struct {
	code    int
	success string
	error   string
	values  *map[string]interface{}
}

const valueInviteCode = "invite_code"

var credentialsDecoder = schema.NewDecoder()

func NewSettingsHandler(
	userService services.IUserService,
	heartbeatService services.IHeartbeatService,
	durationService services.IDurationService,
	summaryService services.ISummaryService,
	aliasService services.IAliasService,
	aggregationService services.IAggregationService,
	languageMappingService services.ILanguageMappingService,
	projectLabelService services.IProjectLabelService,
	keyValueService services.IKeyValueService,
	mailService services.IMailService,
	apiKeyService services.IApiKeyService,
	webAuthnService services.IWebAuthnService,
) *SettingsHandler {
	return &SettingsHandler{
		config:              conf.Get(),
		summarySrvc:         summaryService,
		aliasSrvc:           aliasService,
		aggregationSrvc:     aggregationService,
		languageMappingSrvc: languageMappingService,
		projectLabelSrvc:    projectLabelService,
		userSrvc:            userService,
		heartbeatSrvc:       heartbeatService,
		durationSrvc:        durationService,
		keyValueSrvc:        keyValueService,
		mailSrvc:            mailService,
		apiKeySrvc:          apiKeyService,
		WebAuthnSrvc:        webAuthnService,
		httpClient: &http.Client{
			Timeout: 10 * time.Second,
			CheckRedirect: func(req *http.Request, via []*http.Request) error {
				return http.ErrUseLastResponse // forbid following redirects
			},
		},
		aggregationLocks: make(map[string]bool),
	}
}

func (h *SettingsHandler) RegisterRoutes(router chi.Router) {
	r := chi.NewRouter()
	r.Use(
		middlewares.NewWebAuthenticateMiddleware(h.userSrvc).
			WithRedirectTarget(defaultErrorRedirectTarget()).
			WithRedirectErrorMessage("unauthorized").Handler,
	)
	r.Get("/", h.GetIndex)
	r.Get("/webauthn/options", h.GetWebAuthnOptions)
	r.Get("/oauth/wakatime/callback", h.GetWakatimeOauthCallback)
	r.Post("/", h.PostIndex)

	router.Mount("/settings", r)
}

func (h *SettingsHandler) GetIndex(w http.ResponseWriter, r *http.Request) {
	if h.config.IsDev() {
		loadTemplates()
	}
	err := templates[conf.SettingsTemplate].Execute(w, h.buildViewModel(r, w, nil))
	if err != nil {
		panic(err)
	}
}

func (h *SettingsHandler) PostIndex(w http.ResponseWriter, r *http.Request) {
	if h.config.IsDev() {
		loadTemplates()
	}

	if err := r.ParseForm(); err != nil {
		w.WriteHeader(http.StatusBadRequest)
		err = templates[conf.SettingsTemplate].Execute(w, h.buildViewModel(r, w, nil).WithError("missing form values"))
		if err != nil {
			panic(err)
		}
		return
	}

	action := r.PostForm.Get("action")
	r.PostForm.Del("action")

	actionFunc := h.dispatchAction(action)
	if actionFunc == nil {
		slog.Warn("failed to dispatch action", "action", action)
		w.WriteHeader(http.StatusBadRequest)
		templates[conf.SettingsTemplate].Execute(w, h.buildViewModel(r, w, nil).WithError("unknown action requests"))
		return
	}

	result := actionFunc(w, r)

	// action responded itself
	if result.code == -1 {
		return
	}

	if result.error != "" {
		w.WriteHeader(result.code)
		templates[conf.SettingsTemplate].Execute(w, h.buildViewModel(r, w, result.values).WithError(result.error))
		return
	}
	if result.success != "" {
		w.WriteHeader(result.code)
		templates[conf.SettingsTemplate].Execute(w, h.buildViewModel(r, w, result.values).WithSuccess(result.success))
		return
	}
	templates[conf.SettingsTemplate].Execute(w, h.buildViewModel(r, w, result.values))
}

func (h *SettingsHandler) GetWebAuthnOptions(w http.ResponseWriter, r *http.Request) {
	if h.config.IsDev() {
		loadTemplates()
	}
	if h.config.Security.DisableWebAuthn {
		routeutils.RespondJSONError(w, http.StatusForbidden, "webauthn is disabled on this server")
		return
	}
	user := middlewares.GetPrincipal(r)
	if user.AuthType != "local" {
		routeutils.RespondJSONError(w, http.StatusBadRequest, "webauthn is only available for local users")
		return
	}

	if err := h.WebAuthnSrvc.LoadCredentialIntoUser(user); err != nil {
		conf.Log().Request(r).Error("error while loading webauthn credentials", "error", err)
		routeutils.RespondJSONError(w, http.StatusInternalServerError, "error while loading webauthn credentials")
		return
	}

	webAuthnOptions, session, err := conf.WebAuthn.BeginRegistration(user, webauthn.WithAuthenticatorSelection(protocol.AuthenticatorSelection{
		RequireResidentKey: protocol.ResidentKeyRequired(), // for usernameless login
	}))
	if err != nil {
		conf.Log().Request(r).Error("error while getting webauthn registration options", "error", err)
		routeutils.RespondJSONError(w, http.StatusInternalServerError, "error while getting webauthn registration options")
		return
	}

	if err = routeutils.SetWebAuthnSession(session, r, w); err != nil {
		conf.Log().Request(r).Error("error while setting webauthn session", "error", err)
		routeutils.RespondJSONError(w, http.StatusInternalServerError, "error while getting webauthn registration options")
		return
	}
	routeutils.RespondJSON(w, http.StatusOK, webAuthnOptions)
}

func (h *SettingsHandler) GetWakatimeOauthCallback(w http.ResponseWriter, r *http.Request) {
	oauthConfig := h.getWakatimeOauthConfig()
	if oauthConfig == nil {
		routeutils.SetError(r, w, "WakaTime OAuth is not configured on this server")
		http.Redirect(w, r, h.config.Server.BasePath+"/settings", http.StatusFound)
		return
	}

	user := middlewares.GetPrincipal(r)

	// check whether authorization failed on wakatime's end (e.g. user denied access)
	if errParam := r.URL.Query().Get("error"); errParam != "" {
		conf.Log().Request(r).Warn("wakatime oauth callback returned error", "error", errParam)
		routeutils.SetError(r, w, "connection to WakaTime failed or was denied")
		http.Redirect(w, r, h.config.Server.BasePath+"/settings", http.StatusFound)
		return
	}

	// validate oauth state param
	savedState := routeutils.GetWakatimeOauthState(r)
	state := r.URL.Query().Get("state")
	if state == "" || savedState != state {
		errMsg := "suspicious operation, got invalid state in wakatime oauth callback"
		conf.Log().Request(r).Error(errMsg, "saved_state", savedState, "state", state)
		routeutils.SetError(r, w, errMsg)
		http.Redirect(w, r, h.config.Server.BasePath+"/settings", http.StatusFound)
		return
	}
	routeutils.ClearWakatimeOauthState(r, w)

	// only either the oauth-based (official WakaTime) or API key-based (custom instance) connection may be active
	if user.WakatimeApiKey != "" {
		routeutils.SetError(r, w, "cannot connect to WakaTime via OAuth while being connected to another instance via API key - please disconnect first")
		http.Redirect(w, r, h.config.Server.BasePath+"/settings", http.StatusFound)
		return
	}

	code := r.URL.Query().Get("code")
	if code == "" {
		routeutils.SetError(r, w, "no authorization code provided by WakaTime")
		http.Redirect(w, r, h.config.Server.BasePath+"/settings", http.StatusFound)
		return
	}

	// exchange authorization code for access and refresh tokens
	// note: refresh token is currently never used, see my comment in user model for details
	token, err := oauthConfig.Exchange(r.Context(), code) // opaque strings, no jwts
	if err != nil {
		conf.Log().Request(r).Error("failed to exchange wakatime oauth authorization code for access token", "error", err)
		routeutils.SetError(r, w, "failed to exchange authorization code for access token")
		http.Redirect(w, r, h.config.Server.BasePath+"/settings", http.StatusFound)
		return
	}

	if _, err := h.userSrvc.SetWakatimeOAuthCredentials(user, token.AccessToken, token.RefreshToken); err != nil {
		conf.Log().Request(r).Error("failed to save wakatime oauth credentials", "userID", user.ID, "error", err)
		routeutils.SetError(r, w, conf.ErrInternalServerError)
		http.Redirect(w, r, h.config.Server.BasePath+"/settings", http.StatusFound)
		return
	}

	slog.Info("connected user to wakatime via oauth 2", "userID", user.ID)
	routeutils.SetSuccess(r, w, "Successfully connected your WakaTime account")
	http.Redirect(w, r, h.config.Server.BasePath+"/settings", http.StatusFound)
}

func (h *SettingsHandler) dispatchAction(action string) action {
	switch action {
	case "change_password":
		return h.actionChangePassword
	case "change_userid":
		return h.actionChangeUserId
	case "update_user":
		return h.actionUpdateUser
	case "reset_apikey":
		return h.actionResetApiKey
	case "delete_alias":
		return h.actionDeleteAlias
	case "add_alias":
		return h.actionAddAlias
	case "add_label":
		return h.actionAddLabel
	case "delete_label":
		return h.actionDeleteLabel
	case "delete_mapping":
		return h.actionDeleteLanguageMapping
	case "add_mapping":
		return h.actionAddLanguageMapping
	case "update_sharing":
		return h.actionUpdateSharing
	case "update_leaderboard":
		return h.actionUpdateLeaderboard
	case "toggle_wakatime":
		return h.actionSetWakatimeApiKey
	case "connect_wakatime":
		return h.actionConnectWakatime
	case "disconnect_wakatime":
		return h.actionDisconnectWakatime
	case "check_wakatime":
		return h.actionCheckWakatime
	case "import_wakatime":
		return h.actionImportWakatime
	case "regenerate_summaries":
		return h.actionRegenerateSummaries
	case "clear_data":
		return h.actionClearData
	case "delete_account":
		return h.actionDeleteUser
	case "generate_invite":
		return h.actionGenerateInvite
	case "update_unknown_projects":
		return h.actionUpdateExcludeUnknownProjects
	case "update_heartbeats_timeout":
		return h.actionUpdateHeartbeatsTimeout
	case "update_readme_stats_base_url":
		return h.actionUpdateReadmeStatsBaseUrl
	case "add_api_key":
		return h.actionAddApiKey
	case "delete_api_key":
		return h.actionDeleteApiKey
	case "webauthn_add":
		return h.actionWebAuthnAdd
	case "webauthn_delete":
		return h.actionWebAuthnDelete
	}
	return nil
}

func (h *SettingsHandler) actionUpdateUser(w http.ResponseWriter, r *http.Request) actionResult {
	if h.config.IsDev() {
		loadTemplates()
	}

	user := middlewares.GetPrincipal(r)

	var payload models.UserDataUpdate
	if err := r.ParseForm(); err != nil {
		return actionResult{http.StatusBadRequest, "", "missing parameters", nil}
	}
	if err := credentialsDecoder.Decode(&payload, r.PostForm); err != nil {
		return actionResult{http.StatusBadRequest, "", "missing parameters", nil}
	}

	if !payload.IsValid() {
		return actionResult{http.StatusBadRequest, "", "invalid parameters - perhaps invalid e-mail address?", nil}
	}

	if payload.Email == "" && user.HasActiveSubscription() {
		return actionResult{http.StatusBadRequest, "", "cannot unset email while subscription is active", nil}
	}

	oldLoc := condition.Ternary(user.Location == "", "Local", user.Location)
	newLoc := condition.Ternary(payload.Location == "", "Local", payload.Location)
	tzChanged := oldLoc != newLoc

	user.Email = payload.Email
	user.Location = payload.Location
	user.StartOfWeek = payload.StartOfWeek
	user.ReportsWeekly = payload.ReportsWeekly
	user.PublicLeaderboard = payload.PublicLeaderboard

	if _, err := h.userSrvc.Update(user); err != nil {
		if strings.Contains(err.Error(), "email address already in use") {
			return actionResult{http.StatusBadRequest, "", "got invalid user data (email already taken?)", nil}
		}
		return actionResult{http.StatusInternalServerError, "", conf.ErrInternalServerError, nil}
	}

	if tzChanged { // existing summaries are aligned to the old time zone's day boundaries, so they need to be regenerated
		if !h.tryLockAggregation(user.ID) {
			return actionResult{http.StatusOK, "user updated successfully, please regenerate your summaries manually", "", nil}
		}

		go func(user *models.User, r *http.Request) {
			defer h.toggleAggregationLock(user.ID, false)
			if err := h.regenerateSummaries(user); err != nil {
				conf.Log().Request(r).Error("failed to regenerate summaries after time zone change", "userID", user.ID, "error", err)
			}
		}(user, r)

		return actionResult{http.StatusAccepted, "user updated successfully, your summaries are being regenerated to match your new time zone - this may take up to a couple of minutes", "", nil}
	}

	return actionResult{http.StatusOK, "user updated successfully", "", nil}
}

func (h *SettingsHandler) actionChangePassword(w http.ResponseWriter, r *http.Request) actionResult {
	if h.config.IsDev() {
		loadTemplates()
	}

	user := middlewares.GetPrincipal(r)

	if user.AuthType != "local" {
		return actionResult{http.StatusBadRequest, "", "cannot reset password for non-local user", nil}
	}

	var credentials models.CredentialsReset
	if err := r.ParseForm(); err != nil {
		return actionResult{http.StatusBadRequest, "", "missing parameters", nil}
	}
	if err := credentialsDecoder.Decode(&credentials, r.PostForm); err != nil {
		return actionResult{http.StatusBadRequest, "", "missing parameters", nil}
	}

	if !utils.ComparePassword(user.Password, credentials.PasswordOld, h.config.Security.PasswordSalt) {
		return actionResult{http.StatusUnauthorized, "", "invalid credentials", nil}
	}

	if !credentials.IsValid() {
		return actionResult{http.StatusBadRequest, "", "invalid parameters", nil}
	}

	user.Password = credentials.PasswordNew
	if hash, err := utils.HashPassword(user.Password, h.config.Security.PasswordSalt); err != nil {
		return actionResult{http.StatusInternalServerError, "", conf.ErrInternalServerError, nil}
	} else {
		user.Password = hash
	}

	if _, err := h.userSrvc.Update(user); err != nil {
		return actionResult{http.StatusInternalServerError, "", conf.ErrInternalServerError, nil}
	}

	return actionResult{http.StatusOK, "password was updated successfully", "", nil}
}

func (h *SettingsHandler) actionChangeUserId(w http.ResponseWriter, r *http.Request) actionResult {
	if h.config.IsDev() {
		loadTemplates()
	}

	user := middlewares.GetPrincipal(r)

	newUserId := strings.TrimSpace(r.PostFormValue("new_userid"))
	if !models.ValidateUsername(newUserId) || newUserId == user.ID {
		return actionResult{http.StatusBadRequest, "", "invalid username", nil}
	}
	if existing, _ := h.userSrvc.GetUserById(newUserId); existing != nil {
		return actionResult{http.StatusConflict, "", "already taken", nil}
	}

	if _, err := h.userSrvc.ChangeUserId(user, newUserId); err != nil {
		return actionResult{http.StatusInternalServerError, "", conf.ErrInternalServerError, nil}
	}

	oidcProviders := h.config.Security.ListOidcProviders()
	if slices.Contains(oidcProviders, user.AuthType) {
		// OIDC Users will remain authenticated, just return ok
		return actionResult{http.StatusOK, fmt.Sprintf("Successfully changed your username to %s", newUserId), "", nil}
	}

	routeutils.SetSuccess(r, w, fmt.Sprintf("Successfully changed your username to %s, please log back in.", newUserId))
	http.SetCookie(w, h.config.GetClearCookie(models.AuthCookieKey))
	http.Redirect(w, r, h.config.Server.BasePath, http.StatusFound)
	return actionResult{-1, "", "", nil}
}

func (h *SettingsHandler) actionResetApiKey(w http.ResponseWriter, r *http.Request) actionResult {
	if h.config.IsDev() {
		loadTemplates()
	}

	user := middlewares.GetPrincipal(r)
	if _, err := h.userSrvc.ResetApiKey(user); err != nil {
		return actionResult{http.StatusInternalServerError, "", conf.ErrInternalServerError, nil}
	}

	msg := fmt.Sprintf("your new api key is: %s", user.ApiKey)
	return actionResult{http.StatusOK, msg, "", nil}
}

func (h *SettingsHandler) actionUpdateLeaderboard(w http.ResponseWriter, r *http.Request) actionResult {
	if h.config.IsDev() {
		loadTemplates()
	}

	var err error
	user := middlewares.GetPrincipal(r)
	defer h.userSrvc.FlushCache()

	user.PublicLeaderboard, err = strconv.ParseBool(r.PostFormValue("enable_leaderboard"))

	if err != nil {
		return actionResult{http.StatusBadRequest, "", "invalid input", nil}
	}
	if _, err := h.userSrvc.Update(user); err != nil {
		return actionResult{http.StatusInternalServerError, "", "internal sever error", nil}
	}
	return actionResult{http.StatusOK, "settings updated", "", nil}
}

func (h *SettingsHandler) actionUpdateExcludeUnknownProjects(w http.ResponseWriter, r *http.Request) actionResult {
	if h.config.IsDev() {
		loadTemplates()
	}

	var err error
	user := middlewares.GetPrincipal(r)
	defer h.userSrvc.FlushCache()

	user.ExcludeUnknownProjects, err = strconv.ParseBool(r.PostFormValue("exclude_unknown_projects"))

	if err != nil {
		return actionResult{http.StatusBadRequest, "", "invalid input", nil}
	}
	if _, err := h.userSrvc.Update(user); err != nil {
		return actionResult{http.StatusInternalServerError, "", "internal sever error", nil}
	}

	if !h.tryLockAggregation(user.ID) {
		return actionResult{http.StatusConflict, "", "summary regeneration already in progress, please wait", nil}
	}

	go func(user *models.User, r *http.Request) {
		defer h.toggleAggregationLock(user.ID, false)
		if err := h.regenerateSummaries(user); err != nil {
			conf.Log().Request(r).Error("failed to regenerate summaries for user", "userID", user.ID, "error", err)
		}
	}(user, r)

	return actionResult{http.StatusOK, "regenerating summaries, this might take a while", "", nil}
}

func (h *SettingsHandler) actionUpdateHeartbeatsTimeout(w http.ResponseWriter, r *http.Request) actionResult {
	if h.config.IsDev() {
		loadTemplates()
	}

	var err error
	user := middlewares.GetPrincipal(r)
	defer h.userSrvc.FlushCache()

	val, err := strconv.ParseInt(r.PostFormValue("heartbeats_timeout"), 0, 0)
	dur := time.Duration(val) * time.Minute
	if err != nil || dur < models.MinHeartbeatsTimeout || dur > models.MaxHeartbeatsTimeout {
		return actionResult{http.StatusBadRequest, "", "invalid input", nil}
	}
	user.HeartbeatsTimeoutSec = int(dur.Seconds())

	if _, err := h.userSrvc.Update(user); err != nil {
		return actionResult{http.StatusInternalServerError, "", "internal sever error", nil}
	}

	return actionResult{http.StatusOK, "Done. To apply this change to already existing data, please regenerate your summaries.", "", nil}
}

func (h *SettingsHandler) actionUpdateReadmeStatsBaseUrl(w http.ResponseWriter, r *http.Request) actionResult {
	if h.config.IsDev() {
		loadTemplates()
	}

	user := middlewares.GetPrincipal(r)
	defer h.userSrvc.FlushUserCache(user.ID)

	user.ReadmeStatsBaseUrl = r.PostFormValue("readme_stats_base_url")

	if _, err := h.userSrvc.Update(user); err != nil {
		return actionResult{http.StatusInternalServerError, "", "internal sever error", nil}
	}

	return actionResult{http.StatusOK, "settings updated", "", nil}
}

func (h *SettingsHandler) actionUpdateSharing(w http.ResponseWriter, r *http.Request) actionResult {
	if h.config.IsDev() {
		loadTemplates()
	}

	var err error
	user := middlewares.GetPrincipal(r)

	defer h.userSrvc.FlushUserCache(user.ID)

	user.ShareProjects, err = strconv.ParseBool(r.PostFormValue("share_projects"))
	user.ShareLanguages, err = strconv.ParseBool(r.PostFormValue("share_languages"))
	user.ShareEditors, err = strconv.ParseBool(r.PostFormValue("share_editors"))
	user.ShareOSs, err = strconv.ParseBool(r.PostFormValue("share_oss"))
	user.ShareMachines, err = strconv.ParseBool(r.PostFormValue("share_machines"))
	user.ShareLabels, err = strconv.ParseBool(r.PostFormValue("share_labels"))
	user.ShareActivityChart, err = strconv.ParseBool(r.PostFormValue("share_activity_chart"))
	user.ShareDataMaxDays, err = strconv.Atoi(r.PostFormValue("max_days"))

	if err != nil {
		return actionResult{http.StatusBadRequest, "", "invalid input", nil}
	}

	if _, err := h.userSrvc.Update(user); err != nil {
		return actionResult{http.StatusInternalServerError, "", "internal sever error", nil}
	}

	return actionResult{http.StatusOK, "settings updated", "", nil}
}

func (h *SettingsHandler) actionDeleteAlias(w http.ResponseWriter, r *http.Request) actionResult {
	if h.config.IsDev() {
		loadTemplates()
	}

	user := middlewares.GetPrincipal(r)
	aliasKey := r.PostFormValue("key")
	aliasType, err := strconv.Atoi(r.PostFormValue("type"))
	if err != nil {
		aliasType = 99 // nothing will be found later on
	}

	if aliases, err := h.aliasSrvc.GetByUserAndKeyAndType(user.ID, aliasKey, uint8(aliasType)); err != nil {
		return actionResult{http.StatusNotFound, "", "aliases not found", nil}
	} else if err := h.aliasSrvc.DeleteMulti(aliases); err != nil {
		return actionResult{http.StatusInternalServerError, "", "could not delete aliases", nil}
	}

	return actionResult{http.StatusOK, "aliases deleted successfully", "", nil}
}

func (h *SettingsHandler) actionAddAlias(w http.ResponseWriter, r *http.Request) actionResult {
	if h.config.IsDev() {
		loadTemplates()
	}
	user := middlewares.GetPrincipal(r)
	aliasKey := r.PostFormValue("key")
	aliasValue := r.PostFormValue("value")
	aliasType, err := strconv.Atoi(r.PostFormValue("type"))
	if err != nil {
		aliasType = 99 // Alias.IsValid() will return false later on
	}

	alias := &models.Alias{
		UserID: user.ID,
		Key:    aliasKey,
		Value:  aliasValue,
		Type:   uint8(aliasType),
	}

	if _, err := h.aliasSrvc.Create(alias); err != nil {
		// TODO: distinguish between bad request, conflict and server error
		return actionResult{http.StatusBadRequest, "", "invalid input", nil}
	}

	return actionResult{http.StatusOK, "alias added successfully", "", nil}
}

func (h *SettingsHandler) actionAddLabel(w http.ResponseWriter, r *http.Request) actionResult {
	if h.config.IsDev() {
		loadTemplates()
	}
	user := middlewares.GetPrincipal(r)

	var labels []*models.ProjectLabel

	for _, key := range r.Form["key"] {
		label := &models.ProjectLabel{
			UserID:     user.ID,
			ProjectKey: key,
			Label:      r.PostFormValue("value"),
		}
		labels = append(labels, label)
	}

	for _, label := range labels {
		msg := "invalid input for project: " + label.ProjectKey
		if !label.IsValid() {
			return actionResult{http.StatusBadRequest, "", msg, nil}
		}
		if _, err := h.projectLabelSrvc.Create(label); err != nil {
			// TODO: distinguish between bad request, conflict and server error
			return actionResult{http.StatusBadRequest, "", msg, nil}
		}
	}
	return actionResult{http.StatusOK, "label added to project successfully", "", nil}
}

func (h *SettingsHandler) actionDeleteLabel(w http.ResponseWriter, r *http.Request) actionResult {
	if h.config.IsDev() {
		loadTemplates()
	}

	user := middlewares.GetPrincipal(r)
	labelKey := r.PostFormValue("key")     // label key
	labelValue := r.PostFormValue("value") // project key

	labels, err := h.projectLabelSrvc.GetByUser(user.ID)
	if err != nil {
		return actionResult{http.StatusInternalServerError, "", "could not delete label", nil}
	}

	for _, l := range labels {
		if l.Label == labelKey && l.ProjectKey == labelValue {
			if err := h.projectLabelSrvc.Delete(l); err != nil {
				return actionResult{http.StatusInternalServerError, "", "could not delete label", nil}
			}
			return actionResult{http.StatusOK, "label deleted successfully", "", nil}
		}
	}
	return actionResult{http.StatusNotFound, "", "label not found", nil}
}

func (h *SettingsHandler) actionDeleteLanguageMapping(w http.ResponseWriter, r *http.Request) actionResult {
	if h.config.IsDev() {
		loadTemplates()
	}

	user := middlewares.GetPrincipal(r)
	id, err := strconv.Atoi(r.PostFormValue("mapping_id"))
	if err != nil {
		return actionResult{http.StatusInternalServerError, "", "could not delete mapping", nil}
	}

	mapping, err := h.languageMappingSrvc.GetById(uint(id))
	if err != nil || mapping == nil {
		return actionResult{http.StatusNotFound, "", "mapping not found", nil}
	} else if mapping.UserID != user.ID {
		return actionResult{http.StatusForbidden, "", "not allowed to delete mapping", nil}
	}

	if err := h.languageMappingSrvc.Delete(mapping); err != nil {
		return actionResult{http.StatusInternalServerError, "", "could not delete mapping", nil}
	}

	return actionResult{http.StatusOK, "mapping deleted successfully", "", nil}
}

func (h *SettingsHandler) actionAddLanguageMapping(w http.ResponseWriter, r *http.Request) actionResult {
	if h.config.IsDev() {
		loadTemplates()
	}
	user := middlewares.GetPrincipal(r)
	extension := r.PostFormValue("extension")
	language := r.PostFormValue("language")

	if extension[0] == '.' {
		extension = extension[1:]
	}

	mapping := &models.LanguageMapping{
		UserID:    user.ID,
		Extension: extension,
		Language:  language,
	}

	if _, err := h.languageMappingSrvc.Create(mapping); err != nil {
		return actionResult{http.StatusConflict, "", "mapping already exists", nil}
	}

	return actionResult{http.StatusOK, "mapping added successfully", "", nil}
}

func (h *SettingsHandler) actionSetWakatimeApiKey(w http.ResponseWriter, r *http.Request) actionResult {
	if h.config.IsDev() {
		loadTemplates()
	}

	user := middlewares.GetPrincipal(r)
	apiKey := r.PostFormValue("api_key")
	apiUrl := r.PostFormValue("api_url")
	if apiUrl == conf.WakatimeApiUrl || apiKey == "" {
		apiUrl = ""
	}

	// only either the oauth-based (official WakaTime) or API key-based (custom instance) connection may be active
	if apiKey != "" && user.WakatimeAccessToken != "" {
		return actionResult{http.StatusConflict, "", "cannot connect via API key while being connected to WakaTime via OAuth - please disconnect first", nil}
	}

	// Healthcheck, if a new API key is set, i.e. the feature is activated
	if (user.WakatimeApiKey == "" && apiKey != "") && (!h.validateWakatimeUrl(apiUrl) || !h.validateWakatimeKey(apiKey, apiUrl)) {
		return actionResult{http.StatusBadRequest, "", "failed to connect to WakaTime, API key or endpoint URL invalid?", nil}
	}

	if _, err := h.userSrvc.SetWakatimeApiCredentials(user, apiKey, apiUrl); err != nil {
		return actionResult{http.StatusInternalServerError, "", conf.ErrInternalServerError, nil}
	}

	return actionResult{http.StatusOK, "Wakatime API Key updated successfully", "", nil}
}

func (h *SettingsHandler) actionConnectWakatime(w http.ResponseWriter, r *http.Request) actionResult {
	if h.config.IsDev() {
		loadTemplates()
	}

	oauthConfig := h.getWakatimeOauthConfig()
	if oauthConfig == nil {
		return actionResult{http.StatusForbidden, "", "WakaTime OAuth is not configured on this server", nil}
	}

	// only either the oauth-based (official WakaTime) or API key-based (custom instance) connection may be active
	if user := middlewares.GetPrincipal(r); user.WakatimeApiKey != "" {
		return actionResult{http.StatusConflict, "", "cannot connect to WakaTime via OAuth while being connected to another instance via API key - please disconnect first", nil}
	}

	state := routeutils.SetNewWakatimeOauthState(r, w)
	http.Redirect(w, r, oauthConfig.AuthCodeURL(state), http.StatusFound)
	return actionResult{-1, "", "", nil} // action responded itself
}

func (h *SettingsHandler) actionDisconnectWakatime(w http.ResponseWriter, r *http.Request) actionResult {
	if h.config.IsDev() {
		loadTemplates()
	}

	oauthConfig := h.getWakatimeOauthConfig()
	if oauthConfig == nil {
		return actionResult{http.StatusForbidden, "", "WakaTime OAuth is not configured on this server", nil}
	}

	user := middlewares.GetPrincipal(r)
	if user.WakatimeAccessToken == "" {
		return actionResult{http.StatusBadRequest, "", "not connected to WakaTime via OAuth", nil}
	}

	// revoke the token pair at WakaTime's end before clearing it locally, so failing revocation can simply be retried and doesn't leave behind an orphaned, still-active token
	if err := h.revokeWakatimeToken(user.WakatimeAccessToken); err != nil {
		conf.Log().Request(r).Error("failed to revoke wakatime oauth token", "userID", user.ID, "error", err)
		return actionResult{http.StatusInternalServerError, "", "failed to revoke WakaTime token - please try again later", nil}
	}

	if _, err := h.userSrvc.SetWakatimeOAuthCredentials(user, "", ""); err != nil {
		conf.Log().Request(r).Error("failed to clear wakatime oauth credentials", "userID", user.ID, "error", err)
		return actionResult{http.StatusInternalServerError, "", conf.ErrInternalServerError, nil}
	}

	slog.Info("disconnected user from wakatime via oauth 2", "userID", user.ID)
	return actionResult{http.StatusOK, "Successfully disconnected your WakaTime account", "", nil}
}

func (h *SettingsHandler) actionCheckWakatime(w http.ResponseWriter, r *http.Request) actionResult {
	if h.config.IsDev() {
		loadTemplates()
	}

	user := middlewares.GetPrincipal(r)
	if user.WakatimeAccessToken == "" {
		return actionResult{http.StatusBadRequest, "", "not connected to WakaTime via OAuth", nil}
	}

	request, err := http.NewRequest(
		http.MethodGet,
		conf.WakatimeApiUrl+conf.WakatimeApiUserUrl,
		nil,
	)
	if err != nil {
		conf.Log().Request(r).Error("failed to create wakatime user request", "userID", user.ID, "error", err)
		return actionResult{http.StatusInternalServerError, "", "WakaTime connection failed due to unknown error", nil}
	}
	request.Header.Set("Authorization", fmt.Sprintf("Bearer %s", user.WakatimeAccessToken))

	res, err := h.httpClient.Do(request)
	if err != nil {
		conf.Log().Request(r).Error("failed to check wakatime connection", "userID", user.ID, "error", err)
		return actionResult{http.StatusInternalServerError, "", "WakaTime connection failed due to unknown error", nil}
	}
	defer res.Body.Close()

	if res.StatusCode == http.StatusUnauthorized || res.StatusCode == http.StatusForbidden {
		// the token seems to be outdated, so clear it to let the user reconnect via the regular connect flow
		if _, err := h.userSrvc.SetWakatimeOAuthCredentials(user, "", ""); err != nil {
			conf.Log().Request(r).Error("failed to clear wakatime oauth credentials", "userID", user.ID, "error", err)
			return actionResult{http.StatusInternalServerError, "", conf.ErrInternalServerError, nil}
		}
		slog.Info("cleared outdated wakatime oauth credentials", "userID", user.ID)
		return actionResult{res.StatusCode, "", "WakaTime connection failed, perhaps token was outdated. Please reconnect.", nil}
	}

	if res.StatusCode < 200 || res.StatusCode >= 300 {
		conf.Log().Request(r).Error("wakatime connection check failed with unexpected status", "userID", user.ID, "status", res.StatusCode)
		return actionResult{res.StatusCode, "", "WakaTime connection failed due to unknown error", nil}
	}

	// https://wakatime.com/developers#users
	var wakatimeUser v1.UserViewModel
	if err := json.NewDecoder(res.Body).Decode(&wakatimeUser); err != nil {
		conf.Log().Request(r).Error("failed to parse wakatime user response", "userID", user.ID, "error", err)
		return actionResult{http.StatusInternalServerError, "", "WakaTime connection failed due to unknown error", nil}
	}

	email := condition.Ternary(wakatimeUser.Data.Email != "", wakatimeUser.Data.Email, user.ID)
	return actionResult{http.StatusOK, fmt.Sprintf("Connection successful, authenticated against WakaTime as %s.", email), "", nil}
}

func (h *SettingsHandler) revokeWakatimeToken(token string) error {
	form := url.Values{
		"client_id":     {h.config.App.WakatimeClientId},
		"client_secret": {h.config.App.WakatimeClientSecret},
		"token":         {token}, // revoking either the access or the refresh token invalidates both
	}

	request, err := http.NewRequest(
		http.MethodPost,
		conf.WakatimeOAuthRevokeUrl,
		strings.NewReader(form.Encode()),
	)
	if err != nil {
		return err
	}
	request.Header.Set("Content-Type", "application/x-www-form-urlencoded")

	res, err := h.httpClient.Do(request)
	if err != nil {
		return err
	}
	defer res.Body.Close()

	// wakatime says it will respond with 200 even if the token is already revoked or expired, making this idempotent
	if res.StatusCode >= 200 && res.StatusCode < 300 {
		return nil
	}
	// but even if they return 403 or 401, still keep going and clear local connection state, because otherwise users would be stuck with invalid token forever
	if res.StatusCode == http.StatusBadRequest || res.StatusCode == http.StatusUnauthorized || res.StatusCode == http.StatusForbidden {
		conf.Log().Warn("wakatime rejected token revocation, considering token revoked", "status", res.StatusCode)
		return nil
	}

	return fmt.Errorf("wakatime token revocation failed with status %d", res.StatusCode) // any other non-2xx status is treated as a temporary failure, so user can retry revoking later
}

func (h *SettingsHandler) actionImportWakatime(w http.ResponseWriter, r *http.Request) actionResult {
	if h.config.IsDev() {
		loadTemplates()
	}

	if !h.config.App.ImportEnabled {
		return actionResult{http.StatusForbidden, "", "imports are disabled on this server", nil}
	}

	user := middlewares.GetPrincipal(r)
	if user.WakaTimeAuthHeader() == "" {
		return actionResult{http.StatusForbidden, "", "not connected to wakatime", nil}
	}

	useLegacyImporter, _ := strconv.ParseBool(r.PostFormValue("use_legacy_importer"))
	kvKeyLastImport := models.UserScopedKey(user.ID, conf.KeyLastImport)
	kvKeyLastImportSuccess := models.UserScopedKey(user.ID, conf.KeyLastImportSuccess)

	importer := imports.NewWakatimeImporter(user.WakaTimeAuthHeader(), useLegacyImporter)
	if err := importer.Validate(user); err != nil {
		return actionResult{http.StatusForbidden, "", fmt.Sprintf("Failed to import – %v", err), nil}
	}

	if !h.config.IsDev() {
		lastImport, _ := time.Parse(time.RFC822, h.keyValueSrvc.MustGetString(kvKeyLastImport).Value)
		if time.Now().Sub(lastImport) < time.Duration(h.config.App.ImportBackoffMin)*time.Minute {
			return actionResult{
				http.StatusTooManyRequests,
				"",
				fmt.Sprintf("Too many data imports - you are only allowed to request an import every %d minutes.", h.config.App.ImportBackoffMin),
				nil,
			}
		}

		lastImportSuccess, _ := time.Parse(time.RFC822, h.keyValueSrvc.MustGetString(kvKeyLastImportSuccess).Value)
		if time.Now().Sub(lastImportSuccess) < time.Duration(h.config.App.ImportMaxRate)*time.Hour {
			return actionResult{
				http.StatusTooManyRequests,
				"",
				fmt.Sprintf("Too many data imports - last import ran less than %d hours ago, please wait.", h.config.App.ImportMaxRate),
				nil,
			}
		}
	}

	go func(user *models.User, importer *imports.WakatimeImporter, r *http.Request) {
		start := time.Now()

		countBefore, _ := h.heartbeatSrvc.CountByUser(user)

		// import errors can occur either synchronously (e.g. auth failure right upon start) or asynchronously via a stream (e.g. decoding downloaded json dump)
		handleImportError := func(err error) {
			conf.Log().Error("wakatime import for user failed", "userID", user.ID, "error", err)

			// if import failed due to authorization errors, reset the user's wakatime connection (clear token) and notify them, so that they can reconnect
			if errors.Is(err, imports.ErrWakatimeAuth) {
				conf.EventBus().Publish(hub.Message{
					Name:   conf.EventWakatimeFailure,
					Fields: map[string]interface{}{conf.FieldUser: user, conf.FieldPayload: 1},
				})
			}
		}

		var (
			stream      *imports.ImportStream
			importError error
		)
		if latest, err := h.heartbeatSrvc.GetLatestByOriginAndUser(imports.OriginWakatime, user); latest == nil || err != nil {
			stream, importError = importer.ImportAll(user)
		} else {
			// if an import has happened before, only import heartbeats newer than the latest of the last import
			stream, importError = importer.Import(user, latest.Time.T(), time.Now())
		}
		if importError != nil {
			handleImportError(importError)
			return
		}

		var (
			count                    int
			minImported, maxImported time.Time
		)
		batch := make([]*models.Heartbeat, 0, h.config.App.ImportBatchSize)

		insert := func(batch []*models.Heartbeat) {
			if err := h.heartbeatSrvc.InsertBatch(batch); err != nil {
				slog.Warn("failed to insert imported heartbeat, already existing?", "error", err)
			}
		}

		for hb := range stream.Heartbeats {
			count++
			t := hb.Time.T()
			if minImported.IsZero() || t.Before(minImported) {
				minImported = t
			}
			if maxImported.IsZero() || t.After(maxImported) {
				maxImported = t
			}
			batch = append(batch, hb)

			if len(batch) == h.config.App.ImportBatchSize {
				insert(batch)
				batch = make([]*models.Heartbeat, 0, h.config.App.ImportBatchSize)
			}
		}
		if len(batch) > 0 {
			insert(batch)
		}

		if err := <-stream.Errors; err != nil {
			importError = err
			handleImportError(err)
		}

		countAfter, _ := h.heartbeatSrvc.CountByUser(user)
		slog.Info("downloaded heartbeats for user", "count", count, "userID", user.ID, "importedCount", countAfter-countBefore)

		// the import may have failed entirely (then nothing was imported) or only after some heartbeats were already imported
		partialSuccess := importError != nil && !minImported.IsZero()
		// finalize if the import fully succeeded, or if it partially succeeded before failing
		if importError == nil || partialSuccess {
			h.finalizeImport(user, r, minImported, maxImported)

			if !user.HasData {
				user.HasData = true
				if _, err := h.userSrvc.Update(user); err != nil {
					conf.Log().Request(r).Error("failed to set 'has_data' flag for user", "userID", user.ID, "error", err)
				}
			}
		}

		if importError != nil {
			return
		}

		h.keyValueSrvc.PutString(&models.KeyStringValue{
			Key:   kvKeyLastImportSuccess,
			Value: time.Now().Format(time.RFC822),
		})

		if user.Email != "" {
			if err := h.mailSrvc.SendImportNotification(user, time.Now().Sub(start), int(countAfter-countBefore)); err != nil {
				conf.Log().Request(r).Error("failed to send import notification mail", "userID", user.ID, "error", err)
			} else {
				slog.Info("sent import notification mail", "userID", user.ID)
			}
		}
	}(user, importer, r)

	h.keyValueSrvc.PutString(&models.KeyStringValue{
		Key:   kvKeyLastImport,
		Value: time.Now().Format(time.RFC822),
	})

	return actionResult{http.StatusAccepted, "Import started. This will take several minutes. Please check back later.", "", nil}
}

func (h *SettingsHandler) actionRegenerateSummaries(w http.ResponseWriter, r *http.Request) actionResult {
	if h.config.IsDev() {
		loadTemplates()
	}

	user := middlewares.GetPrincipal(r)

	if !h.tryLockAggregation(user.ID) {
		return actionResult{http.StatusConflict, "", "summary regeneration already in progress, please wait", nil}
	}

	go func(user *models.User, r *http.Request) {
		defer h.toggleAggregationLock(user.ID, false)
		if err := h.regenerateSummaries(user); err != nil {
			conf.Log().Request(r).Error("failed to regenerate summaries for user", "userID", user.ID, "error", err)
		}
	}(user, r)

	return actionResult{http.StatusAccepted, "summaries are being regenerated - this may take a up to a couple of minutes, please come back later", "", nil}
}

func (h *SettingsHandler) actionClearData(w http.ResponseWriter, r *http.Request) actionResult {
	if h.config.IsDev() {
		loadTemplates()
	}

	user := middlewares.GetPrincipal(r)
	slog.Info("user requested to delete all data", "userID", user.ID)

	if !h.tryLockAggregation(user.ID) { // simply misuse the aggregation locking for data deletion as well
		return actionResult{http.StatusConflict, "", "data deletion for this user is already in progress, try again later", nil}
	}

	go func(user *models.User, r *http.Request) {
		slog.Info("deleting summaries for user", "userID", user.ID)
		defer h.toggleAggregationLock(user.ID, false)
		if err := h.summarySrvc.DeleteByUser(user.ID); err != nil {
			conf.Log().Request(r).Error("failed to clear summaries", "error", err)
		}

		slog.Info("deleting durations for user", "userID", user.ID)
		if err := h.durationSrvc.DeleteByUser(user); err != nil {
			conf.Log().Request(r).Error("failed to clear durations", "error", err)
		}

		slog.Info("deleting heartbeats for user", "userID", user.ID)
		if err := h.heartbeatSrvc.DeleteByUser(user); err != nil {
			conf.Log().Request(r).Error("failed to clear heartbeats", "error", err)
		}
	}(user, r)

	return actionResult{http.StatusAccepted, "deletion in progress, this may take a couple of seconds", "", nil}
}

func (h *SettingsHandler) actionDeleteUser(w http.ResponseWriter, r *http.Request) actionResult {
	if h.config.IsDev() {
		loadTemplates()
	}

	user := middlewares.GetPrincipal(r)
	go func(user *models.User, r *http.Request) {
		slog.Info("deleting user shortly", "userID", user.ID)
		//time.Sleep(5 * time.Minute)
		if err := h.userSrvc.Delete(user); err != nil {
			conf.Log().Request(r).Error("failed to delete user", "userID", user.ID, "error", err)
		} else {
			slog.Info("successfully deleted user", "userID", user.ID)
		}
	}(user, r)

	routeutils.SetSuccess(r, w, "Your account will be deleted in a few minutes. Sorry to see you go.")
	http.SetCookie(w, h.config.GetClearCookie(models.AuthCookieKey))
	http.Redirect(w, r, h.config.Server.BasePath, http.StatusFound)
	return actionResult{-1, "", "", nil}
}

func (h *SettingsHandler) actionGenerateInvite(w http.ResponseWriter, r *http.Request) actionResult {
	if h.config.IsDev() {
		loadTemplates()
	}

	user := middlewares.GetPrincipal(r)
	inviteCode := uuid.NewV4().String()[0:8]

	if err := h.keyValueSrvc.PutString(&models.KeyStringValue{
		Key:   fmt.Sprintf("%s_%s", conf.KeyInviteCode, inviteCode),
		Value: fmt.Sprintf("%s,%s", user.ID, time.Now().Format(time.RFC3339)),
	}); err != nil {
		return actionResult{http.StatusInternalServerError, "", "failed to generate invite code", nil}
	}

	return actionResult{
		http.StatusOK,
		"Successfully generated new invite code (see below)",
		"",
		&map[string]interface{}{
			valueInviteCode: inviteCode,
		},
	}
}

func (h *SettingsHandler) getWakatimeOauthConfig() *oauth2.Config {
	if h.config.App.WakatimeClientId == "" || h.config.App.WakatimeClientSecret == "" {
		return nil
	}

	return &oauth2.Config{
		ClientID:     h.config.App.WakatimeClientId,
		ClientSecret: h.config.App.WakatimeClientSecret,
		Scopes:       conf.WakatimeOAuthScopes,
		Endpoint: oauth2.Endpoint{
			AuthURL:   conf.WakatimeOAuthAuthUrl,
			TokenURL:  conf.WakatimeOAuthTokenUrl,
			AuthStyle: oauth2.AuthStyleInParams, // wakatime expects client credentials in the POST body, see https://wakatime.com/developers#authentication
		},
		RedirectURL: h.config.Server.GetPublicUrl() + h.config.Server.BasePath + "/settings/oauth/wakatime/callback",
	}
}

func (h *SettingsHandler) validateWakatimeUrl(baseUrl string) bool {
	return routeutils.ValidateWakatimeUrl(baseUrl) == nil
}

func (h *SettingsHandler) validateWakatimeKey(apiKey string, baseUrl string) bool {
	if baseUrl == "" {
		baseUrl = conf.WakatimeApiUrl
	}

	headers := http.Header{
		"Accept": []string{"application/json"},
		"Authorization": []string{
			fmt.Sprintf("Basic %s", base64.StdEncoding.EncodeToString([]byte(apiKey))),
		},
	}

	request, err := http.NewRequest(
		http.MethodGet,
		baseUrl+conf.WakatimeApiUserUrl,
		nil,
	)
	if err != nil {
		return false
	}

	request.Header = headers

	res, err := utils.RaiseForStatus(h.httpClient.Do(request))
	if err != nil {
		return false
	}
	defer res.Body.Close()

	// as the client does not follow redirects and RaiseForStatus only raises for 4xx and 5xx, a 3xx status must be treated as an error, too
	// e.g. wakatime may respond with a 302 as a failure indicator, see https://github.com/muety/wakapi/issues/986
	if res.StatusCode >= 300 && res.StatusCode < 400 {
		return false
	}

	return true
}

func (h *SettingsHandler) regenerateSummaries(user *models.User) error {
	slog.Info("clearing summaries and durations for user", "userID", user.ID)

	if err := h.summarySrvc.DeleteByUser(user.ID); err != nil {
		conf.Log().Error("failed to clear summaries", "error", err)
		return err
	}

	if err := h.aggregationSrvc.AggregateSummaries(datastructure.New(user.ID), types.DurationsRegenerationFull); err != nil { // involves regenerating durations as well
		conf.Log().Error("failed to regenerate summaries", "error", err)
		return err
	}

	return nil
}

func (h *SettingsHandler) finalizeImport(user *models.User, r *http.Request, minImported, maxImported time.Time) {
	if !minImported.IsZero() {
		changed, err := h.heartbeatSrvc.NormalizeAIHeartbeats(user, minImported, maxImported.Add(time.Millisecond))
		if err != nil {
			conf.Log().Request(r).Error("failed to normalize imported AI heartbeats", "userID", user.ID, "error", err)
		} else if changed > 0 {
			slog.Info("normalized imported AI heartbeats", "userID", user.ID, "count", changed)
		}
	}

	if !h.tryLockAggregation(user.ID) {
		conf.Log().Request(r).Warn("summary regeneration already in progress after import", "userID", user.ID)
		return
	}
	defer h.toggleAggregationLock(user.ID, false)

	if err := h.regenerateSummaries(user); err != nil {
		conf.Log().Request(r).Error("failed to regenerate summaries for user", "userID", user.ID, "error", err)
	}
}

func (h *SettingsHandler) actionAddApiKey(w http.ResponseWriter, r *http.Request) actionResult {
	if h.config.IsDev() {
		loadTemplates()
	}

	apiKey := uuid.NewV4().String()
	user := middlewares.GetPrincipal(r)

	if _, err := h.apiKeySrvc.Create(&models.ApiKey{
		User:     user,
		UserID:   user.ID, // needed when omitting association upserts on the repo
		Label:    r.PostFormValue("api_name"),
		ApiKey:   apiKey,
		ReadOnly: r.PostFormValue("api_readonly") == "true",
	}); err != nil {
		return actionResult{http.StatusInternalServerError, "", conf.ErrInternalServerError, nil}
	}

	msg := fmt.Sprintf("you added new api key: %s", apiKey)
	return actionResult{http.StatusOK, msg, "", nil}
}

func (h *SettingsHandler) actionDeleteApiKey(w http.ResponseWriter, r *http.Request) actionResult {
	if h.config.IsDev() {
		loadTemplates()
	}

	user := middlewares.GetPrincipal(r)
	apiKeyValue := r.PostFormValue("api_key_value")

	if apiKeyValue == user.ApiKey {
		return actionResult{http.StatusBadRequest, "", "Main api key can only be regenerated, not deleted", nil}
	}

	apiKeys, err := h.apiKeySrvc.GetByUser(user.ID)
	if err != nil {
		return actionResult{http.StatusInternalServerError, "", "could not delete API key", nil}
	}

	for _, k := range apiKeys {
		if k.ApiKey == apiKeyValue {
			if err := h.apiKeySrvc.Delete(k); err != nil {
				return actionResult{http.StatusInternalServerError, "", "could not delete API key", nil}
			}
			return actionResult{http.StatusOK, "API key deleted successfully", "", nil}
		}
	}
	return actionResult{http.StatusNotFound, "", "API key not found", nil}
}

func (h *SettingsHandler) actionWebAuthnAdd(w http.ResponseWriter, r *http.Request) actionResult {
	if h.config.IsDev() {
		loadTemplates()
	}

	if h.config.Security.DisableWebAuthn {
		return actionResult{http.StatusForbidden, "", "webauthn is disabled on this server", nil}
	}

	user := middlewares.GetPrincipal(r)
	if user.AuthType != "local" {
		return actionResult{http.StatusBadRequest, "", "cannot add webauthn authenticator for non-local user", nil}
	}

	if err := h.WebAuthnSrvc.LoadCredentialIntoUser(user); err != nil {
		conf.Log().Request(r).Error("could not load webauthn credentials for user", "error", err)
		return actionResult{http.StatusInternalServerError, "", "could not load webauthn credentials for user", nil}
	}
	authenticatorName := strings.TrimSpace(r.PostFormValue("authenticator_name"))
	if authenticatorName == "" {
		return actionResult{http.StatusBadRequest, "", "authenticator name must not be empty", nil}
	}

	for _, c := range user.Credentials {
		if c.Name == authenticatorName {
			return actionResult{http.StatusBadRequest, "", "authenticator name already in use", nil}
		}
	}

	credentialJSON := r.PostFormValue("credential_json")
	sessionData, err := routeutils.GetWebAuthnSession(r)
	if err != nil {
		return actionResult{http.StatusBadRequest, "", "could not get webauthn session data", nil}
	}
	// why not use FinishRegistration here?
	// that's because the credentialJSON is not all the request data, but only part of it
	pcc, err := protocol.ParseCredentialCreationResponseBytes([]byte(credentialJSON))
	if err != nil {
		conf.Log().Request(r).Error("error while parsing webauthn register response", "error", err.Error())
		return actionResult{http.StatusBadRequest, "", "could not parse credential creation response", nil}
	}
	credential, err := conf.WebAuthn.CreateCredential(user, *sessionData, pcc)
	if err != nil {
		conf.Log().Request(r).Error("error while processing webauthn register", "error", err.Error())
		return actionResult{http.StatusBadRequest, "", "could not create webauthn credential", nil}
	}
	_, err = h.WebAuthnSrvc.CreateCredential(credential, user, authenticatorName)
	if err != nil {
		return actionResult{http.StatusInternalServerError, "", "could not store webauthn credential", nil}
	}

	return actionResult{http.StatusOK, "webauthn authenticator added successfully", "", nil}
}

func (h *SettingsHandler) actionWebAuthnDelete(w http.ResponseWriter, r *http.Request) actionResult {
	if h.config.IsDev() {
		loadTemplates()
	}

	if h.config.Security.DisableWebAuthn {
		return actionResult{http.StatusForbidden, "", "webauthn is disabled on this server", nil}
	}

	user := middlewares.GetPrincipal(r)
	if user.AuthType != "local" {
		return actionResult{http.StatusBadRequest, "", "cannot delete webauthn authenticator for non-local user", nil}
	}

	credentialName := r.PostFormValue("credential_name")
	credential, err := h.WebAuthnSrvc.GetCredentialByUserAndName(user, credentialName)
	if err != nil || credential == nil {
		return actionResult{http.StatusNotFound, "", "webauthn credential not found", nil}
	}
	if err := h.WebAuthnSrvc.DeleteCredential(credential); err != nil {
		return actionResult{http.StatusInternalServerError, "", "could not delete webauthn credential", nil}
	}
	return actionResult{http.StatusOK, "webauthn authenticator deleted successfully", "", nil}
}

func (h *SettingsHandler) buildViewModel(r *http.Request, w http.ResponseWriter, args *map[string]interface{}) *view.SettingsViewModel {
	user := middlewares.GetPrincipal(r)

	// mappings
	mappings, _ := h.languageMappingSrvc.GetByUser(user.ID)

	// aliases
	aliases, err := h.aliasSrvc.GetByUser(user.ID)
	if err != nil {
		conf.Log().Request(r).Error("error while building alias map", "error", err)
		return &view.SettingsViewModel{
			SharedLoggedInViewModel: view.SharedLoggedInViewModel{
				SharedViewModel: view.NewSharedViewModel(h.config, &view.Messages{Error: criticalError}),
				User:            user,
			},
		}
	}
	aliasMap := make(map[string][]*models.Alias)
	for _, a := range aliases {
		k := fmt.Sprintf("%s_%d", a.Key, a.Type)
		if _, ok := aliasMap[k]; !ok {
			aliasMap[k] = []*models.Alias{a}
		} else {
			aliasMap[k] = append(aliasMap[k], a)
		}
	}

	combinedAliases := make([]*view.SettingsVMCombinedAlias, 0)
	for _, l := range aliasMap {
		ca := &view.SettingsVMCombinedAlias{
			Key:    l[0].Key,
			Type:   l[0].Type,
			Values: make([]string, len(l)),
		}
		for i, a := range l {
			ca.Values[i] = a.Value
		}
		combinedAliases = append(combinedAliases, ca)
	}

	// labels
	labelMap, err := h.projectLabelSrvc.GetByUserGroupedInverted(user.ID)
	if err != nil {
		conf.Log().Request(r).Error("error while building settings project label map", "error", err)
		return &view.SettingsViewModel{
			SharedLoggedInViewModel: view.SharedLoggedInViewModel{
				SharedViewModel: view.NewSharedViewModel(h.config, &view.Messages{Error: criticalError}),
				User:            user,
			},
		}
	}

	combinedLabels := make([]*view.SettingsVMCombinedLabel, 0)
	for _, l := range labelMap {
		cl := &view.SettingsVMCombinedLabel{
			Key:    l[0].Label,
			Values: make([]string, len(l)),
		}
		for i, l1 := range l {
			cl.Values[i] = l1.ProjectKey
		}
		combinedLabels = append(combinedLabels, cl)
	}
	sort.Slice(combinedLabels, func(i, j int) bool {
		return strings.Compare(combinedLabels[i].Key, combinedLabels[j].Key) < 0
	})

	// projects
	projects, err := routeutils.GetEffectiveProjectsList(user, h.heartbeatSrvc, h.aliasSrvc)
	if err != nil {
		conf.Log().Request(r).Error("error while fetching projects", "error", err)
		return &view.SettingsViewModel{
			SharedLoggedInViewModel: view.SharedLoggedInViewModel{
				SharedViewModel: view.NewSharedViewModel(h.config, &view.Messages{Error: criticalError}),
				User:            user,
			},
		}
	}

	// subscriptions
	var subscriptionPrice string
	if h.config.Subscriptions.Enabled {
		subscriptionPrice = h.config.Subscriptions.StandardPrice
	}

	// user first data
	firstData, err := h.heartbeatSrvc.GetFirstByUser(user)
	if err != nil {
		conf.Log().Request(r).Error("error while user's heartbeats range", "user", user.ID, "error", err)
		return &view.SettingsViewModel{
			SharedLoggedInViewModel: view.SharedLoggedInViewModel{
				SharedViewModel: view.NewSharedViewModel(h.config, &view.Messages{Error: criticalError}),
				User:            user,
			},
		}
	}

	// invite link
	inviteCode := getVal[string](args, valueInviteCode, "")
	inviteLink := condition.Ternary[bool, string](inviteCode == "", "", fmt.Sprintf("%s/signup?invite=%s", h.config.Server.GetPublicUrl(), inviteCode))

	// API keys
	combinedApiKeys := []*view.SettingsApiKeys{
		{
			Name:     "Main API Key",
			Value:    user.ApiKey,
			ReadOnly: false,
		},
	}

	apiKeys, err := h.apiKeySrvc.GetByUser(user.ID)
	if err != nil {
		conf.Log().Request(r).Error("error while fetching user's api keys", "user", user.ID, "error", err)
		return &view.SettingsViewModel{
			SharedLoggedInViewModel: view.SharedLoggedInViewModel{
				SharedViewModel: view.NewSharedViewModel(h.config, &view.Messages{Error: criticalError}),
				User:            user,
			},
		}
	}
	for _, apiKey := range apiKeys {
		combinedApiKeys = append(combinedApiKeys, &view.SettingsApiKeys{
			Name:     apiKey.Label,
			Value:    apiKey.ApiKey,
			ReadOnly: apiKey.ReadOnly,
		})
	}

	if h.WebAuthnSrvc.LoadCredentialIntoUser(user) != nil {
		conf.Log().Request(r).Error("error while loading webauthn credentials into user", "user", user.ID, "error", err)
		return &view.SettingsViewModel{
			SharedLoggedInViewModel: view.SharedLoggedInViewModel{
				SharedViewModel: view.NewSharedViewModel(h.config, &view.Messages{Error: criticalError}),
				User:            user,
			},
		}
	}

	// readme card params
	readmeCardTitle := "Wakapi.dev Stats"
	if err, maxRange := helpers.ResolveMaximumRange(user.ShareDataMaxDays); err == nil {
		readmeCardTitle += fmt.Sprintf(" (%v)", maxRange.GetHumanReadable())
	}

	vm := &view.SettingsViewModel{
		SharedViewModel:       view.NewSharedViewModel(h.config, nil),
		User:                  user,
		LanguageMappings:      mappings,
		Aliases:               combinedAliases,
		Labels:                combinedLabels,
		Projects:              projects,
		UserFirstData:         firstData,
		SubscriptionPrice:     subscriptionPrice,
		SupportContact:        h.config.App.SupportContact,
		DataRetentionMonths:   h.config.App.DataRetentionMonths,
		InviteLink:            inviteLink,
		ApiKeys:               combinedApiKeys,
		WebAuthnCredentials:   user.Credentials,
		ReadmeCardCustomTitle: readmeCardTitle,
		DisableWebAuthn:       h.config.Security.DisableWebAuthn,
		WakatimeOAuthEnabled:  h.getWakatimeOauthConfig() != nil,
	}

	return routeutils.WithSessionMessages(vm, r, w)
}

func (h *SettingsHandler) tryLockAggregation(userId string) bool {
	// note that the way this lock is currently used, it effectively only locks the (short) pre-aggregation phase of deleting user data
	// but is otherwise superseded by the aggregation service's own locking mechanism
	h.aggregationLocksMutex.Lock()
	defer h.aggregationLocksMutex.Unlock()
	if h.aggregationLocks[userId] || h.aggregationSrvc.IsLocked(userId) {
		return false
	}
	h.aggregationLocks[userId] = true
	return true
}

func (h *SettingsHandler) toggleAggregationLock(userId string, locked bool) {
	h.aggregationLocksMutex.Lock()
	defer h.aggregationLocksMutex.Unlock()
	h.aggregationLocks[userId] = locked
}

func (h *SettingsHandler) isAggregationLocked(userId string) bool {
	h.aggregationLocksMutex.RLock()
	defer h.aggregationLocksMutex.RUnlock()
	locked, _ := h.aggregationLocks[userId]
	return locked || h.aggregationSrvc.IsLocked(userId)
}

func getVal[T any](values *map[string]interface{}, key string, fallback T) T {
	if values == nil {
		return fallback
	}
	valuesMap := *values
	val, ok := valuesMap[key]
	if !ok {
		return fallback
	}
	return val.(T)
}
