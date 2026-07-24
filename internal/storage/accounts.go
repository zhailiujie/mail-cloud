package storage

import (
	"database/sql"
	"strings"
	"time"
)

// ListAccounts returns all accounts ordered by email.
func (db *DB) ListAccounts() ([]Account, error) {
	rows, err := db.sql.Query(`SELECT id, email, display_name, provider, enabled, auth_type, secret_blob,
		imap_host, imap_port, imap_tls_mode, smtp_host, smtp_port, smtp_tls_mode,
		proxy_mode, proxy_profile_id, folder_config, state, last_error_code, last_error_message,
		last_success_at, last_message_at, next_poll_at, failure_count, created_at, updated_at
		FROM accounts ORDER BY email`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return scanAccounts(rows)
}

// ListEnabledAccounts returns enabled accounts.
func (db *DB) ListEnabledAccounts() ([]Account, error) {
	rows, err := db.sql.Query(`SELECT id, email, display_name, provider, enabled, auth_type, secret_blob,
		imap_host, imap_port, imap_tls_mode, smtp_host, smtp_port, smtp_tls_mode,
		proxy_mode, proxy_profile_id, folder_config, state, last_error_code, last_error_message,
		last_success_at, last_message_at, next_poll_at, failure_count, created_at, updated_at
		FROM accounts WHERE enabled=1 ORDER BY id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return scanAccounts(rows)
}

// GetAccount by id.
func (db *DB) GetAccount(id int64) (*Account, error) {
	row := db.sql.QueryRow(`SELECT id, email, display_name, provider, enabled, auth_type, secret_blob,
		imap_host, imap_port, imap_tls_mode, smtp_host, smtp_port, smtp_tls_mode,
		proxy_mode, proxy_profile_id, folder_config, state, last_error_code, last_error_message,
		last_success_at, last_message_at, next_poll_at, failure_count, created_at, updated_at
		FROM accounts WHERE id=?`, id)
	a, err := scanAccount(row)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	return a, err
}

// GetAccountByEmail returns an account using the same case-insensitive
// comparison as the accounts.email unique constraint.
func (db *DB) GetAccountByEmail(email string) (*Account, error) {
	row := db.sql.QueryRow(`SELECT id, email, display_name, provider, enabled, auth_type, secret_blob,
		imap_host, imap_port, imap_tls_mode, smtp_host, smtp_port, smtp_tls_mode,
		proxy_mode, proxy_profile_id, folder_config, state, last_error_code, last_error_message,
		last_success_at, last_message_at, next_poll_at, failure_count, created_at, updated_at
		FROM accounts WHERE email=?`, strings.TrimSpace(email))
	a, err := scanAccount(row)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	return a, err
}

// CreateAccount inserts an account.
func (db *DB) CreateAccount(a *Account) (int64, error) {
	now := Now()
	a.CreatedAt = now
	a.UpdatedAt = now
	if a.State == "" {
		a.State = "IDLE_LOCAL"
	}
	var id int64
	err := db.WithWrite(func(tx *sql.Tx) error {
		res, err := tx.Exec(`INSERT INTO accounts(
			email, display_name, provider, enabled, auth_type, secret_blob,
			imap_host, imap_port, imap_tls_mode, smtp_host, smtp_port, smtp_tls_mode,
			proxy_mode, proxy_profile_id, folder_config, state, last_error_code, last_error_message,
			last_success_at, last_message_at, next_poll_at, failure_count, created_at, updated_at
		) VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
			strings.TrimSpace(a.Email), a.DisplayName, a.Provider, boolToInt(a.Enabled), a.AuthType, a.SecretBlob,
			a.IMAPHost, a.IMAPPort, a.IMAPTLSMode, a.SMTPHost, a.SMTPPort, a.SMTPTLSMode,
			a.ProxyMode, a.ProxyProfileID, a.FolderConfig, a.State, a.LastErrorCode, a.LastErrorMessage,
			a.LastSuccessAt, a.LastMessageAt, a.NextPollAt, a.FailureCount, a.CreatedAt, a.UpdatedAt,
		)
		if err != nil {
			return err
		}
		id, err = res.LastInsertId()
		return err
	})
	return id, err
}

// UpdateAccount updates editable fields.
func (db *DB) UpdateAccount(a *Account) error {
	return db.UpdateAccountAndResetCursors(a, false)
}

// UpdateAccountAndResetCursors updates account configuration and optionally
// invalidates mailbox cursors in the same transaction.
func (db *DB) UpdateAccountAndResetCursors(a *Account, resetCursors bool) error {
	a.UpdatedAt = Now()
	return db.WithWrite(func(tx *sql.Tx) error {
		_, err := tx.Exec(`UPDATE accounts SET
			email=?, display_name=?, provider=?, enabled=?, auth_type=?, secret_blob=?,
			imap_host=?, imap_port=?, imap_tls_mode=?, smtp_host=?, smtp_port=?, smtp_tls_mode=?,
			proxy_mode=?, proxy_profile_id=?, folder_config=?, state=?, last_error_code=?, last_error_message=?,
			last_success_at=?, last_message_at=?, next_poll_at=?, failure_count=?, updated_at=?
			WHERE id=?`,
			strings.TrimSpace(a.Email), a.DisplayName, a.Provider, boolToInt(a.Enabled), a.AuthType, a.SecretBlob,
			a.IMAPHost, a.IMAPPort, a.IMAPTLSMode, a.SMTPHost, a.SMTPPort, a.SMTPTLSMode,
			a.ProxyMode, a.ProxyProfileID, a.FolderConfig, a.State, a.LastErrorCode, a.LastErrorMessage,
			a.LastSuccessAt, a.LastMessageAt, a.NextPollAt, a.FailureCount, a.UpdatedAt, a.ID,
		)
		if err != nil {
			return err
		}
		if resetCursors {
			_, err = tx.Exec(`DELETE FROM mailbox_cursors WHERE account_id=?`, a.ID)
		}
		return err
	})
}

