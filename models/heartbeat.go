package models

import (
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/cespare/xxhash/v2"

	"log/slog"

	"github.com/gohugoio/hashstructure"
)

const (
	// https://github.com/wakatime/wakatime-cli/blob/5fb9caaef329a697c196ab67747d7875b5749c8b/pkg/heartbeat/entity.go#L24-L29
	HeartbeatTypeFile   = "file"
	HeartbeatTypeDomain = "domain"
	HeartbeatTypeUrl    = "url"
	HeartbeatTypeEvent  = "event"
	HeartbeatTypeApp    = "app"
)

const (
	HeartbeatCategoryAiCoding      = "ai coding" // https://github.com/wakatime/wakatime-cli/blob/5fb9caaef329a697c196ab67747d7875b5749c8b/pkg/heartbeat/category.go#L63-L84
	HeartbeatOriginWakatime        = "wakatime"  // all imported heartbeats (also from other wakapi instances) will have wakatime origin
	UnassignedAIAgentSessionEntity = "Unassigned AI agent session"
)

var (
	ErrInvalidHeartbeat  = errors.New("invalid heartbeat object")
	ErrOutdatedHeartbeat = errors.New("outdated heartbeat object")
)

type Heartbeat struct {
	ID              uint64 `json:"-" gorm:"primary_key" hash:"ignore"`
	User            *User  `json:"-" gorm:"not null; constraint:OnUpdate:CASCADE,OnDelete:CASCADE;" hash:"ignore"`
	UserID          string `json:"-" gorm:"not null; index:idx_time_user_project_lang,priority:1; index:idx_user_project_time,priority:1"` // idx_time_user_project_lang is for quickly fetching a user's heartbeats within a time range, idx_user_project_time for fetching a user's project list (settings page) and latest heartbeats per project
	Entity          string `json:"entity" gorm:"not null"`
	Type            string `json:"type" gorm:"size:255"`
	Category        string `json:"category" gorm:"size:255"`
	Project         string `json:"project" gorm:"index:idx_time_user_project_lang,priority:3; index:idx_user_project_time,priority:2"`
	Branch          string `json:"branch" gorm:"index:idx_branch"`
	Language        string `json:"language" gorm:"index:idx_language; index:idx_time_user_project_lang,priority:4"`
	IsWrite         bool   `json:"is_write"`
	Editor          string `json:"editor" gorm:"index:idx_editor" hash:"ignore"`                     // ignored because editor might be parsed differently by wakatime
	AIModel         string `json:"ai_model" gorm:"index:idx_ai_model" hash:"ignore"`                 // ignored because model might be parsed differently by wakatime
	OperatingSystem string `json:"operating_system" gorm:"index:idx_operating_system" hash:"ignore"` // ignored because os might be parsed differently by wakatime
	Machine         string `json:"machine" gorm:"index:idx_machine" hash:"ignore"`                   // ignored because wakatime api doesn't return machines currently
	UserAgent       string `json:"user_agent" hash:"ignore" gorm:"type:varchar(255)"`
	// note: on sqlite, the time column is stored as INTEGER (Unix epoch milliseconds) rather than TEXT
	// see https://github.com/muety/wakapi/issues/882 for details
	Time                CustomTime `json:"time" gorm:"timeScale:3; index:idx_time; index:idx_time_user_project_lang,priority:2; index:idx_user_project_time,priority:3; not null" swaggertype:"primitive,number"`
	Hash                string     `json:"-" hash:"ignore" gorm:"type:varchar(17); uniqueIndex"`
	Origin              string     `json:"-" hash:"ignore" gorm:"type:varchar(255)"`
	OriginId            string     `json:"-" hash:"ignore" gorm:"type:varchar(255)"`
	CreatedAt           CustomTime `json:"created_at" gorm:"timeScale:3; not null" swaggertype:"primitive,number" hash:"ignore"` // https://gorm.io/docs/conventions.html#CreatedAt
	Lines               int        `json:"lines,omitempty" hash:"ignore"`
	LineNo              int        `json:"lineno,omitempty" hash:"ignore"`
	CursorPos           int        `json:"cursorpos,omitempty" hash:"ignore"`
	LineDeletions       int        `json:"line_deletions,omitempty" hash:"ignore"`
	LineAdditions       int        `json:"line_additions,omitempty" hash:"ignore"`
	ProjectRootCount    int        `json:"project_root_count,omitempty" hash:"ignore"`
	AILineChanges       int        `json:"ai_line_changes,omitempty" hash:"ignore"`
	AISession           string     `json:"ai_session,omitempty" hash:"ignore"`
	AIInputTokens       int        `json:"ai_input_tokens,omitempty" hash:"ignore"`
	AIOutputTokens      int        `json:"ai_output_tokens,omitempty" hash:"ignore"`
	AICachedInputTokens int        `json:"ai_cached_input_tokens,omitempty" hash:"ignore"`
	AIPromptLength      int        `json:"ai_prompt_length,omitempty" hash:"ignore"`
	HumanLineChanges    int        `json:"human_line_changes,omitempty" hash:"ignore"`
}

func (h *Heartbeat) Valid() bool {
	return h.User != nil && h.UserID != "" && h.User.ID == h.UserID && h.Time != CustomTime(time.Time{})
}

func (h *Heartbeat) Timely(maxAge time.Duration) bool {
	now := time.Now()
	return now.Sub(h.Time.T()) <= maxAge && h.Time.T().Sub(now) < 1*time.Hour
}

