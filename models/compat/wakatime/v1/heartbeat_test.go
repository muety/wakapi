package v1

import (
	"encoding/json"
	"net/http"
	"testing"
	"time"

	"github.com/muety/wakapi/models"
	"github.com/stretchr/testify/assert"
)

func TestHeartbeatsToCompat_AITokens(t *testing.T) {
	out := HeartbeatsToCompat([]*models.Heartbeat{{
		ID:                  1,
		AIInputTokens:       10,
		AIOutputTokens:      20,
		AICachedInputTokens: 3000,
	}})
	assert.Len(t, out, 1)
	assert.Equal(t, 3000, out[0].AICachedInputTokens)

	raw, err := json.Marshal(out[0])
	assert.NoError(t, err)
	assert.Contains(t, string(raw), `"ai_cached_input_tokens":3000`)
}

func TestHeartbeatsToCompat_AIPromptLength(t *testing.T) {
	out := HeartbeatsToCompat([]*models.Heartbeat{{
		ID:             1,
		AIPromptLength: 40,
	}})
	assert.Len(t, out, 1)
	assert.Equal(t, 40, out[0].AIPromptLength)

	raw, err := json.Marshal(out[0])
	assert.NoError(t, err)
	assert.Contains(t, string(raw), `"ai_prompt_length":40`)
}

func TestHeartbeatCreationResults_Describe(t *testing.T) {
	maxAge := 168 * time.Hour
	invalid := NewHeartbeatCreationResult(models.ErrInvalidHeartbeat)
	outdated := NewHeartbeatCreationResult(models.ErrOutdatedHeartbeat)

	assert.Equal(t, http.StatusBadRequest, invalid.Status)
	assert.Equal(t, "invalid heartbeat object", invalid.Data.Error)
	assert.Equal(t, "outdated heartbeat object", outdated.Data.Error)

	assert.Equal(t, "no valid heartbeat object given (invalid input)", HeartbeatCreationResults{invalid}.Describe(maxAge))
	assert.Equal(t, "no valid heartbeat object given, all are outdated (older than server's heartbeat_max_age setting of 168 hours)", HeartbeatCreationResults{outdated}.Describe(maxAge))
	assert.Equal(t, "no valid heartbeat object given, some are invalid and some are outdated (older than server's heartbeat_max_age setting of 168 hours)", HeartbeatCreationResults{invalid, outdated}.Describe(maxAge))

	// nil entries count as invalid input
	assert.Equal(t, "no valid heartbeat object given, some are invalid and some are outdated (older than server's heartbeat_max_age setting of 168 hours)", HeartbeatCreationResults{nil, outdated}.Describe(maxAge))
}
