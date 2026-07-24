package storage

import (
	"database/sql"
	"sort"
	"strconv"
	"strings"
	"time"
)

// Account is a mailbox account row.
type Account struct {
	ID               int64
	Email            string
	DisplayName      string
	Provider         string
	Enabled          bool
	AuthType         string
	SecretBlob       []byte
	IMAPHost         string
	IMAPPort         int
	IMAPTLSMode      string
	SMTPHost         string
	SMTPPort         int
	SMTPTLSMode      string
	ProxyMode        string
	ProxyProfileID   sql.NullInt64
	FolderConfig     string
	State            string
	LastErrorCode    string
	LastErrorMessage string
	LastSuccessAt    sql.NullString
	LastMessageAt    sql.NullString
	NextPollAt       sql.NullString
	FailureCount     int
	CreatedAt        string
	UpdatedAt        string
}

// Message is a stored email row (encrypted fields as blobs).
type Message struct {
	ID             int64
	AccountID      int64
	Folder         string
	UIDValidity    uint32
	UID            uint32
	MessageID      string
	FromAddr       string
	FromDomain     string
	ToAddrs        string
	SubjectBlob    []byte
	BodyBlob       []byte
	HTMLBlob       []byte
	BodyTruncated  bool
	ParseError     bool
	HasOTP         bool
	AttachmentMeta string
	ServerTime     sql.NullString
	ReceivedAt     string
	ExpiresAt      string
	// Decrypted for UI (not persisted).
	Subject string
	Body    string
	// Joined.
	AccountEmail string
	OTPs         []OTPCandidate
}

// OTPCandidate is an extracted code.
type OTPCandidate struct {
	ValueBlob  []byte
	Kind       string
	Confidence float64
	Rule       string
	Value      string // decrypted
}

// Cursor is a mailbox sync cursor.
type Cursor struct {
	AccountID   int64
	Folder      string
	UIDValidity uint32
	LastUID     uint32
	LastScanAt  sql.NullString
}

// Event is a system event.
type Event struct {
	ID        int64
	Level     string
	Code      string
	AccountID sql.NullInt64
	Message   string
	CreatedAt string
}

// Settings helpers.
func (db *DB) GetSetting(key string) (string, error) {
	var v string
	err := db.sql.QueryRow(`SELECT value FROM settings WHERE key=?`, key).Scan(&v)
	return v, err
}

func (db *DB) SetSetting(key, value string) error {
	return db.WithWrite(func(tx *sql.Tx) error {
		_, err := tx.Exec(`INSERT INTO settings(key,value) VALUES(?,?)
			ON CONFLICT(key) DO UPDATE SET value=excluded.value`, key, value)
		return err
	})
}