func (h *Heartbeat) Validate(maxAge time.Duration) error {
	if !h.Valid() {
		return ErrInvalidHeartbeat
	}
	if !h.Timely(maxAge) {
		return fmt.Errorf("%w %s", ErrOutdatedHeartbeat, HeartbeatMaxAgeHint(maxAge))
	}
	return nil
}

func (h *Heartbeat) Sanitize() *Heartbeat {
	h.OperatingSystem = CanonicalName(h.OperatingSystem, SummaryOS)
	h.Editor = CanonicalName(h.Editor, SummaryEditor)
	h.Language = CanonicalName(h.Language, SummaryLanguage)
	h.AIModel = CanonicalName(h.AIModel, SummaryAiModel)
	if h.Category == "" {
		if h.Type == "domain" || h.Type == "url" {
			h.Category = "browsing"
		} else if h.Type == "file" && h.Language != "" {
			h.Category = "coding" // assuming coding as default, see https://github.com/muety/wakapi/issues/817#issuecomment-3146365708
		}
	}

	return h
}

func (h *Heartbeat) Augment(languageMappings map[string]string) {
	maxPrec := -1 // precision / mapping complexity -> more concrete ones shall take precedence
	for ending, value := range languageMappings {
		if ok, prec := strings.HasSuffix(h.Entity, "."+ending), strings.Count(ending, "."); ok && prec > maxPrec {
			h.Language = value
			maxPrec = prec
		}
	}
}

func (h *Heartbeat) GetKey(t uint8) (key string) {
	switch t {
	case SummaryProject:
		key = h.Project
	case SummaryEditor:
		key = h.Editor
	case SummaryLanguage:
		key = h.Language
	case SummaryOS:
		key = h.OperatingSystem
	case SummaryMachine:
		key = h.Machine
	case SummaryBranch:
		key = h.Branch
	case SummaryEntity:
		key = h.Entity
	case SummaryCategory:
		key = h.Category
	case SummaryAiModel:
		key = h.AIModel
	}

	if key == "" {
		key = UnknownSummaryKey
	}

	return key
}

func (h *Heartbeat) IsPlaceholderBranch() bool {
	return h.Branch == "<<LAST_BRANCH>>"
}

func (h *Heartbeat) IsPlaceholderProject() bool {
	return h.Project == "<<LAST_PROJECT>>"
}

func (h *Heartbeat) IsPlaceholderLanguage() bool {
	return h.Language == "<<LAST_LANGUAGE>>"
}

func (h *Heartbeat) HasPlaceholder() bool {
	return h.IsPlaceholderBranch() || h.IsPlaceholderProject() || h.IsPlaceholderLanguage()
}

func (h *Heartbeat) ClearPlaceholders() {
	if h.IsPlaceholderBranch() {
		h.Branch = ""
	}
	if h.IsPlaceholderProject() {
		h.Project = ""
	}
	if h.IsPlaceholderLanguage() {
		h.Language = ""
	}
}

func (h *Heartbeat) String() string {
	return fmt.Sprintf(
		"Heartbeat {user=%s, Entity=%s, type=%s, category=%s, project=%s, branch=%s, language=%s, iswrite=%v, editor=%s, ai_model=%s, os=%s, machine=%s, time=%d}",
		h.UserID,
		h.Entity,
		h.Type,
		h.Category,
		h.Project,
		h.Branch,
		h.Language,
		h.IsWrite,
		h.Editor,
		h.AIModel,
		h.OperatingSystem,
		h.Machine,
		(time.Time(h.Time)).UnixNano(),
	)
}

// Hash is used to prevent duplicate heartbeats
// Using a UNIQUE INDEX over all relevant columns would be more straightforward,
// whereas manually computing this kind of hash is quite cumbersome. However,
// such a unique index would, according to https://stackoverflow.com/q/65980064/3112139,
// essentially double the space required for heartbeats, so we decided to go this way.

func (h *Heartbeat) Hashed() *Heartbeat {
	hash, err := hashstructure.Hash(h, &hashstructure.HashOptions{Hasher: xxhash.New()})
	if err != nil {
		slog.Error("CRITICAL ERROR: failed to hash struct", "error", err)
	}
	h.Hash = fmt.Sprintf("%x", hash) // "uint64 values with high bit set are not supported"
	return h
}

func (h *Heartbeat) IsAIHeartbeat() bool {
	return h.Type == HeartbeatTypeApp && strings.EqualFold(h.Category, HeartbeatCategoryAiCoding)
}

func (h *Heartbeat) IsNormalizedAIHeartbeat() bool {
	return h.IsAIHeartbeat() && h.Entity == UnassignedAIAgentSessionEntity
}

func (h *Heartbeat) IsExcludedFromDurations() bool {
	// keeps excluding legacy un-migrated (app, ai coding) heartbeats (see #999).
	return h.IsAIHeartbeat() && h.Entity != UnassignedAIAgentSessionEntity
}

func HeartbeatMaxAgeHint(maxAge time.Duration) string {
	return fmt.Sprintf("(older than server's heartbeat_max_age setting of %v hours)", int(maxAge.Hours()))
}

func GetEntityColumn(t uint8) string {
	return []string{
		"project",          // 0
		"language",         // 1
		"editor",           // 2
		"operating_system", // 3
		"machine",          // 4
		"label",            // 5
		"branch",           // 6
		"entity",           // 7
		"category",         // 8
		"ai_model",         // 9
	}[t]
}
