package storage

import (
	"database/sql"
	"errors"
	"time"
)

// OAuthState persists a short-lived Microsoft device authorization.
type OAuthState struct {
	ID           string
	SessionID    string
	Provider     string
	Email        string
	SecretBlob   []byte
	Status       string
	ErrorMessage string
	IntervalSec  int
	LastPollAt   sql.NullString
	ExpiresAt    string
	CreatedAt    string
	UpdatedAt    string
}

func (db *DB) CreateOAuthState(state OAuthState) error {
	if state.IntervalSec < 1 {
		state.IntervalSec = 5
	}
	now := Now()
	return db.WithWrite(func(tx *sql.Tx) error {
		_, err := tx.Exec(`INSERT INTO oauth_states(
			id, session_id, provider, email, secret_blob, status, error_message,
			interval_sec, last_poll_at, expires_at, created_at, updated_at
		) VALUES(?,?,?,?,?,'pending','',?,?,?, ?,?)`,
			state.ID, state.SessionID, state.Provider, state.Email, state.SecretBlob,
			state.IntervalSec, state.LastPollAt, state.ExpiresAt, now, now)
		return err
	})
}

func (db *DB) GetOAuthState(id, sessionID string) (*OAuthState, error) {
	row := db.sql.QueryRow(`SELECT id, session_id, provider, email, secret_blob, status,
		error_message, interval_sec, last_poll_at, expires_at, created_at, updated_at
		FROM oauth_states WHERE id=? AND session_id=?`, id, sessionID)
	return scanOAuthState(row)
}

func (db *DB) TouchOAuthStatePoll(id string, intervalSec int) error {
	if intervalSec < 1 {
		intervalSec = 5
	}
	return db.WithWrite(func(tx *sql.Tx) error {
		_, err := tx.Exec(`UPDATE oauth_states SET last_poll_at=?, interval_sec=?, updated_at=? WHERE id=?`,
			Now(), intervalSec, Now(), id)
		return err
	})
}

// MarkOAuthStateAuthorized stores the credential and the mailbox address the
// authorization actually belongs to (extracted from the id_token), so account
// creation can adopt it without the user typing an email upfront.
func (db *DB) MarkOAuthStateAuthorized(id string, secretBlob []byte, email string) error {
	return db.WithWrite(func(tx *sql.Tx) error {
		_, err := tx.Exec(`UPDATE oauth_states SET secret_blob=?, email=?, status='authorized', error_message='', updated_at=? WHERE id=?`,
			secretBlob, email, Now(), id)
		return err
	})
}

func (db *DB) MarkOAuthStateFailed(id, message string) error {
	return db.WithWrite(func(tx *sql.Tx) error {
		_, err := tx.Exec(`UPDATE oauth_states SET status='failed', error_message=?, updated_at=? WHERE id=?`,
			truncate(message, 500), Now(), id)
		return err
	})
}

// ReadAuthorizedOAuthState validates an OAuth result without consuming it.
// Callers delete it only after the account change has been committed.
func (db *DB) ReadAuthorizedOAuthState(id, sessionID, provider, email string) (*OAuthState, error) {
	row := db.sql.QueryRow(`SELECT id, session_id, provider, email, secret_blob, status,
		error_message, interval_sec, last_poll_at, expires_at, created_at, updated_at
		FROM oauth_states WHERE id=? AND session_id=? AND provider=? AND email=?`,
		id, sessionID, provider, email)
	state, err := scanOAuthState(row)
	if err != nil || state == nil {
		return state, err
	}
	if state.Status != "authorized" {
		return nil, errors.New("OAuth authorization is not complete")
	}
	if expires, err := time.Parse(time.RFC3339, state.ExpiresAt); err != nil || time.Now().UTC().After(expires) {
		return nil, errors.New("OAuth authorization has expired")
	}
	return state, nil
}

func (db *DB) DeleteOAuthState(id, sessionID string) error {
	return db.WithWrite(func(tx *sql.Tx) error {
		_, err := tx.Exec(`DELETE FROM oauth_states WHERE id=? AND session_id=?`, id, sessionID)
		return err
	})
}

func (db *DB) CleanupOAuthStates() error {
	cutoff := time.Now().UTC().Format(time.RFC3339)
	return db.WithWrite(func(tx *sql.Tx) error {
		_, err := tx.Exec(`DELETE FROM oauth_states WHERE expires_at < ?`, cutoff)
		return err
	})
}

func scanOAuthState(row scannable) (*OAuthState, error) {
	var state OAuthState
	err := row.Scan(&state.ID, &state.SessionID, &state.Provider, &state.Email, &state.SecretBlob,
		&state.Status, &state.ErrorMessage, &state.IntervalSec, &state.LastPollAt,
		&state.ExpiresAt, &state.CreatedAt, &state.UpdatedAt)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &state, nil
}
