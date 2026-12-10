package iam

import (
	"database/sql"
	"fmt"
	"strings"
	"time"
)

const anonymousProviderAutomationOverrideKey = "anonymous_provider_automation.override"

func AnonymousProviderManaged(providerID string) (bool, error) {
	db, err := DB()
	if err != nil {
		return false, err
	}
	key := "anonymous_provider_automation.managed." + strings.TrimSpace(providerID)
	var count int
	err = db.QueryRow(`
SELECT COUNT(*) FROM control_metadata WHERE key=?
`, key).Scan(&count)
	return count > 0, err
}

func MarkAnonymousProviderManaged(providerID string) error {
	db, err := DB()
	if err != nil {
		return err
	}
	key := "anonymous_provider_automation.managed." + strings.TrimSpace(providerID)
	_, err = db.Exec(`
INSERT INTO control_metadata(key,value,updated_at) VALUES(?,?,?)
ON CONFLICT(key) DO UPDATE SET value=excluded.value,updated_at=excluded.updated_at`,
		key, "true", time.Now().Unix())
	return err
}

func ClearAnonymousProviderManaged(providerID string) error {
	db, err := DB()
	if err != nil {
		return err
	}
	key := "anonymous_provider_automation.managed." + strings.TrimSpace(providerID)
	_, err = db.Exec("DELETE FROM control_metadata WHERE key=?", key)
	return err
}

func AnonymousProviderAutomationOverride() (string, bool, error) {
	db, err := DB()
	if err != nil {
		return "", false, err
	}
	var value string
	err = db.QueryRow(
		"SELECT value FROM control_metadata WHERE key=?",
		anonymousProviderAutomationOverrideKey,
	).Scan(&value)
	if err == sql.ErrNoRows {
		return "", false, nil
	}
	if err != nil {
		return "", false, err
	}
	value = strings.ToLower(strings.TrimSpace(value))
	if value != "on" && value != "off" {
		return "", false, fmt.Errorf("invalid anonymous provider automation override")
	}
	return value, true, nil
}

func SetAnonymousProviderAutomationOverride(value string) error {
	value = strings.ToLower(strings.TrimSpace(value))
	db, err := DB()
	if err != nil {
		return err
	}
	if value == "inherit" {
		_, err = db.Exec("DELETE FROM control_metadata WHERE key=?", anonymousProviderAutomationOverrideKey)
		return err
	}
	if value != "on" && value != "off" {
		return fmt.Errorf("override must be one of inherit, on, or off")
	}
	_, err = db.Exec(`
INSERT INTO control_metadata(key,value,updated_at) VALUES(?,?,?)
ON CONFLICT(key) DO UPDATE SET value=excluded.value,updated_at=excluded.updated_at`,
		anonymousProviderAutomationOverrideKey, value, time.Now().Unix(),
	)
	return err
}

// ClaimAnonymousProviderCheck atomically limits automatic network checks across
// process restarts. A failed check still consumes the interval to avoid hammering
// a degraded public service.
func ClaimAnonymousProviderCheck(providerID string, now time.Time, interval time.Duration) (bool, error) {
	providerID = strings.TrimSpace(providerID)
	if providerID == "" || interval <= 0 {
		return false, fmt.Errorf("provider id and positive interval are required")
	}
	db, err := DB()
	if err != nil {
		return false, err
	}
	key := "anonymous_provider_automation.check." + providerID
	result, err := db.Exec(`
INSERT INTO control_metadata(key,value,updated_at) VALUES(?,?,?)
ON CONFLICT(key) DO UPDATE SET value=excluded.value,updated_at=excluded.updated_at
WHERE control_metadata.updated_at<=?`,
		key, "claimed", now.Unix(), now.Add(-interval).Unix(),
	)
	if err != nil {
		return false, err
	}
	changed, err := result.RowsAffected()
	return changed == 1, err
}

// ReleaseAnonymousProviderCheck drops a provider's daily check claim, so the
// next automation run may check it again. Only an interrupted check releases
// its claim; a check that completed, however it ended, keeps the claim for
// the interval, so a genuinely dead provider is not re-probed all day.
func ReleaseAnonymousProviderCheck(providerID string) error {
	providerID = strings.TrimSpace(providerID)
	if providerID == "" {
		return fmt.Errorf("provider id is required")
	}
	db, err := DB()
	if err != nil {
		return err
	}
	_, err = db.Exec(
		"DELETE FROM control_metadata WHERE key=?",
		"anonymous_provider_automation.check."+providerID,
	)
	return err
}

// MarkAnonymousProviderCheckInProgress records that a check of providerID
// started under generation, so a later process can tell a check that was
// interrupted — by a shutdown, a crash, or a killed process — from one that
// completed. Record clears the mark; only an interrupted check leaves it.
func MarkAnonymousProviderCheckInProgress(providerID string, generation int64) error {
	providerID = strings.TrimSpace(providerID)
	if providerID == "" || generation < 0 {
		return fmt.Errorf("provider id and non-negative generation are required")
	}
	db, err := DB()
	if err != nil {
		return err
	}
	key := "anonymous_provider_automation.check_in_progress." + providerID
	_, err = db.Exec(`
INSERT INTO control_metadata(key,value,updated_at) VALUES(?,?,?)
ON CONFLICT(key) DO UPDATE SET value=excluded.value,updated_at=excluded.updated_at`,
		key, fmt.Sprintf("%d", generation), time.Now().Unix())
	return err
}

// ClearAnonymousProviderCheckInProgress drops the interrupted-check mark for
// providerID. A check that completed calls this whether it verified models
// or recorded genuine failures.
func ClearAnonymousProviderCheckInProgress(providerID string) error {
	providerID = strings.TrimSpace(providerID)
	if providerID == "" {
		return fmt.Errorf("provider id is required")
	}
	db, err := DB()
	if err != nil {
		return err
	}
	_, err = db.Exec(
		"DELETE FROM control_metadata WHERE key=?",
		"anonymous_provider_automation.check_in_progress."+providerID,
	)
	return err
}

// AnonymousProviderCheckInProgress reports whether a check of providerID
// started and never completed.
func AnonymousProviderCheckInProgress(providerID string) (bool, error) {
	providerID = strings.TrimSpace(providerID)
	if providerID == "" {
		return false, fmt.Errorf("provider id is required")
	}
	db, err := DB()
	if err != nil {
		return false, err
	}
	var count int
	err = db.QueryRow(`
SELECT COUNT(*) FROM control_metadata WHERE key=?
`, "anonymous_provider_automation.check_in_progress."+providerID).Scan(&count)
	return count > 0, err
}
