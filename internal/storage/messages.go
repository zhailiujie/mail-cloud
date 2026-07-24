package storage

import (
	"database/sql"
	"fmt"
	"strings"
	"time"
)

// InsertMessageWithOTPs stores a message and OTP candidates in one transaction.
// Returns message id and whether inserted (false if duplicate).
func (db *DB) InsertMessageWithOTPs(msg *Message, otps []OTPCandidate) (int64, bool, error) {
	var id int64
	var inserted bool
	err := db.WithWrite(func(tx *sql.Tx) error {
		res, err := tx.Exec(`INSERT OR IGNORE INTO messages(
			account_id, folder, uidvalidity, uid, message_id, from_addr, from_domain, to_addrs,
			subject_blob, body_blob, html_blob, body_truncated, parse_error, has_otp, attachment_meta,
			server_time, received_at, expires_at
		) VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
			msg.AccountID, msg.Folder, msg.UIDValidity, msg.UID, msg.MessageID, msg.FromAddr, msg.FromDomain, msg.ToAddrs,
			msg.SubjectBlob, msg.BodyBlob, msg.HTMLBlob, boolToInt(msg.BodyTruncated), boolToInt(msg.ParseError), boolToInt(msg.HasOTP), msg.AttachmentMeta,
			msg.ServerTime, msg.ReceivedAt, msg.ExpiresAt,
		)
		if err != nil {
			return err
		}
		n, _ := res.RowsAffected()
		if n == 0 {
			inserted = false
			return nil
		}
		inserted = true
		id, err = res.LastInsertId()
		if err != nil {
			return err
		}
		for _, o := range otps {
			if _, err := tx.Exec(`INSERT INTO otp_candidates(message_id, value_blob, kind, confidence, rule, created_at)
				VALUES(?,?,?,?,?,?)`, id, o.ValueBlob, o.Kind, o.Confidence, o.Rule, Now()); err != nil {
				return err
			}
		}
		return nil
	})
	return id, inserted, err
}

// ListOTPCandidates returns stored candidates grouped by message ID.
func (db *DB) ListOTPCandidates(messageIDs []int64) (map[int64][]OTPCandidate, error) {
	out := make(map[int64][]OTPCandidate, len(messageIDs))
	if len(messageIDs) == 0 {
		return out, nil
	}
	placeholders := make([]string, len(messageIDs))
	args := make([]any, len(messageIDs))
	for i, id := range messageIDs {
		placeholders[i] = "?"
		args[i] = id
	}
	rows, err := db.sql.Query(fmt.Sprintf(`SELECT message_id, value_blob, kind, confidence, rule
		FROM otp_candidates WHERE message_id IN (%s) ORDER BY id`, strings.Join(placeholders, ",")), args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var messageID int64
		var candidate OTPCandidate
		if err := rows.Scan(&messageID, &candidate.ValueBlob, &candidate.Kind, &candidate.Confidence, &candidate.Rule); err != nil {
			return nil, err
		}
		out[messageID] = append(out[messageID], candidate)
	}
	return out, rows.Err()
}

// ListMessages returns recent messages with optional filters.
func (db *DB) ListMessages(accountID int64, onlyOTP bool, limit, offset int) ([]Message, error) {
	if limit <= 0 {
		limit = 50
	}
	q := `SELECT m.id, m.account_id, m.folder, m.uidvalidity, m.uid, m.message_id, m.from_addr, m.from_domain, m.to_addrs,
		m.subject_blob, m.body_blob, m.body_truncated, m.parse_error, m.has_otp, m.attachment_meta,
		m.server_time, m.received_at, m.expires_at, a.email
		FROM messages m JOIN accounts a ON a.id=m.account_id WHERE 1=1`
	args := []any{}
	if accountID > 0 {
		q += ` AND m.account_id=?`
		args = append(args, accountID)
	}
	if onlyOTP {
		q += ` AND m.has_otp=1`
	}
	q += ` ORDER BY m.received_at DESC LIMIT ? OFFSET ?`
	args = append(args, limit, offset)

	rows, err := db.sql.Query(q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Message
	for rows.Next() {
		var m Message
		var trunc, pe, hotp int
		if err := rows.Scan(&m.ID, &m.AccountID, &m.Folder, &m.UIDValidity, &m.UID, &m.MessageID, &m.FromAddr, &m.FromDomain, &m.ToAddrs,
			&m.SubjectBlob, &m.BodyBlob, &trunc, &pe, &hotp, &m.AttachmentMeta,
			&m.ServerTime, &m.ReceivedAt, &m.ExpiresAt, &m.AccountEmail); err != nil {
			return nil, err
		}
		m.BodyTruncated = trunc != 0
		m.ParseError = pe != 0
		m.HasOTP = hotp != 0
		out = append(out, m)
	}
	return out, rows.Err()
}

// DeleteMessage removes a message and its OTP candidates.
func (db *DB) DeleteMessage(id int64) error {
	return db.WithWrite(func(tx *sql.Tx) error {
		_, err := tx.Exec(`DELETE FROM messages WHERE id=?`, id)
		return err
	})
}
func (db *DB) GetMessage(id int64) (*Message, error) {
	row := db.sql.QueryRow(`SELECT m.id, m.account_id, m.folder, m.uidvalidity, m.uid, m.message_id, m.from_addr, m.from_domain, m.to_addrs,
		m.subject_blob, m.body_blob, m.html_blob, m.body_truncated, m.parse_error, m.has_otp, m.attachment_meta,
		m.server_time, m.received_at, m.expires_at, a.email
		FROM messages m JOIN accounts a ON a.id=m.account_id WHERE m.id=?`, id)
	var m Message
	var trunc, pe, hotp int
	err := row.Scan(&m.ID, &m.AccountID, &m.Folder, &m.UIDValidity, &m.UID, &m.MessageID, &m.FromAddr, &m.FromDomain, &m.ToAddrs,
		&m.SubjectBlob, &m.BodyBlob, &m.HTMLBlob, &trunc, &pe, &hotp, &m.AttachmentMeta,
		&m.ServerTime, &m.ReceivedAt, &m.ExpiresAt, &m.AccountEmail)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	m.BodyTruncated = trunc != 0
	m.ParseError = pe != 0
	m.HasOTP = hotp != 0
	return &m, nil
}

// CleanupExpired deletes expired messages (cascade OTPs).
func (db *DB) CleanupExpired(batch int) (int64, error) {
	if batch <= 0 {
		batch = 200
	}
	var total int64
	err := db.WithWrite(func(tx *sql.Tx) error {
		res, err := tx.Exec(`DELETE FROM messages WHERE id IN (
			SELECT id FROM messages WHERE expires_at < ? LIMIT ?
		)`, Now(), batch)
		if err != nil {
			return err
		}
		total, _ = res.RowsAffected()
		// events older than 30 days
		cutoff := time.Now().UTC().Add(-30 * 24 * time.Hour).Format(time.RFC3339)
		_, _ = tx.Exec(`DELETE FROM system_events WHERE created_at < ?`, cutoff)
		return nil
	})
	return total, err
}
