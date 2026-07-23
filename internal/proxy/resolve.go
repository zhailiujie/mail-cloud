package proxy

import (
	"fmt"
	"strconv"
	"strings"

	"mail-cloud/internal/secrets"
	"mail-cloud/internal/storage"
)

// Mode values for account.proxy_mode.
const (
	ModeInherit = "inherit"
	ModeProfile = "profile"
	ModeDirect  = "direct"
)

// Resolved is the effective proxy for a connection.
type Resolved struct {
	Config    *Config // nil = direct
	Label     string
	ProfileID int64 // 0 if direct / none
}

// Resolver resolves effective SOCKS5 config for an account.
type Resolver struct {
	DB      *storage.DB
	Secrets *secrets.Manager
}

// Resolve returns effective proxy. Priority:
// account direct > account profile > provider map > global setting > direct.
func (r *Resolver) Resolve(acc *storage.Account) (Resolved, error) {
	if acc == nil {
		return Resolved{Label: "direct"}, nil
	}
	mode := strings.ToLower(strings.TrimSpace(acc.ProxyMode))
	if mode == "" {
		mode = ModeInherit
	}

	switch mode {
	case ModeDirect:
		return Resolved{Label: "direct"}, nil
	case ModeProfile:
		if !acc.ProxyProfileID.Valid {
			return Resolved{Label: "profile"}, fmt.Errorf("proxy mode=profile but no profile selected")
		}
		cfg, name, err := r.loadProfile(acc.ProxyProfileID.Int64)
		if err != nil {
			return Resolved{Label: name, ProfileID: acc.ProxyProfileID.Int64}, err
		}
		return Resolved{Config: cfg, Label: "profile:" + name, ProfileID: acc.ProxyProfileID.Int64}, nil
	case ModeInherit:
		if pid, ok, err := r.DB.GetProviderProxyID(acc.Provider); err != nil {
			return Resolved{Label: "inherit"}, err
		} else if ok {
			cfg, name, err := r.loadProfile(pid)
			if err != nil {
				return Resolved{Label: name, ProfileID: pid}, err
			}
			return Resolved{Config: cfg, Label: "provider:" + name, ProfileID: pid}, nil
		}
		gid, err := r.DB.GetSetting("global_proxy_profile_id")
		if err == nil && strings.TrimSpace(gid) != "" && gid != "0" {
			id, _ := strconv.ParseInt(strings.TrimSpace(gid), 10, 64)
			if id > 0 {
				cfg, name, err := r.loadProfile(id)
				if err != nil {
					return Resolved{Label: name, ProfileID: id}, err
				}
				return Resolved{Config: cfg, Label: "global:" + name, ProfileID: id}, nil
			}
		}
		return Resolved{Label: "direct"}, nil
	default:
		return Resolved{Label: mode}, fmt.Errorf("unknown proxy_mode %q", mode)
	}
}

func (r *Resolver) loadProfile(id int64) (*Config, string, error) {
	p, err := r.DB.GetProxyProfile(id)
	if err != nil {
		return nil, "", err
	}
	if p == nil {
		return nil, "", fmt.Errorf("proxy profile %d not found", id)
	}
	cfg := &Config{
		Host:     p.Host,
		Port:     p.Port,
		Username: p.AuthUser,
	}
	if len(p.PasswordBlob) > 0 && r.Secrets != nil {
		pw, err := r.Secrets.DecryptString(p.PasswordBlob)
		if err != nil {
			return nil, p.Name, fmt.Errorf("decrypt proxy password: %w", err)
		}
		cfg.Password = pw
	}
	return cfg, p.Name, nil
}

// ProfileToConfig builds Config from storage row.
func ProfileToConfig(p *storage.ProxyProfile, password string) Config {
	return Config{
		Host:     p.Host,
		Port:     p.Port,
		Username: p.AuthUser,
		Password: password,
	}
}
