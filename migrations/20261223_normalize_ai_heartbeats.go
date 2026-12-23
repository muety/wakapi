package migrations

import (
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/duke-git/lancet/v2/slice"
	"github.com/muety/wakapi/config"
	"github.com/muety/wakapi/models"
	"github.com/muety/wakapi/services"
	"gorm.io/gorm"
)

// see https://github.com/muety/wakapi/issues/999
// massively speed this up by defining a temporary index (drop again later):
// CREATE INDEX tmp_idx_heartbeats_ai_coding ON heartbeats (type, category, user_id, time);

const (
	aiHeartbeatMigrationName          = "20261223-normalize_ai_heartbeats"
	aiHeartbeatMigrationWindowSize    = 24 * time.Hour
	aiHeartbeatMigrationUpdateChunkSz = 1024
)

// lower bound to look for ai heartbeats at, see https://github.com/wakatime/wakatime-cli/commit/79242dc
var aiHeartbeatMigrationEarliest = time.Date(2025, 7, 1, 0, 0, 0, 0, time.Local)

func init() {
	const name = aiHeartbeatMigrationName
	f := migrationFunc{
		name:       name,
		background: false,
		f: func(db *gorm.DB, cfg *config.Config) error {
			if hasRun(name, db) {
				return nil
			}

			if _, err := normalizeLegacyAIHeartbeats(db); err != nil {
				return err
			}

			setHasRun(name, db)
			return nil
		},
	}
	registerPostMigration(f)
}

func normalizeLegacyAIHeartbeats(db *gorm.DB) (int, error) {
	start := time.Now()

	// find users who have ai heartbeats, along with the time range spanned by those, in a single scan
	var userRanges []*models.RangeByUser
	if err := db.
		Model(&models.Heartbeat{}).
		Select("user_id as user, min(time) as first, max(time) as last").
		Where("type = ? AND category = ?", models.HeartbeatTypeApp, models.HeartbeatCategoryAiCoding).
		Where("time >= ?", models.CustomTime(aiHeartbeatMigrationEarliest)).
		Group("user_id").
		Find(&userRanges).Error; err != nil {
		return 0, fmt.Errorf("failed to list users with ai heartbeats: %w", err)
	}

	slog.Info("migrating ai heartbeats", "migration", aiHeartbeatMigrationName, "users", len(userRanges))

	totalChanged := 0
	for _, r := range userRanges {
		changed, err := normalizeLegacyAIHeartbeatsForUser(db, r.User, r.First.T(), r.Last.T())
		if err != nil {
			slog.Error("failed to migrate ai heartbeats", "migration", aiHeartbeatMigrationName, "user_id", r.User, "error", err)
			return totalChanged, fmt.Errorf("failed to migrate ai heartbeats for user %s: %w", r.User, err)
		}
		totalChanged += changed
	}

	slog.Info(
		"migrated ai heartbeats",
		"migration", aiHeartbeatMigrationName,
		"users", len(userRanges),
		"changed_heartbeats", totalChanged,
		"elapsed", time.Since(start),
	)
	slog.Info("affected users should run 'Settings -> Regenerate summaries' to refresh historical durations")

	return totalChanged, nil
}

