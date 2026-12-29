package imports

import (
	"strings"
	"testing"

	wakatime "github.com/muety/wakapi/models/compat/wakatime/v1"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestStreamDumpDays(t *testing.T) {
	input := `{
		"range": {"start": 1, "end": 2},
		"user": {"id": "u", "nested": [true, null, {"a": 1}]},
		"days": [
			{"date": "2026-12-28", "heartbeats": [{"id": "hb1", "time": 100}, {"id": "hb2", "time": 200}]},
			{"date": "2026-12-29", "heartbeats": []}
		],
		"meta": [1, {"x": "y"}]
	}`

	var days []wakatime.JsonExportDay
	err := streamDumpDays(strings.NewReader(input), func(day *wakatime.JsonExportDay) error {
		days = append(days, *day)
		return nil
	})

	require.NoError(t, err)
	require.Len(t, days, 2)
	assert.Equal(t, "2026-12-28", days[0].Date)
	require.Len(t, days[0].Heartbeats, 2)
	assert.Equal(t, "hb1", days[0].Heartbeats[0].Id)
	assert.Equal(t, 100.0, days[0].Heartbeats[0].Time)
	assert.Equal(t, "hb2", days[0].Heartbeats[1].Id)
	assert.Equal(t, "2026-12-29", days[1].Date)
	assert.Empty(t, days[1].Heartbeats)
}

func TestStreamDumpDays_WithoutDays(t *testing.T) {
	daysCalled := 0
	err := streamDumpDays(strings.NewReader(`{"range": {"start": 1, "end": 2}}`), func(day *wakatime.JsonExportDay) error {
		daysCalled++
		return nil
	})

	require.NoError(t, err)
	assert.Zero(t, daysCalled)
}

func TestStreamDumpDays_InvalidInput(t *testing.T) {
	for name, input := range map[string]string{
		"malformed JSON":    `{"days": [`,
		"non-object root":   `[]`,
		"days is not array": `{"days": {}}`,
	} {
		t.Run(name, func(t *testing.T) {
			err := streamDumpDays(strings.NewReader(input), func(day *wakatime.JsonExportDay) error {
				return nil
			})
			assert.Error(t, err)
		})
	}
}
