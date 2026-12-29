package models

import (
	"database/sql/driver"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/glebarez/sqlite"
	"github.com/muety/wakapi/config"
	"github.com/muety/wakapi/utils"
	"gorm.io/driver/postgres"

	"gorm.io/gorm"
	"gorm.io/gorm/schema"
)

const (
	UserKey                   = "user"
	ImprintKey                = "imprint"
	AuthCookieKey             = config.CookieKeyAuth
	OidcIdTokenCookieKey      = config.CookieKeyOidcIdToken
	OidcRefreshTokenCookieKey = config.CookieKeyOidcRefreshToken
	OidcProviderCookieKey     = config.CookieKeyOidcProvider
	PersistentIntervalKey     = "wakapi_summary_interval"
	UserKeyNamespace          = "user:"
)

type KeyStringValue struct {
	Key   string `gorm:"primary_key"`
	Value string `gorm:"type:text"`
}

type Interval struct {
	Start time.Time
	End   time.Time
}

type KeyedInterval struct {
	Interval
	Key *IntervalKey
}

// CustomTime is a wrapper type around time.Time, mainly used for the purpose of transparently unmarshalling Python timestamps in the format <sec>.<nsec> (e.g. 1619335137.3324468)
type CustomTime time.Time

func (j CustomTime) GormDBDataType(db *gorm.DB, field *schema.Field) string {
	if db.Dialector.Name() == (sqlite.Dialector{}).Name() {
		return "integer" // unix epoch milliseconds for correct timezone-agnostic comparison (see #882, #960)
	}

	t := "timestamp"

	if db.Config.Dialector.Name() == (postgres.Dialector{}).Name() {
		// TODO: migrate to timestamptz, see https://github.com/muety/wakapi/issues/771
	}

	if scale, ok := field.TagSettings["TIMESCALE"]; ok {
		t += fmt.Sprintf("(%s)", scale)
	}

	return t
}

func (j *CustomTime) MarshalJSON() ([]byte, error) {
	return json.Marshal(j.T())
}

func (j *CustomTime) UnmarshalJSON(b []byte) error {
	s := strings.Trim(string(b), "\"")
	ts, err := strconv.ParseFloat(s, 64)
	if err != nil {
		// fall back to RFC3339 (e.g. "2018-09-27T23:24:08Z"), as used by WakaTime's official API responses
		t, parseErr := time.Parse(time.RFC3339, s)
		if parseErr != nil {
			return fmt.Errorf("failed to unmarshal custom time: %w", err) // return original error, indicating the float format
		}
		*j = CustomTime(t)
		return nil
	}
	t := time.Unix(0, int64(ts*1e9)) // ms to ns
	*j = CustomTime(t)
	return nil
}

func (j *CustomTime) Scan(value interface{}) error {
	var (
		t   time.Time
		err error
	)

	switch v := value.(type) {
	case nil:
		*j = CustomTime(time.Time{})
		return nil
	case int64:
		t = time.UnixMilli(v)
	case float64:
		t = time.UnixMilli(int64(v))
	case string:
		// This is only for safety / backwards compatibility, because, the driver itself should already properly parse dates
		// However, that's not always guaranteed, e.g. see https://github.com/glebarez/go-sqlite/issues/186
		t, err = time.Parse("2006-01-02 15:04:05-07:00", v) // string format used by glebarez/sqlite driver
		if err != nil {
			t, err = time.Parse(time.RFC3339, v) // iso format used by ncruces/go-sqlite3 driver and others
		}
		if err != nil {
			t, err = time.Parse("2006-01-02 15:04:05", v) // format without timezone offset (formerly used by SQL fixtures)
		}
		if err != nil {
			return errors.New(fmt.Sprintf("unsupported date time format: %s", value))
		}
	case time.Time:
		t = v
		// See https://github.com/muety/wakapi/issues/771 -> "reinterpret" Postgres dates (received as UTC) in local zone, assuming they had also originally been inserted as such.
		// To clarify: you'd expect this to be guarded by a check for whether we're actually dealing with Postgres. We used to have this, but intentionally removed it in 8143ca1 to fix the dbmigrate.go.
		// The reason this works nonetheless is "by accident", because only for Postgres will dates actually be retrieved with a UTC timestamp.
		// For SQLite, we'll get int64 anyway, and for MySQL, everything will be converted to local server time due to `loc=Local` in the connection string (see https://dev.mysql.com/doc/refman/8.4/en/datetime.html).
		// Counterpart of this is in `Value()` (see below).
		if v.Location() == time.UTC {
			t = utils.SetZone(t, time.Local)
		}
	default:
		return errors.New(fmt.Sprintf("unsupported type: %T", value))
	}

	t = t.In(time.Local).Round(time.Millisecond)
	*j = CustomTime(t)

	return nil
}

func (j CustomTime) Value() (driver.Value, error) {
	t := j.T().Round(time.Millisecond)
	if config.Get().Db.IsSQLite() {
		return t.UnixMilli(), nil
	}
	if config.Get().Db.IsPostgres() {
		// Hack: because we use `timestamp` column type (not `timestamptz` or sth.) for Postgres, time zone information will simply get stripped,
		// i.e. only the wall clock time gets persisted (e.g. "17:00 +02:00" -> "17:00").
		// When retrieving dates via Scan() (see above) we already have this hack in place to always interpret UTC as local tz. This is the "write" part of the hack.
		return t.In(time.Local), nil
	}
	return t, nil
}

func (j *CustomTime) Hash() (uint64, error) {
	return uint64((j.T().UnixNano() / 1000) / 1000), nil
}

func (j CustomTime) String() string {
	return j.T().String()
}

func (j CustomTime) T() time.Time {
	return time.Time(j)
}

func (j CustomTime) Valid() bool {
	return j.T().Unix() >= 0
}

func UserScopedKey(userId, key string) string {
	return fmt.Sprintf("%s%s:%s", UserKeyNamespace, userId, key)
}

func UserScopedKeyPrefix(userId string) string {
	return fmt.Sprintf("%s%s:", UserKeyNamespace, userId)
}

func ParseUserScopedKey(key string) (userId, name string, ok bool) {
	rest, found := strings.CutPrefix(key, UserKeyNamespace)
	if !found {
		return "", "", false
	}
	userId, name, found = strings.Cut(rest, ":")
	if !found || userId == "" || name == "" {
		return "", "", false
	}
	return userId, name, true
}
