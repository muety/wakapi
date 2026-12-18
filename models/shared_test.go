package models

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/muety/wakapi/config"
	"github.com/stretchr/testify/assert"
)

func TestCustomTime_Value_SQLite(t *testing.T) {
	config.Set(config.Empty())
	config.Get().Db.Dialect = config.SQLDialectSqlite

	now := time.Date(2026, 8, 27, 14, 30, 0, 123000000, time.UTC)
	ct := CustomTime(now)

	val, err := ct.Value()
	assert.NoError(t, err)
	assert.IsType(t, int64(0), val)
	assert.Equal(t, now.UnixMilli(), val)
}

func TestCustomTime_Value_MySQL(t *testing.T) {
	config.Set(config.Empty())
	config.Get().Db.Dialect = config.SQLDialectMysql

	now := time.Date(2026, 8, 27, 14, 30, 0, 123000000, time.UTC)
	ct := CustomTime(now)

	val, err := ct.Value()
	assert.NoError(t, err)
	assert.IsType(t, time.Time{}, val)
	assert.Equal(t, now.Round(time.Millisecond), val)
}

func TestCustomTime_Value_Postgres(t *testing.T) {
	config.Set(config.Empty())
	config.Get().Db.Dialect = config.SQLDialectPostgres

	now := time.Date(2026, 8, 27, 14, 30, 0, 123000000, time.UTC) // intentionally convert to local time, see the hack we have in place there
	ct := CustomTime(now)

	val, err := ct.Value()
	assert.NoError(t, err)
	assert.IsType(t, time.Time{}, val)
	assert.Equal(t, now.In(time.Local).Round(time.Millisecond), val)
}

func TestCustomTime_Scan(t *testing.T) {
	config.Set(config.Empty())
	config.Get().Db.Dialect = config.SQLDialectSqlite

	refTime := time.Date(2026, 8, 27, 14, 30, 0, 123000000, time.Local)
	refMillis := refTime.UnixMilli()

	// int64
	var ct1 CustomTime
	err := ct1.Scan(refMillis)
	assert.NoError(t, err)
	assert.Equal(t, refTime.Round(time.Millisecond).UnixMilli(), ct1.T().UnixMilli())

	// float64
	var ct2 CustomTime
	err = ct2.Scan(float64(refMillis))
	assert.NoError(t, err)
	assert.Equal(t, refTime.Round(time.Millisecond).UnixMilli(), ct2.T().UnixMilli())

	// string RFC3339Nano
	var ct3 CustomTime
	err = ct3.Scan(refTime.Format(time.RFC3339Nano))
	assert.NoError(t, err)
	assert.Equal(t, refTime.Round(time.Millisecond).UnixMilli(), ct3.T().UnixMilli())

	// time.Time (Local)
	var ct4 CustomTime
	err = ct4.Scan(refTime)
	assert.NoError(t, err)
	assert.Equal(t, refTime.Round(time.Millisecond).UnixMilli(), ct4.T().UnixMilli())

	// time.Time (UTC - PostgreSQL behavior for timestamp without timezone -> "postgres hack")
	utcTime := time.Date(2026, 8, 27, 14, 30, 0, 123000000, time.UTC)
	var ct5 CustomTime
	err = ct5.Scan(utcTime)
	assert.NoError(t, err)
	assert.Equal(t, 14, ct5.T().Hour())
	assert.Equal(t, 30, ct5.T().Minute())
	assert.Equal(t, time.Local, ct5.T().Location())

	// nil / NULL
	var ctNil CustomTime
	err = ctNil.Scan(nil)
	assert.NoError(t, err)
	assert.False(t, ctNil.Valid())
	assert.True(t, ctNil.T().IsZero())
}

func TestCustomTime_UnmarshalJSON(t *testing.T) {
	// epoch float format (e.g. used within wakatime heartbeat payloads)
	var ct1 CustomTime
	err := ct1.UnmarshalJSON([]byte(`1619335137.3324468`))
	assert.NoError(t, err)
	assert.Equal(t, int64(1619335137), ct1.T().Unix())

	// epoch float format without fraction part
	var ct2 CustomTime
	err = ct2.UnmarshalJSON([]byte(`1619335137`))
	assert.NoError(t, err)
	assert.Equal(t, int64(1619335137), ct2.T().Unix())

	// RFC3339 format (e.g. returned by wakatime's official api responses)
	var ct3 CustomTime
	err = ct3.UnmarshalJSON([]byte(`"2018-09-27T23:24:08Z"`))
	assert.NoError(t, err)
	assert.Equal(t, "2018-09-27T23:24:08Z", ct3.T().Format(time.RFC3339))

	// RFC3339Nano format
	var ct4 CustomTime
	err = ct4.UnmarshalJSON([]byte(`"2026-12-18T10:38:00.123456Z"`))
	assert.NoError(t, err)
	assert.Equal(t, "2026-12-18T10:38:00.123456Z", ct4.T().Format(time.RFC3339Nano))

	// invalid input (neither epoch float nor RFC3339)
	var ct5 CustomTime
	err = ct5.UnmarshalJSON([]byte(`"2018-09-27"`))
	assert.Error(t, err)
}

func TestCustomTime_UnmarshalJSON_WithinStruct(t *testing.T) {
	// mimics decoding an api response like v1.UserViewModel
	var payload struct {
		LastHeartbeatAt CustomTime `json:"last_heartbeat_at"`
		CreatedAt       CustomTime `json:"created_at"`
	}
	err := json.Unmarshal([]byte(`{ "last_heartbeat_at": "2026-12-17T21:51:05Z", "created_at": 1619335137.3324468 }`), &payload)
	assert.NoError(t, err)
	assert.Equal(t, "2026-12-17T21:51:05Z", payload.LastHeartbeatAt.T().Format(time.RFC3339))
	assert.Equal(t, int64(1619335137), payload.CreatedAt.T().Unix())
}

func TestResolveDbDialect(t *testing.T) {
	assert.Equal(t, "sqlite3", config.ResolveDbDialect("sqlite"))
	assert.Equal(t, "sqlite3", config.ResolveDbDialect("sqlite3"))
	assert.Equal(t, "postgres", config.ResolveDbDialect("cockroach"))
	assert.Equal(t, "postgres", config.ResolveDbDialect("postgres"))
	assert.Equal(t, "mysql", config.ResolveDbDialect("mariadb"))
	assert.Equal(t, "mysql", config.ResolveDbDialect("mysql"))
}
