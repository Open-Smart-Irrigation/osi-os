// Package syncdbhealth projects farm database observations for sync state.
package syncdbhealth

import "osi-edge/internal/jsvalue"

const defaultDBPath = "/data/db/farming.db"

// Snapshot holds observations from the farm database helper. Empty strings
// and nil pointers represent missing observations. Synchronous can be zero.
type Snapshot struct {
	DBPath        string
	InitializedAt string
	LastPragmaAt  string
	JournalMode   string
	Synchronous   *int
	LastError     *DatabaseError
}

type DatabaseError struct {
	At      string `json:"at"`
	Message string `json:"message"`
}

// QuickCheckResult represents an attempted check. Rows contain the single
// SQLite result column in scan order. A NULL cell is passed as an empty string.
// Err takes precedence over any rows scanned before the failure.
type QuickCheckResult struct {
	Rows []string
	Err  error
}

type Health struct {
	DBPath           string         `json:"dbPath"`
	InitializedAt    *string        `json:"initializedAt"`
	LastPragmaAt     *string        `json:"lastPragmaAt"`
	JournalMode      *string        `json:"journalMode"`
	Synchronous      *int           `json:"synchronous"`
	QuickCheck       string         `json:"quickCheck"`
	QuickCheckDetail []string       `json:"quickCheckDetail"`
	LastError        *DatabaseError `json:"lastError"`
}

// Project returns the dbHealth wire object. A nil check means unavailable.
// A completed check with no findings is ok, including an empty result set.
func Project(snapshot Snapshot, check *QuickCheckResult) Health {
	path := snapshot.DBPath
	if path == "" {
		path = defaultDBPath
	}
	status, detail := summarizeQuickCheck(check)
	return Health{
		DBPath:           path,
		InitializedAt:    nullable(snapshot.InitializedAt),
		LastPragmaAt:     nullable(snapshot.LastPragmaAt),
		JournalMode:      nullable(snapshot.JournalMode),
		Synchronous:      snapshot.Synchronous,
		QuickCheck:       status,
		QuickCheckDetail: detail,
		LastError:        snapshot.LastError,
	}
}

func summarizeQuickCheck(check *QuickCheckResult) (string, []string) {
	detail := []string{}
	if check == nil {
		return "unavailable", detail
	}
	if check.Err != nil {
		message := check.Err.Error()
		if message == "" {
			message = "Error"
		}
		return "error", []string{message}
	}
	for _, row := range check.Rows {
		if row != "" {
			detail = append(detail, row)
		}
	}
	if len(detail) == 0 || (len(detail) == 1 && jsvalue.Lower(detail[0]) == "ok") {
		return "ok", []string{}
	}
	return "issues", detail
}

func nullable(value string) *string {
	if value == "" {
		return nil
	}
	return &value
}
