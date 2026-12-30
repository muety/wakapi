package models

import (
	"time"
)

type Diagnostics struct {
	ID uint `gorm:"primary_key"`
	// audit field was only added retroactively (plus an accompanying migration), so legacy ones will be stamped / backfilled the date of whenever the migration ran
	CreatedAt    time.Time
	Platform     string `json:"platform"`
	Architecture string `json:"architecture"`
	Plugin       string `json:"plugin"`
	CliVersion   string `json:"cli_version"`
	Logs         string `json:"logs" gorm:"type:text"`
	StackTrace   string `json:"stacktrace" gorm:"type:text"`
}
