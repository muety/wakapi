package utils

import (
	"net/http"

	"github.com/duke-git/lancet/v2/random"
	conf "github.com/muety/wakapi/config"
)

func SetWakatimeOauthState(state string, r *http.Request, w http.ResponseWriter) {
	session, _ := conf.GetSessionStore().Get(r, conf.CookieKeySession)
	session.Values[conf.SessionValueWakatimeOauthState] = state
	session.Save(r, w)
}

func SetNewWakatimeOauthState(r *http.Request, w http.ResponseWriter) string {
	state := random.RandString(16)
	SetWakatimeOauthState(state, r, w)
	return state
}

func GetWakatimeOauthState(r *http.Request) string {
	session, _ := conf.GetSessionStore().Get(r, conf.CookieKeySession)
	state, ok := session.Values[conf.SessionValueWakatimeOauthState]
	if !ok {
		return ""
	}
	return state.(string)
}

func ClearWakatimeOauthState(r *http.Request, w http.ResponseWriter) {
	session, _ := conf.GetSessionStore().Get(r, conf.CookieKeySession)
	delete(session.Values, conf.SessionValueWakatimeOauthState)
	session.Save(r, w)
}
