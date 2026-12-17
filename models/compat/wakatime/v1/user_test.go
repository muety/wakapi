package v1

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/muety/wakapi/config"
	"github.com/muety/wakapi/models"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

var viewUser = &models.User{
	ID:        "Alice",
	Email:     "alice@example.com",
	ApiKey:    "alice-api-key",
	Location:  "Europe/Berlin",
	CreatedAt: models.CustomTime(time.Date(2022, 2, 2, 22, 22, 22, 1, time.UTC)),
}

func TestNewPublicFromUser(t *testing.T) {
	cfg := config.Empty()
	cfg.Server.PublicUrl = "http://localhost:3000"
	cfg.App.AvatarURLTemplate = "http://localhost:3000/img/avatar/{username}.png"
	config.Set(cfg)

	vm := NewPublicFromUser(viewUser)

	assert.Equal(t, "Alice", vm.ID)
	assert.Equal(t, "Alice", vm.Username)
	assert.Equal(t, "Alice", vm.DisplayName)
	assert.Equal(t, "http://localhost:3000/img/avatar/Alice.png", vm.Photo)

	assert.Empty(t, vm.Email)
	assert.Empty(t, vm.TimeZone)
	assert.True(t, time.Time(vm.CreatedAt).IsZero())
	assert.True(t, time.Time(vm.ModifiedAt).IsZero())

	raw, err := json.Marshal(vm)
	require.NoError(t, err)
	for _, secret := range []string{viewUser.Email, viewUser.ApiKey, viewUser.Location, "2022-02-02"} {
		assert.NotContains(t, string(raw), secret)
	}
}

// an avatar template containing {email} renders the plain email address into the photo url, which must not be exposed publicly
func TestNewPublicFromUser_UnsetsEmailAvatar(t *testing.T) {
	cfg := config.Empty()
	cfg.Server.PublicUrl = "http://localhost:3000"
	cfg.App.AvatarURLTemplate = "https://www.gravatar.com/avatar/{email}"
	config.Set(cfg)

	assert.Empty(t, NewPublicFromUser(viewUser).Photo)
	assert.Equal(t, "https://www.gravatar.com/avatar/alice@example.com", NewFromUser(viewUser).Photo)
}

func TestNewFromUser(t *testing.T) {
	cfg := config.Empty()
	cfg.Server.PublicUrl = "http://localhost:3000"
	cfg.App.AvatarURLTemplate = "http://localhost:3000/img/avatar/{username}.png"
	config.Set(cfg)

	vm := NewFromUser(viewUser)

	assert.Equal(t, "Alice", vm.ID)
	assert.Equal(t, "alice@example.com", vm.Email)
	assert.Equal(t, "Europe/Berlin", vm.TimeZone)
	assert.Equal(t, viewUser.CreatedAt, vm.CreatedAt)
	assert.Equal(t, viewUser.CreatedAt, vm.ModifiedAt)
}
