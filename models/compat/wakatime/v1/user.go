package v1

import (
	"fmt"
	"strings"
	"time"

	"github.com/duke-git/lancet/v2/condition"
	"github.com/muety/wakapi/config"
	"github.com/muety/wakapi/models"
)

const DefaultWakaUserDisplayName = "Anonymous User"

// partially compatible with https://wakatime.com/developers#users

type UserViewModel struct {
	Data *User `json:"data"`
}

type User struct {
	ID               string            `json:"id"`
	DisplayName      string            `json:"display_name"`
	FullName         string            `json:"full_name"`
	Email            string            `json:"email"`
	IsEmailPublic    bool              `json:"is_email_public"`
	IsEmailConfirmed bool              `json:"is_email_confirmed"`
	TimeZone         string            `json:"timezone"`
	LastHeartbeatAt  models.CustomTime `json:"last_heartbeat_at"`
	LastProject      string            `json:"last_project"`
	LastPluginName   string            `json:"last_plugin_name"`
	Username         string            `json:"username"`
	Website          string            `json:"website"`
	CreatedAt        models.CustomTime `json:"created_at"`
	ModifiedAt       models.CustomTime `json:"modified_at"`
	Photo            string            `json:"photo"`
}

func NewFromUser(user *models.User) *User {
	tz, _ := time.Now().Zone()
	if user.Location != "" {
		tz = user.Location
	}

	userVm := newUser(user, true)
	userVm.TimeZone = tz
	userVm.CreatedAt = user.CreatedAt
	userVm.ModifiedAt = user.CreatedAt
	return userVm
}

// NewPublicFromUser renders a user as seen by other users, i.e. without anything private to that user
func NewPublicFromUser(user *models.User) *User {
	return newUser(user, false)
}

func newUser(user *models.User, isSelf bool) *User {
	cfg := config.Get()
	avatarURL := user.AvatarURL(cfg.App.AvatarURLTemplate)
	if !strings.HasPrefix(avatarURL, "http") {
		avatarURL = fmt.Sprintf("%s%s/%s", cfg.Server.GetPublicUrl(), cfg.Server.BasePath, avatarURL)
	}

	if !isSelf && user.Email != "" && strings.Contains(avatarURL, user.Email) {
		avatarURL = ""
	}

	return &User{
		ID:          user.ID,
		DisplayName: user.ID,
		Email:       condition.Ternary(isSelf, user.Email, ""),
		Username:    user.ID,
		Photo:       avatarURL,
	}
}

func (u *User) WithLatestHeartbeat(h *models.Heartbeat) *User {
	u.LastHeartbeatAt = h.Time
	u.LastProject = h.Project
	u.LastPluginName = h.Editor
	return u
}