// normalizeLegacyAIHeartbeatsForUser rewrites all legacy ai heartbeats of a user, with earliest and latest being the first and last occurrence of those
func normalizeLegacyAIHeartbeatsForUser(db *gorm.DB, userID string, earliest, latest time.Time) (int, error) {
	// retrieve user-specific timeout param
	var user models.User
	if err := db.
		Select("id", "heartbeats_timeout_sec").
		Where("id = ?", userID).
		Take(&user).Error; errors.Is(err, gorm.ErrRecordNotFound) {
		slog.Warn("skipping ai heartbeats of missing user", "migration", aiHeartbeatMigrationName, "user_id", userID)
		return 0, nil
	} else if err != nil {
		return 0, fmt.Errorf("failed to load user: %w", err)
	}

	timeout := user.HeartbeatsTimeout()
	if timeout <= 0 {
		timeout = models.DefaultHeartbeatsTimeout
	}

	// resolve range to run reattribution for (earliest ai heartbeat occurrence minus timeout) until latest ai heartbeat occurrence (because, other than wakatime, we do forward-fill only)
	from := earliest.Add(-timeout)
	to := latest.Add(time.Millisecond)
	rangeFrom, rangeTo := from.Format(time.RFC3339), latest.Format(time.RFC3339)
	t0 := time.Now()

	slog.Info(
		"migrating ai heartbeats for user",
		"migration", aiHeartbeatMigrationName,
		"user_id", userID,
		"from", rangeFrom,
		"to", rangeTo,
		"timeout", timeout.String(),
	)

	anchors := make(map[string]services.AIAnchor)
	changedTotal := 0

	// process in chunks of 24 hours and commit per chunk
	for windowFrom := from; windowFrom.Before(to); {
		windowTo := windowFrom.Add(aiHeartbeatMigrationWindowSize)
		if windowTo.After(to) {
			windowTo = to
		}

		candidates, err := fetchAIHeartbeatCandidates(db, userID, windowFrom, windowTo)
		if err != nil {
			return changedTotal, fmt.Errorf("failed to fetch heartbeats in window [%s, %s): %w", windowFrom.Format(time.RFC3339), windowTo.Format(time.RFC3339), err)
		}

		changedCount := 0
		if len(candidates) > 0 {
			normalized, nextAnchors := services.ReattributeAIHeartbeats(candidates, anchors, timeout)
			anchors = nextAnchors

			// check which ones were rewritten (not saved yet!) by comparing field values
			changed := collectChangedAIHeartbeats(candidates, normalized)
			changedCount = len(changed)
			if changedCount > 0 {
				// actually write the changes (only the subset of rows that actually changed)
				if err := updateAIHeartbeatsBatch(db, changed); err != nil {
					return changedTotal, fmt.Errorf("failed to update heartbeats in window [%s, %s): %w", windowFrom.Format(time.RFC3339), windowTo.Format(time.RFC3339), err)
				}
				changedTotal += changedCount
			}
		}

		windowFrom = windowTo
	}

	slog.Info(
		"migrated ai heartbeats for user",
		"migration", aiHeartbeatMigrationName,
		"user_id", userID,
		"from", rangeFrom,
		"to", rangeTo,
		"changed_heartbeats", changedTotal,
		"elapsed", time.Since(t0),
	)

	return changedTotal, nil
}

func fetchAIHeartbeatCandidates(db *gorm.DB, userID string, from, to time.Time) ([]*models.Heartbeat, error) {
	var heartbeats []*models.Heartbeat
	err := db.
		Model(&models.Heartbeat{}).
		Select("id", "user_id", "entity", "type", "category", "project", "branch", "language", "time").
		Where("user_id = ?", userID).
		Where("time >= ? AND time < ?", models.CustomTime(from.Local()), models.CustomTime(to.Local())).
		Where("(type = ? OR (type = ? AND category = ?))", models.HeartbeatTypeFile, models.HeartbeatTypeApp, models.HeartbeatCategoryAiCoding).
		Order("time ASC").
		Order("id ASC").
		Find(&heartbeats).Error
	if err != nil {
		return nil, err
	}
	return heartbeats, nil
}

func collectChangedAIHeartbeats(originals, normalized []*models.Heartbeat) []*models.Heartbeat {
	originalByID := make(map[uint64]*models.Heartbeat, len(originals))
	for _, hb := range originals {
		originalByID[hb.ID] = hb
	}

	changed := make([]*models.Heartbeat, 0)
	for _, hb := range normalized {
		if !hb.IsAIHeartbeat() {
			continue
		}
		original, ok := originalByID[hb.ID]
		if !ok {
			continue
		}
		if original.Entity == hb.Entity && original.Language == hb.Language && original.Branch == hb.Branch {
			continue
		}
		changed = append(changed, hb)
	}
	return changed
}

func updateAIHeartbeatsBatch(db *gorm.DB, heartbeats []*models.Heartbeat) error {
	for _, chunk := range slice.Chunk(heartbeats, aiHeartbeatMigrationUpdateChunkSz) {
		if err := db.Transaction(func(tx *gorm.DB) error {
			for _, hb := range chunk {
				if hb == nil {
					continue
				}
				if err := tx.
					Model(&models.Heartbeat{}).
					Where("id = ? AND user_id = ?", hb.ID, hb.UserID).
					Updates(map[string]any{
						"entity":   hb.Entity,
						"language": hb.Language,
						"branch":   hb.Branch,
					}).Error; err != nil {
					return err
				}
			}
			return nil
		}); err != nil {
			return err
		}
	}
	return nil
}