// SetSettings updates related settings atomically.
func (db *DB) SetSettings(values map[string]string) error {
	if len(values) == 0 {
		return nil
	}
	keys := make([]string, 0, len(values))
	for key := range values {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	return db.WithWrite(func(tx *sql.Tx) error {
		for _, key := range keys {
			if _, err := tx.Exec(`INSERT INTO settings(key,value) VALUES(?,?)
				ON CONFLICT(key) DO UPDATE SET value=excluded.value`, key, values[key]); err != nil {
				return err
			}
		}
		return nil
	})
}

func (db *DB) GetSettingInt(key string, def int) int {
	v, err := db.GetSetting(key)
	if err != nil {
		return def
	}
	n, err := strconv.Atoi(strings.TrimSpace(v))
	if err != nil {
		return def
	}
	return n
}

func (db *DB) GetSettingBool(key string, def bool) bool {
	v, err := db.GetSetting(key)
	if err != nil {
		return def
	}
	switch strings.ToLower(strings.TrimSpace(v)) {
	case "1", "true", "yes", "on":
		return true
	case "0", "false", "no", "off":
		return false
	default:
		return def
	}
}

// AdminExists reports whether admin password is set.
func (db *DB) AdminExists() (bool, error) {
	var n int
	err := db.sql.QueryRow(`SELECT COUNT(1) FROM admin WHERE id=1`).Scan(&n)
	return n > 0, err
}

// SetAdminPassword stores hashed password.
func (db *DB) SetAdminPassword(hash []byte) error {
	now := Now()
	return db.WithWrite(func(tx *sql.Tx) error {
		_, err := tx.Exec(`INSERT INTO admin(id, password_hash, created_at, updated_at) VALUES(1,?,?,?)
			ON CONFLICT(id) DO UPDATE SET password_hash=excluded.password_hash, updated_at=excluded.updated_at`,
			hash, now, now)
		return err
	})
}

// GetAdminHash returns password hash.
func (db *DB) GetAdminHash() ([]byte, error) {
	var h []byte
	err := db.sql.QueryRow(`SELECT password_hash FROM admin WHERE id=1`).Scan(&h)
	return h, err
}

// CreateSession inserts a session.
func (db *DB) CreateSession(id, csrf string, ttl time.Duration) error {
	now := time.Now().UTC()
	exp := now.Add(ttl)
	return db.WithWrite(func(tx *sql.Tx) error {
		_, err := tx.Exec(`INSERT INTO sessions(id, csrf_token, expires_at, last_seen_at) VALUES(?,?,?,?)`,
			id, csrf, exp.Format(time.RFC3339), now.Format(time.RFC3339))
		return err
	})
}

// GetSession returns csrf if session valid.
func (db *DB) GetSession(id string) (csrf string, ok bool, err error) {
	var exp string
	err = db.sql.QueryRow(`SELECT csrf_token, expires_at FROM sessions WHERE id=?`, id).Scan(&csrf, &exp)
	if err == sql.ErrNoRows {
		return "", false, nil
	}
	if err != nil {
		return "", false, err
	}
	t, err := time.Parse(time.RFC3339, exp)
	if err != nil || time.Now().UTC().After(t) {
		_ = db.DeleteSession(id)
		return "", false, nil
	}
	return csrf, true, nil
}

// TouchSession updates last_seen and optionally slides expiry.
func (db *DB) TouchSession(id string, ttl time.Duration) error {
	now := time.Now().UTC()
	return db.WithWrite(func(tx *sql.Tx) error {
		_, err := tx.Exec(`UPDATE sessions SET last_seen_at=?, expires_at=? WHERE id=?`,
			now.Format(time.RFC3339), now.Add(ttl).Format(time.RFC3339), id)
		return err
	})
}

// DeleteSession removes a session.
func (db *DB) DeleteSession(id string) error {
	return db.WithWrite(func(tx *sql.Tx) error {
		_, err := tx.Exec(`DELETE FROM sessions WHERE id=?`, id)
		return err
	})
}

// CleanupExpiredSessions removes abandoned expired sessions in bounded batches.
func (db *DB) CleanupExpiredSessions(batch int) (int64, error) {
	if batch <= 0 {
		batch = 200
	}
	var deleted int64
	err := db.WithWrite(func(tx *sql.Tx) error {
		res, err := tx.Exec(`DELETE FROM sessions WHERE id IN (
			SELECT id FROM sessions WHERE expires_at < ? LIMIT ?
		)`, Now(), batch)
		if err != nil {
			return err
		}
		deleted, err = res.RowsAffected()
		return err
	})
	return deleted, err
}

// AddEvent inserts a system event.
func (db *DB) AddEvent(level, code string, accountID *int64, message string) error {
	var aid sql.NullInt64
	if accountID != nil {
		aid = sql.NullInt64{Int64: *accountID, Valid: true}
	}
	return db.WithWrite(func(tx *sql.Tx) error {
		_, err := tx.Exec(`INSERT INTO system_events(level, code, account_id, message, created_at) VALUES(?,?,?,?,?)`,
			level, code, aid, message, Now())
		return err
	})
}

// ListEvents returns recent events.
func (db *DB) ListEvents(limit int) ([]Event, error) {
	rows, err := db.sql.Query(`SELECT id, level, code, account_id, message, created_at FROM system_events ORDER BY id DESC LIMIT ?`, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Event
	for rows.Next() {
		var e Event
		if err := rows.Scan(&e.ID, &e.Level, &e.Code, &e.AccountID, &e.Message, &e.CreatedAt); err != nil {
			return nil, err
		}
		out = append(out, e)
	}
	return out, rows.Err()
}
