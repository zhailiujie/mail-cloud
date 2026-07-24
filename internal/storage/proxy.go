package storage

import (
	"database/sql"
	"strconv"
	"strings"
)

// ProxyProfile is a SOCKS5 profile row.
type ProxyProfile struct {
	ID               int64
	Name             string
	Host             string
	Port             int
	AuthUser         string
	PasswordBlob     []byte
	LastOKAt         sql.NullString
	LastLatencyMS    sql.NullInt64
	ConsecutiveFails int
	LastError        string
	CreatedAt        string
	UpdatedAt        string
}

// ListProxyProfiles returns all profiles.
func (db *DB) ListProxyProfiles() ([]ProxyProfile, error) {
	rows, err := db.sql.Query(`SELECT id, name, host, port, auth_user, password_blob,
		last_ok_at, last_latency_ms, consecutive_fails, last_error, created_at, updated_at
		FROM proxy_profiles ORDER BY name`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []ProxyProfile
	for rows.Next() {
		p, err := scanProxy(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *p)
	}
	return out, rows.Err()
}

// GetProxyProfile by id.
func (db *DB) GetProxyProfile(id int64) (*ProxyProfile, error) {
	row := db.sql.QueryRow(`SELECT id, name, host, port, auth_user, password_blob,
		last_ok_at, last_latency_ms, consecutive_fails, last_error, created_at, updated_at
		FROM proxy_profiles WHERE id=?`, id)
	p, err := scanProxy(row)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	return p, err
}

// CreateProxyProfile inserts a profile.
func (db *DB) CreateProxyProfile(p *ProxyProfile) (int64, error) {
	now := Now()
	var id int64
	err := db.WithWrite(func(tx *sql.Tx) error {
		res, err := tx.Exec(`INSERT INTO proxy_profiles(
			name, host, port, auth_user, password_blob,
			last_ok_at, last_latency_ms, consecutive_fails, last_error, created_at, updated_at
		) VALUES(?,?,?,?,?,?,?,?,?,?,?)`,
			p.Name, p.Host, p.Port, p.AuthUser, p.PasswordBlob,
			p.LastOKAt, p.LastLatencyMS, p.ConsecutiveFails, p.LastError, now, now)
		if err != nil {
			return err
		}
		id, err = res.LastInsertId()
		return err
	})
	return id, err
}

// UpdateProxyProfile updates a profile.
func (db *DB) UpdateProxyProfile(p *ProxyProfile) error {
	return db.WithWrite(func(tx *sql.Tx) error {
		_, err := tx.Exec(`UPDATE proxy_profiles SET
			name=?, host=?, port=?, auth_user=?, password_blob=?,
			last_ok_at=?, last_latency_ms=?, consecutive_fails=?, last_error=?, updated_at=?
			WHERE id=?`,
			p.Name, p.Host, p.Port, p.AuthUser, p.PasswordBlob,
			p.LastOKAt, p.LastLatencyMS, p.ConsecutiveFails, p.LastError, Now(), p.ID)
		return err
	})
}

// DeleteProxyProfile removes a profile and clears references.
func (db *DB) DeleteProxyProfile(id int64) error {
	return db.WithWrite(func(tx *sql.Tx) error {
		if _, err := tx.Exec(`UPDATE accounts SET proxy_profile_id=NULL, proxy_mode='inherit' WHERE proxy_profile_id=?`, id); err != nil {
			return err
		}
		if _, err := tx.Exec(`DELETE FROM provider_proxy_map WHERE proxy_profile_id=?`, id); err != nil {
			return err
		}
		// clear global if matches
		var g string
		if err := tx.QueryRow(`SELECT value FROM settings WHERE key='global_proxy_profile_id'`).Scan(&g); err != nil && err != sql.ErrNoRows {
			return err
		}
		if g == strconv.FormatInt(id, 10) {
			if _, err := tx.Exec(`UPDATE settings SET value='0' WHERE key='global_proxy_profile_id'`); err != nil {
				return err
			}
		}
		_, err := tx.Exec(`DELETE FROM proxy_profiles WHERE id=?`, id)
		return err
	})
}

// MarkProxyOK updates health on success.
func (db *DB) MarkProxyOK(id int64, latencyMS int64) error {
	return db.WithWrite(func(tx *sql.Tx) error {
		_, err := tx.Exec(`UPDATE proxy_profiles SET last_ok_at=?, last_latency_ms=?, consecutive_fails=0, last_error='', updated_at=? WHERE id=?`,
			Now(), latencyMS, Now(), id)
		return err
	})
}

// MarkProxyFail updates health on failure.
func (db *DB) MarkProxyFail(id int64, errMsg string) error {
	return db.WithWrite(func(tx *sql.Tx) error {
		_, err := tx.Exec(`UPDATE proxy_profiles SET consecutive_fails=consecutive_fails+1, last_error=?, updated_at=? WHERE id=?`,
			truncate(errMsg, 500), Now(), id)
		return err
	})
}

// GetProviderProxyID returns mapped profile for provider.
func (db *DB) GetProviderProxyID(provider string) (int64, bool, error) {
	var id sql.NullInt64
	err := db.sql.QueryRow(`SELECT proxy_profile_id FROM provider_proxy_map WHERE provider=?`, provider).Scan(&id)
	if err == sql.ErrNoRows {
		return 0, false, nil
	}
	if err != nil {
		return 0, false, err
	}
	if !id.Valid || id.Int64 <= 0 {
		return 0, false, nil
	}
	return id.Int64, true, nil
}

func scanProxy(row scannable) (*ProxyProfile, error) {
	var p ProxyProfile
	err := row.Scan(&p.ID, &p.Name, &p.Host, &p.Port, &p.AuthUser, &p.PasswordBlob,
		&p.LastOKAt, &p.LastLatencyMS, &p.ConsecutiveFails, &p.LastError, &p.CreatedAt, &p.UpdatedAt)
	if err != nil {
		return nil, err
	}
	return &p, nil
}

// ParseGlobalProxyID reads global proxy profile id from settings.
func (db *DB) ParseGlobalProxyID() int64 {
	v, err := db.GetSetting("global_proxy_profile_id")
	if err != nil {
		return 0
	}
	id, _ := strconv.ParseInt(strings.TrimSpace(v), 10, 64)
	return id
}