// UpdateAccountState updates state and error fields lightly.
func (db *DB) UpdateAccountState(id int64, state, errCode, errMsg string) error {
	return db.WithWrite(func(tx *sql.Tx) error {
		_, err := tx.Exec(`UPDATE accounts SET state=?, last_error_code=?, last_error_message=?, updated_at=? WHERE id=?`,
			state, errCode, truncate(errMsg, 500), Now(), id)
		return err
	})
}

// MarkAccountFetchFailure records a bounded retry time for a temporary failure.
func (db *DB) MarkAccountFetchFailure(id int64, state, errCode, errMsg string, nextPoll time.Time) error {
	return db.WithWrite(func(tx *sql.Tx) error {
		_, err := tx.Exec(`UPDATE accounts SET state=?, last_error_code=?, last_error_message=?,
			failure_count=failure_count+1, next_poll_at=?, updated_at=? WHERE id=?`,
			state, errCode, truncate(errMsg, 500), nextPoll.UTC().Format(time.RFC3339), Now(), id)
		return err
	})
}

// UpdateAccountSecret atomically replaces encrypted authentication material.
func (db *DB) UpdateAccountSecret(id int64, secretBlob []byte) error {
	return db.WithWrite(func(tx *sql.Tx) error {
		_, err := tx.Exec(`UPDATE accounts SET secret_blob=?, updated_at=? WHERE id=?`, secretBlob, Now(), id)
		return err
	})
}

// MarkAccountFetchSuccess updates success timestamps.
func (db *DB) MarkAccountFetchSuccess(id int64, gotMessage bool, nextPoll time.Time) error {
	return db.WithWrite(func(tx *sql.Tx) error {
		now := Now()
		if gotMessage {
			_, err := tx.Exec(`UPDATE accounts SET state='IDLE_LOCAL', last_error_code='', last_error_message='',
				last_success_at=?, last_message_at=?, next_poll_at=?, failure_count=0, updated_at=? WHERE id=?`,
				now, now, nextPoll.UTC().Format(time.RFC3339), now, id)
			return err
		}
		_, err := tx.Exec(`UPDATE accounts SET state='IDLE_LOCAL', last_error_code='', last_error_message='',
			last_success_at=?, next_poll_at=?, failure_count=0, updated_at=? WHERE id=?`,
			now, nextPoll.UTC().Format(time.RFC3339), now, id)
		return err
	})
}

// DeleteAccount removes account and cascaded rows.
func (db *DB) DeleteAccount(id int64) error {
	return db.WithWrite(func(tx *sql.Tx) error {
		_, err := tx.Exec(`DELETE FROM accounts WHERE id=?`, id)
		return err
	})
}

// GetCursor returns mailbox cursor.
func (db *DB) GetCursor(accountID int64, folder string) (*Cursor, error) {
	row := db.sql.QueryRow(`SELECT account_id, folder, uidvalidity, last_uid, last_scan_at FROM mailbox_cursors WHERE account_id=? AND folder=?`,
		accountID, folder)
	var c Cursor
	err := row.Scan(&c.AccountID, &c.Folder, &c.UIDValidity, &c.LastUID, &c.LastScanAt)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &c, nil
}

// UpsertCursor saves cursor.
func (db *DB) UpsertCursor(c Cursor) error {
	return db.WithWrite(func(tx *sql.Tx) error {
		_, err := tx.Exec(`INSERT INTO mailbox_cursors(account_id, folder, uidvalidity, last_uid, last_scan_at)
			VALUES(?,?,?,?,?)
			ON CONFLICT(account_id, folder) DO UPDATE SET
			uidvalidity=excluded.uidvalidity, last_uid=excluded.last_uid, last_scan_at=excluded.last_scan_at`,
			c.AccountID, c.Folder, c.UIDValidity, c.LastUID, Now())
		return err
	})
}

func scanAccounts(rows *sql.Rows) ([]Account, error) {
	var out []Account
	for rows.Next() {
		a, err := scanAccount(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *a)
	}
	return out, rows.Err()
}

type scannable interface {
	Scan(dest ...any) error
}

func scanAccount(row scannable) (*Account, error) {
	var a Account
	var enabled int
	err := row.Scan(&a.ID, &a.Email, &a.DisplayName, &a.Provider, &enabled, &a.AuthType, &a.SecretBlob,
		&a.IMAPHost, &a.IMAPPort, &a.IMAPTLSMode, &a.SMTPHost, &a.SMTPPort, &a.SMTPTLSMode,
		&a.ProxyMode, &a.ProxyProfileID, &a.FolderConfig, &a.State, &a.LastErrorCode, &a.LastErrorMessage,
		&a.LastSuccessAt, &a.LastMessageAt, &a.NextPollAt, &a.FailureCount, &a.CreatedAt, &a.UpdatedAt)
	if err != nil {
		return nil, err
	}
	a.Enabled = enabled != 0
	return &a, nil
}

func boolToInt(b bool) int {
	if b {
		return 1
	}
	return 0
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n]
}
