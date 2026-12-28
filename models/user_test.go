package models

import (
	"testing"
	"time"

	conf "github.com/muety/wakapi/config"
	"github.com/stretchr/testify/assert"
)

func TestUser_TZ(t *testing.T) {
	sut1, sut2 := &User{Location: ""}, &User{Location: "America/Los_Angeles"}
	pst, _ := time.LoadLocation("America/Los_Angeles")
	_, offset1 := time.Now().Zone()
	_, offset2 := time.Now().In(pst).Zone()

	assert.Equal(t, time.Local, sut1.TZ())
	assert.Equal(t, pst, sut2.TZ())

	assert.InDelta(t, time.Duration(offset1*int(time.Second)), sut1.TZOffset(), float64(1*time.Second))
	assert.InDelta(t, time.Duration(offset2*int(time.Second)), sut2.TZOffset(), float64(1*time.Second))
}

func TestUser_TZCaching(t *testing.T) {
	// See https://github.com/muety/wakapi/issues/1018
	sut := &User{Location: "Europe/Berlin"}
	tz1 := sut.TZ()
	tz2 := sut.TZ()
	assert.Same(t, tz1, tz2)
}

func TestUser_WakaTimeAuthHeader(t *testing.T) {
	testCases := []struct {
		name   string
		user   *User
		header string
	}{
		{"not connected", &User{}, ""},
		{"api key only", &User{WakatimeApiKey: "test-key"}, "Basic dGVzdC1rZXk="},
		{"oauth only", &User{WakatimeAccessToken: "waka_tok_123"}, "Bearer waka_tok_123"},
		// api key takes precedence for legacy users with both connections, so that existing
		// connections to custom instances are not silently re-routed to wakatime
		{"both set - api key wins", &User{WakatimeApiKey: "test-key", WakatimeAccessToken: "waka_tok_123"}, "Basic dGVzdC1rZXk="},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.header, tc.user.WakaTimeAuthHeader())
		})
	}
}

func TestValidateUsername(t *testing.T) {
	testCases := []struct {
		username string
		valid    bool
	}{
		{"abc", true},
		{"user1", true},
		{"a_1", true},
		{"a-b", true},
		{"a.b", true},
		{"a!$@", true},
		{"123", true},
		{"", false},
		{"ab", false},
		{"12", false},
		{"a1", false},
		{".abc", false},
		{"___", false},
		{"!@#", false},
		{"-abc", false},
		{"_abc", false},
		{"äö1", false},
		{"current", false},
		{"foo bar", false},
		{"%abc", false},
		{"a%b", false},
		{"a*b", false},
		{"a b", false},
	}

	for _, tc := range testCases {
		t.Run(tc.username, func(t *testing.T) {
			assert.Equal(t, tc.valid, ValidateUsername(tc.username))
		})
	}
}

func TestUser_MinDataAge(t *testing.T) {
	c := conf.Load("", "")

	var sut *User

	// test with unlimited retention time / clean-up disabled
	c.App.DataRetentionMonths = -1
	c.Subscriptions.Enabled = false
	sut = &User{}
	assert.Zero(t, sut.MinDataAge())

	// test with limited retention time / clean-up enabled, and subscriptions disabled
	c.App.DataRetentionMonths = 1
	c.Subscriptions.Enabled = false
	sut = &User{}
	assert.WithinRange(t, sut.MinDataAge(), time.Now().AddDate(0, -1, -1), time.Now().AddDate(0, -1, 1))

	// test with limited retention time, subscriptions enabled, and user hasn't got one
	c.App.DataRetentionMonths = 1
	c.Subscriptions.Enabled = true
	sut = &User{}
	assert.WithinRange(t, sut.MinDataAge(), time.Now().AddDate(0, -1, -1), time.Now().AddDate(0, -1, 1))

	// test with limited retention time, subscriptions disabled, but user still got (an expired) one
	c.App.DataRetentionMonths = 1
	c.Subscriptions.Enabled = false
	until2 := CustomTime(time.Now().AddDate(0, 0, -1))
	sut = &User{SubscribedUntil: &until2}
	assert.WithinRange(t, sut.MinDataAge(), time.Now().AddDate(0, -1, -1), time.Now().AddDate(0, -1, 1))

	// test with limited retention time, subscriptions enabled, and user has got one
	c.App.DataRetentionMonths = 1
	c.Subscriptions.Enabled = true
	until1 := CustomTime(time.Now().AddDate(0, 1, 0))
	sut = &User{SubscribedUntil: &until1}
	assert.Zero(t, sut.MinDataAge())
}
