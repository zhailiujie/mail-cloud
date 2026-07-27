package web

import (
	"context"
	"crypto/subtle"
	"database/sql"
	"embed"
	"encoding/json"
	"errors"
	"fmt"
	"html/template"
	"io/fs"
	"log/slog"
	"net/http"
	"net/mail"
	"strconv"
	"strings"
	"sync/atomic"
	"time"
	"unicode"

	"mail-cloud/internal/config"
	"mail-cloud/internal/message"
	"mail-cloud/internal/oauth"
	"mail-cloud/internal/otp"
	imapclient "mail-cloud/internal/protocol/imap"
	"mail-cloud/internal/provider"
	"mail-cloud/internal/proxy"
	"mail-cloud/internal/scheduler"
	"mail-cloud/internal/secrets"
	"mail-cloud/internal/storage"
)

//go:embed templates/* static/*
var assets embed.FS

const webBasePath = "/mail"

// Precomputed hot-path redirect targets.
const (
	pathSetup    = webBasePath + "/setup"
	pathLogin    = webBasePath + "/login"
	pathInbox    = webBasePath + "/inbox"
	pathAccounts = webBasePath + "/accounts"
)

func webPath(path string) string {
	if path == "" || path == "/" {
		return webBasePath + "/"
	}
	if path == webBasePath || strings.HasPrefix(path, webBasePath+"/") {
		return path
	}
	if strings.HasPrefix(path, "/") {
		return webBasePath + path
	}
	return webBasePath + "/" + path
}

// Deps wires web handlers.
type Deps struct {
	Cfg       config.Config
	DB        *storage.DB
	Secrets   *secrets.Manager
	Scheduler *scheduler.Scheduler
	Log       *slog.Logger
}

// Server is the HTTP console.
type Server struct {
	deps      Deps
	tpl       *template.Template
	loginL    *loginLimiter
	adminSeen atomic.Bool // caches AdminExists once it becomes true
}

// New creates the web server.
func New(d Deps) *Server {
	funcMap := template.FuncMap{
		"joinOTPs": func(otps []storage.OTPCandidate) string {
			var parts []string
			for _, o := range otps {
				if o.Value != "" {
					parts = append(parts, o.Value)
				}
			}
			return strings.Join(parts, ", ")
		},
		"add":        func(a, b int) int { return a + b },
		"join":       strings.Join,
		"statusText": accountStateText,
		"chinaTime":  formatChinaTime,
	}
	tpl := template.New("").Funcs(funcMap)
	tpl = template.Must(tpl.ParseFS(assets, "templates/*.html"))
	return &Server{deps: d, tpl: tpl, loginL: newLoginLimiter()}
}

var chinaStandardTime = time.FixedZone("CST", 8*60*60)

func formatChinaTime(value string) string {
	value = strings.TrimSpace(value)
	if value == "" {
		return "-"
	}
	for _, layout := range []string{time.RFC3339Nano, time.RFC3339, "2006-01-02 15:04:05"} {
		parsed, err := time.Parse(layout, value)
		if err == nil {
			return parsed.In(chinaStandardTime).Format("2006-01-02 15:04:05")
		}
	}
	return value
}

// Handler returns the root mux.
func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/healthz", s.handleHealthz)

	static, _ := fs.Sub(assets, "static")
	mux.Handle("/static/", http.StripPrefix("/static/", http.FileServer(http.FS(static))))

	mux.HandleFunc("/setup", s.handleSetup)
	mux.HandleFunc("/login", s.handleLogin)
	mux.HandleFunc("/logout", s.requireAuth(s.handleLogout))

	mux.HandleFunc("/", s.requireAuth(s.handleDashboard))
	mux.HandleFunc("/accounts", s.requireAuth(s.handleAccounts))
	mux.HandleFunc("/accounts/new", s.requireAuth(s.handleAccountNew))
	mux.HandleFunc("/accounts/edit", s.requireAuth(s.handleAccountEdit))
	mux.HandleFunc("/accounts/delete", s.requireAuth(s.handleAccountDelete))
	mux.HandleFunc("/accounts/refresh", s.requireAuth(s.handleAccountRefresh))
	mux.HandleFunc("/accounts/test", s.requireAuth(s.handleAccountTest))
	mux.HandleFunc("/accounts/oauth/microsoft/start", s.requireAuth(s.handleMicrosoftOAuthStart))
	mux.HandleFunc("/accounts/oauth/microsoft/poll", s.requireAuth(s.handleMicrosoftOAuthPoll))
	mux.HandleFunc("/accounts/toggle", s.requireAuth(s.handleAccountToggle))
	mux.HandleFunc("/inbox", s.requireAuth(s.handleInbox))
	mux.HandleFunc("/inbox/view", s.requireAuth(s.handleMessageView))
	mux.HandleFunc("/inbox/raw", s.requireAuth(s.handleMessageRaw))
	mux.HandleFunc("/inbox/attachments", s.requireAuth(s.handleMessageAttachments))
	mux.HandleFunc("/inbox/attachment", s.requireAuth(s.handleMessageAttachmentDownload))
	mux.HandleFunc("/inbox/refresh", s.requireAuth(s.handleInboxRefresh))
	mux.HandleFunc("/inbox/delete", s.requireAuth(s.handleMessageDelete))
	mux.HandleFunc("/settings", s.requireAuth(s.handleSettings))
	mux.HandleFunc("/settings/password", s.requireAuth(s.handleChangePassword))
	mux.HandleFunc("/events", s.requireAuth(s.handleEvents))
	mux.HandleFunc("/proxies", s.requireAuth(s.handleProxies))
	mux.HandleFunc("/proxies/new", s.requireAuth(s.handleProxyNew))
	mux.HandleFunc("/proxies/edit", s.requireAuth(s.handleProxyEdit))
	mux.HandleFunc("/proxies/delete", s.requireAuth(s.handleProxyDelete))
	mux.HandleFunc("/proxies/test", s.requireAuth(s.handleProxyTest))
	mux.HandleFunc("/proxies/global", s.requireAuth(s.handleProxyGlobal))

	root := http.NewServeMux()
	root.Handle(webBasePath+"/", http.StripPrefix(webBasePath, securityHeaders(mux)))
	root.HandleFunc(webBasePath, func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, webBasePath+"/", http.StatusTemporaryRedirect)
	})
	return root
}

func securityHeaders(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// All request bodies here are small forms; cap them so oversized
		// multipart posts cannot spool unbounded data to temp files.
		r.Body = http.MaxBytesReader(w, r.Body, 1<<20)
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("Referrer-Policy", "no-referrer")
		// The raw mail endpoint is intentionally framed by the same-origin message
		// page and supplies its own stricter CSP in handleMessageRaw.
		if r.URL.Path != "/inbox/raw" {
			w.Header().Set("X-Frame-Options", "DENY")
			w.Header().Set("Content-Security-Policy", "frame-ancestors 'none'")
		}
		next.ServeHTTP(w, r)
	})
}

func (s *Server) handleHealthz(w http.ResponseWriter, r *http.Request) {
	if err := s.deps.DB.Ping(r.Context()); err != nil {
		http.Error(w, "db unhealthy", http.StatusServiceUnavailable)
		return
	}
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	_, _ = w.Write([]byte("ok"))
}

type pageData map[string]any

func (s *Server) render(w http.ResponseWriter, r *http.Request, name string, data pageData) {
	if data == nil {
		data = pageData{}
	}
	data["AppName"] = "mail-cloud"
	activeSection := ""
	if strings.HasPrefix(r.URL.Path, "/accounts") {
		activeSection = "accounts"
	} else if strings.HasPrefix(r.URL.Path, "/events") {
		activeSection = "events"
	} else if strings.HasPrefix(r.URL.Path, "/settings") || strings.HasPrefix(r.URL.Path, "/proxies") {
		activeSection = "settings"
	}
	data["ActiveSection"] = activeSection
	if _, ok := data["SelectedAccountID"]; !ok {
		data["SelectedAccountID"] = int64(0)
	}
	if _, exists := data["SidebarAccounts"]; !exists && s.deps.DB != nil {
		if accounts, err := s.deps.DB.ListAccounts(); err == nil {
			data["SidebarAccounts"] = accounts
			data["HasSidebarAccounts"] = len(accounts) > 0
		}
	}
	if _, ok := data["Flash"]; !ok {
		data["Flash"] = takeFlash(w, r)
	}
	if flash, ok := data["Flash"].(string); ok && flash != "" {
		data["FlashError"] = flashIsError(flash)
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	if err := s.tpl.ExecuteTemplate(w, name, data); err != nil {
		s.deps.Log.Error("template", "err", err)
		http.Error(w, "template error", http.StatusInternalServerError)
	}
}

// adminExists reports whether the admin password is set, caching the result
// once it turns true (an admin never disappears at runtime).
func (s *Server) adminExists() (bool, error) {
	if s.adminSeen.Load() {
		return true, nil
	}
	ok, err := s.deps.DB.AdminExists()
	if err != nil {
		return false, err
	}
	if ok {
		s.adminSeen.Store(true)
	}
	return ok, nil
}

func (s *Server) requireAuth(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		ok, err := s.adminExists()
		if err != nil {
			http.Error(w, err.Error(), 500)
			return
		}
		if !ok {
			http.Redirect(w, r, pathSetup, http.StatusFound)
			return
		}
		sid := sessionID(r)
		if sid == "" {
			http.Redirect(w, r, pathLogin, http.StatusFound)
			return
		}
		csrf, valid, err := s.deps.DB.GetSession(sid)
		if err != nil || !valid {
			clearSession(w)
			http.Redirect(w, r, pathLogin, http.StatusFound)
			return
		}
		_ = s.deps.DB.TouchSession(sid, 12*time.Hour)
		if r.Method == http.MethodPost {
			// PostFormValue: a token in the URL query must not count (it would
			// end up in access logs); constant-time to match the setup flow.
			token := r.PostFormValue("csrf")
			if subtle.ConstantTimeCompare([]byte(token), []byte(csrf)) != 1 {
				http.Error(w, "invalid csrf token", http.StatusForbidden)
				return
			}
		}
		// stash csrf in context via header for handlers — use request clone pattern simply through form injection in templates
		r.Header.Set("X-CSRF-Token", csrf)
		next(w, r)
	}
}

func (s *Server) csrf(r *http.Request) string {
	return r.Header.Get("X-CSRF-Token")
}

func sessionID(r *http.Request) string {
	c, err := r.Cookie("mc_session")
	if err != nil {
		return ""
	}
	return c.Value
}

func setSession(w http.ResponseWriter, id string) {
	http.SetCookie(w, &http.Cookie{
		Name:     "mc_session",
		Value:    id,
		Path:     webBasePath,
		HttpOnly: true,
		SameSite: http.SameSiteLaxMode,
		MaxAge:   int((12 * time.Hour).Seconds()),
	})
}

func clearSession(w http.ResponseWriter) {
	for _, path := range []string{webBasePath, "/"} {
		http.SetCookie(w, &http.Cookie{Name: "mc_session", Value: "", Path: path, MaxAge: -1, HttpOnly: true})
	}
}

const setupCSRFCookie = "mc_setup_csrf"

func issueSetupCSRF(w http.ResponseWriter) (string, error) {
	token, err := secrets.RandomToken(16)
	if err != nil {
		return "", err
	}
	http.SetCookie(w, &http.Cookie{
		Name: setupCSRFCookie, Value: token, Path: pathSetup, MaxAge: 10 * 60,
		HttpOnly: true, SameSite: http.SameSiteStrictMode,
	})
	return token, nil
}

func validSetupCSRF(r *http.Request) bool {
	cookie, err := r.Cookie(setupCSRFCookie)
	if err != nil || cookie.Value == "" {
		return false
	}
	formToken := r.FormValue("setup_csrf")
	return len(formToken) == len(cookie.Value) &&
		subtle.ConstantTimeCompare([]byte(formToken), []byte(cookie.Value)) == 1
}

func clearSetupCSRF(w http.ResponseWriter) {
	http.SetCookie(w, &http.Cookie{
		Name: setupCSRFCookie, Value: "", Path: pathSetup, MaxAge: -1,
		HttpOnly: true, SameSite: http.SameSiteStrictMode,
	})
}

func (s *Server) handleSetup(w http.ResponseWriter, r *http.Request) {
	exists, err := s.adminExists()
	if err != nil {
		http.Error(w, "数据库暂时不可用", http.StatusInternalServerError)
		return
	}
	if exists {
		clearSetupCSRF(w)
		http.Redirect(w, r, pathLogin, http.StatusFound)
		return
	}
	if r.Method != http.MethodGet && r.Method != http.MethodPost {
		http.Error(w, "method", http.StatusMethodNotAllowed)
		return
	}
	if r.Method == http.MethodPost {
		_ = r.ParseForm()
		if !validSetupCSRF(r) {
			http.Error(w, "invalid setup csrf token", http.StatusForbidden)
			return
		}
		setupCSRF := r.FormValue("setup_csrf")
		p1 := r.FormValue("password")
		p2 := r.FormValue("password2")
		if len(p1) < 6 {
			s.render(w, r, "setup.html", pageData{"Error": "密码至少 6 位", "SetupCSRF": setupCSRF})
			return
		}
		if p1 != p2 {
			s.render(w, r, "setup.html", pageData{"Error": "两次密码不一致", "SetupCSRF": setupCSRF})
			return
		}
		hash, err := secrets.HashPassword(p1)
		if err != nil {
			http.Error(w, err.Error(), 500)
			return
		}
		if err := s.deps.DB.SetAdminPassword(hash); err != nil {
			http.Error(w, err.Error(), 500)
			return
		}
		s.adminSeen.Store(true)
		clearSetupCSRF(w)
		http.Redirect(w, r, pathLogin, http.StatusFound)
		return
	}
	setupCSRF, err := issueSetupCSRF(w)
	if err != nil {
		http.Error(w, "生成初始化令牌失败", http.StatusInternalServerError)
		return
	}
	s.render(w, r, "setup.html", pageData{"SetupCSRF": setupCSRF})
}

func (s *Server) handleLogin(w http.ResponseWriter, r *http.Request) {
	exists, err := s.adminExists()
	if err != nil {
		http.Error(w, "数据库暂时不可用", http.StatusInternalServerError)
		return
	}
	if !exists {
		http.Redirect(w, r, pathSetup, http.StatusFound)
		return
	}
	if r.Method == http.MethodPost {
		_ = r.ParseForm()
		if ok, wait := s.loginL.Allow(r); !ok {
			mins := int(wait.Minutes()) + 1
			s.render(w, r, "login.html", pageData{"Error": "登录尝试过多，请 " + strconv.Itoa(mins) + " 分钟后再试"})
			return
		}
		pass := r.FormValue("password")
		hash, err := s.deps.DB.GetAdminHash()
		if err != nil {
			http.Error(w, "数据库暂时不可用", http.StatusInternalServerError)
			return
		}
		if !secrets.VerifyPassword(pass, hash) {
			s.loginL.Fail(r)
			s.render(w, r, "login.html", pageData{"Error": "密码错误"})
			return
		}
		s.loginL.Success(r)
		sid, err := secrets.RandomToken(16)
		if err != nil {
			http.Error(w, err.Error(), 500)
			return
		}
		csrf, err := secrets.RandomToken(16)
		if err != nil {
			http.Error(w, err.Error(), 500)
			return
		}
		if err := s.deps.DB.CreateSession(sid, csrf, 12*time.Hour); err != nil {
			http.Error(w, err.Error(), 500)
			return
		}
		setSession(w, sid)
		http.Redirect(w, r, webPath("/"), http.StatusFound)
		return
	}
	s.render(w, r, "login.html", nil)
}

func (s *Server) handleLogout(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method", http.StatusMethodNotAllowed)
		return
	}
	if sid := sessionID(r); sid != "" {
		if err := s.deps.DB.DeleteSession(sid); err != nil {
			http.Error(w, "退出登录失败", http.StatusInternalServerError)
			return
		}
	}
	clearSession(w)
	http.Redirect(w, r, pathLogin, http.StatusFound)
}

func (s *Server) handleDashboard(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path != "/" {
		http.NotFound(w, r)
		return
	}
	http.Redirect(w, r, pathInbox, http.StatusFound)
}

func (s *Server) handleAccounts(w http.ResponseWriter, r *http.Request) {
	accs, err := s.deps.DB.ListAccounts()
	if err != nil {
		http.Error(w, err.Error(), 500)
		return
	}
	s.render(w, r, "accounts.html", pageData{
		"CSRF": s.csrf(r), "Accounts": accs, "SidebarAccounts": accs,
	})
}

func (s *Server) handleAccountNew(w http.ResponseWriter, r *http.Request) {
	presets := s.accountPresets()
	if r.Method == http.MethodPost {
		_ = r.ParseForm()
		a, secret, errMsg := s.parseAccountForm(r, nil)
		if errMsg != "" {
			s.renderAccountForm(w, r, a, true, presets, errMsg)
			return
		}
		if duplicate, err := s.deps.DB.GetAccountByEmail(a.Email); err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		} else if duplicate != nil {
			s.renderAccountForm(w, r, a, true, presets, "该邮箱账号已经存在")
			return
		}
		if a.AuthType == "oauth2" {
			state, stateErr := s.consumeOAuthFormState(r, a)
			if stateErr != nil {
				s.renderAccountForm(w, r, a, true, presets, stateErr.Error())
				return
			}
			a.SecretBlob = state.SecretBlob
		}
		if r.FormValue("submit_action") == "test" {
			credential := secret
			if a.AuthType == "oauth2" {
				var oauthErr error
				credential, oauthErr = s.oauthAccessToken(0, a.SecretBlob)
				if oauthErr != nil {
					s.renderAccountForm(w, r, a, true, presets, "连接测试失败：无法读取 OAuth 凭据")
					return
				}
			}
			if label, err := s.testAccountConnection(a, credential); err != nil {
				s.renderAccountForm(w, r, a, true, presets, "连接测试失败（"+label+"）："+err.Error())
				return
			}
		}
		if secret != "" {
			blob, err := s.deps.Secrets.EncryptString(secret)
			if err != nil {
				http.Error(w, err.Error(), 500)
				return
			}
			a.SecretBlob = blob
		}
		id, err := s.deps.DB.CreateAccount(a)
		if err != nil {
			s.renderAccountForm(w, r, a, true, presets, err.Error())
			return
		}
		if stateID := strings.TrimSpace(r.FormValue("oauth_state")); stateID != "" {
			_ = s.deps.DB.DeleteOAuthState(stateID, sessionID(r))
		}
		if a.Enabled {
			s.deps.Scheduler.EnqueueAccount(id, true)
		}
		if r.FormValue("submit_action") == "test" {
			redirectFlash(w, r, "/accounts", "连接成功，账号已保存")
		} else {
			http.Redirect(w, r, pathAccounts, http.StatusFound)
		}
		return
	}
	s.renderAccountForm(w, r, &storage.Account{ProxyMode: "inherit", Enabled: false}, true, presets, "")
}

func (s *Server) handleAccountEdit(w http.ResponseWriter, r *http.Request) {
	id, _ := strconv.ParseInt(r.URL.Query().Get("id"), 10, 64)
	acc, err := s.deps.DB.GetAccount(id)
	if err != nil || acc == nil {
		http.NotFound(w, r)
		return
	}
	presets := s.accountPresets()
	if r.Method == http.MethodPost {
		_ = r.ParseForm()
		a, secret, errMsg := s.parseAccountForm(r, acc)
		if errMsg != "" {
			s.renderAccountForm(w, r, a, false, presets, errMsg)
			return
		}
		if duplicate, err := s.deps.DB.GetAccountByEmail(a.Email); err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		} else if duplicate != nil && duplicate.ID != acc.ID {
			s.renderAccountForm(w, r, a, false, presets, "该邮箱账号已经存在")
			return
		}
		if a.AuthType == "oauth2" {
			if stateID := strings.TrimSpace(r.FormValue("oauth_state")); stateID != "" {
				state, stateErr := s.consumeOAuthFormState(r, a)
				if stateErr != nil {
					s.renderAccountForm(w, r, a, false, presets, stateErr.Error())
					return
				}
				a.SecretBlob = state.SecretBlob
			} else if acc.AuthType != "oauth2" || len(acc.SecretBlob) == 0 {
				s.renderAccountForm(w, r, a, false, presets, "请完成 Microsoft OAuth2 授权")
				return
			}
		} else if acc.AuthType == "oauth2" && secret == "" {
			s.renderAccountForm(w, r, a, false, presets, "切换认证方式时必须填写新的密码或授权码")
			return
		}
		if r.FormValue("submit_action") == "test" {
			password := secret
			if a.AuthType == "oauth2" {
				password, err = s.oauthAccessToken(acc.ID, a.SecretBlob)
			} else if password == "" {
				password, err = s.deps.Secrets.DecryptString(acc.SecretBlob)
			}
			if err != nil || password == "" {
				s.renderAccountForm(w, r, a, false, presets, "连接测试失败：无法解密现有凭据")
				return
			}
			if label, testErr := s.testAccountConnection(a, password); testErr != nil {
				s.renderAccountForm(w, r, a, false, presets, "连接测试失败（"+label+"）："+testErr.Error())
				return
			}
		}
		a.ID = acc.ID
		if secret != "" {
			blob, err := s.deps.Secrets.EncryptString(secret)
			if err != nil {
				http.Error(w, err.Error(), 500)
				return
			}
			a.SecretBlob = blob
		} else if a.AuthType == "oauth2" {
			if len(a.SecretBlob) == 0 {
				a.SecretBlob = acc.SecretBlob
			}
		} else {
			a.SecretBlob = acc.SecretBlob
		}
		mailboxChanged := !strings.EqualFold(a.Email, acc.Email) ||
			!strings.EqualFold(a.IMAPHost, acc.IMAPHost) || a.IMAPPort != acc.IMAPPort ||
			a.IMAPTLSMode != acc.IMAPTLSMode || a.Provider != acc.Provider
		connectionChanged := mailboxChanged || a.AuthType != acc.AuthType || secret != "" ||
			strings.TrimSpace(r.FormValue("oauth_state")) != "" || a.ProxyMode != acc.ProxyMode ||
			a.ProxyProfileID != acc.ProxyProfileID || a.Enabled != acc.Enabled ||
			r.FormValue("submit_action") == "test"
		if connectionChanged {
			a.State = "IDLE_LOCAL"
			if !a.Enabled {
				a.State = "DISABLED"
			}
			a.LastErrorCode = ""
			a.LastErrorMessage = ""
			a.NextPollAt = sql.NullString{}
			a.FailureCount = 0
		} else {
			// Preserve runtime fields for display-only edits.
			a.State = acc.State
			a.LastErrorCode = acc.LastErrorCode
			a.LastErrorMessage = acc.LastErrorMessage
			a.NextPollAt = acc.NextPollAt
			a.FailureCount = acc.FailureCount
		}
		a.LastSuccessAt = acc.LastSuccessAt
		a.LastMessageAt = acc.LastMessageAt
		if connectionChanged {
			s.deps.Scheduler.InvalidateAccount(a.ID)
		}
		if err := s.deps.DB.UpdateAccountAndResetCursors(a, mailboxChanged); err != nil {
			s.renderAccountForm(w, r, a, false, presets, err.Error())
			return
		}
		if stateID := strings.TrimSpace(r.FormValue("oauth_state")); stateID != "" {
			_ = s.deps.DB.DeleteOAuthState(stateID, sessionID(r))
		}
		if a.Enabled && connectionChanged {
			s.deps.Scheduler.EnqueueAccount(a.ID, true)
		}
		if r.FormValue("submit_action") == "test" {
			redirectFlash(w, r, "/accounts", "连接成功，账号已保存")
		} else {
			http.Redirect(w, r, pathAccounts, http.StatusFound)
		}
		return
	}
	s.renderAccountForm(w, r, acc, false, presets, "")
}

func (s *Server) parseAccountForm(r *http.Request, existing *storage.Account) (*storage.Account, string, string) {
	a := &storage.Account{ProxyMode: "inherit", Enabled: false}
	if existing != nil {
		copy := *existing
		a = &copy
	}
	email := strings.TrimSpace(r.FormValue("email"))
	parsed, err := mail.ParseAddress(email)
	if email == "" || err != nil || parsed.Address != email {
		return a, "", "邮箱地址无效，请填写完整邮箱地址"
	}
	prov := strings.ToLower(strings.TrimSpace(r.FormValue("provider")))
	p, ok := provider.Get(prov)
	if !ok {
		return a, "", "请选择邮箱供应商"
	}
	if !p.Available {
		return a, "", p.UnavailableReason
	}
	a.Email = email
	a.DisplayName = strings.TrimSpace(r.FormValue("display_name"))
	a.Provider = prov
	a.Enabled = r.FormValue("enabled") == "1"

	authType := strings.TrimSpace(r.FormValue("auth_type"))
	if authType == "" {
		authType = p.AuthType
	}
	if !p.SupportsAuth(authType) {
		return a, "", p.Name + "不支持当前认证方式，请按页面提示选择"
	}
	a.AuthType = authType
	if (prov == "microsoft" || prov == "hotmail") && authType == "oauth2" && strings.TrimSpace(s.deps.Cfg.MicrosoftClientID) == "" {
		return a, "", "Outlook 仅支持 OAuth2，请先在 config.toml 设置 microsoft_client_id"
	}

	imapPort := 0
	if raw := strings.TrimSpace(r.FormValue("imap_port")); raw != "" {
		var portErr error
		imapPort, portErr = strconv.Atoi(raw)
		if portErr != nil {
			return a, "", "IMAP 端口必须是有效数字"
		}
	}
	smtpPort := 0
	if raw := strings.TrimSpace(r.FormValue("smtp_port")); raw != "" {
		var portErr error
		smtpPort, portErr = strconv.Atoi(raw)
		if portErr != nil {
			return a, "", "SMTP 端口必须是有效数字"
		}
	}
	imapHost := strings.TrimSpace(r.FormValue("imap_host"))
	imapTLS := strings.ToLower(strings.TrimSpace(r.FormValue("imap_tls_mode")))
	smtpHost := strings.TrimSpace(r.FormValue("smtp_host"))
	smtpTLS := strings.ToLower(strings.TrimSpace(r.FormValue("smtp_tls_mode")))
	if existing != nil {
		if imapHost == "" {
			imapHost = existing.IMAPHost
		}
		if imapPort == 0 {
			imapPort = existing.IMAPPort
		}
		if imapTLS == "" {
			imapTLS = existing.IMAPTLSMode
		}
		if smtpHost == "" {
			smtpHost = existing.SMTPHost
		}
		if smtpPort == 0 {
			smtpPort = existing.SMTPPort
		}
		if smtpTLS == "" {
			smtpTLS = existing.SMTPTLSMode
		}
	}
	imapHost, imapPort, imapTLS, smtpHost, smtpPort, smtpTLS = provider.Apply(
		p,
		imapHost,
		imapPort,
		imapTLS,
		smtpHost,
		smtpPort,
		smtpTLS,
	)
	if p.RequiresIMAPHost && imapHost == "" {
		return a, "", "通用 IMAP 必须填写 IMAP 主机"
	}
	if strings.ContainsAny(imapHost, " \t\r\n") {
		return a, "", "IMAP 主机格式无效"
	}
	if imapPort < 1 || imapPort > 65535 {
		return a, "", "IMAP 端口必须在 1 到 65535 之间"
	}
	if imapTLS != "ssl" && imapTLS != "starttls" && imapTLS != "plain" {
		return a, "", "IMAP TLS 模式无效"
	}
	if smtpPort < 1 || smtpPort > 65535 {
		return a, "", "SMTP 端口必须在 1 到 65535 之间"
	}
	if smtpTLS != "ssl" && smtpTLS != "starttls" && smtpTLS != "plain" {
		return a, "", "SMTP TLS 模式无效"
	}
	proxyMode := r.FormValue("proxy_mode")
	if proxyMode == "" {
		proxyMode = "inherit"
	}
	if proxyMode != proxy.ModeInherit && proxyMode != proxy.ModeProfile && proxyMode != proxy.ModeDirect {
		return a, "", "代理策略无效"
	}
	var proxyID sql.NullInt64
	if proxyMode == "profile" {
		proxyID = nullProfileID(r.FormValue("proxy_profile_id"))
		if !proxyID.Valid {
			return a, "", "选择代理档案或改为继承/直连"
		}
		profile, profileErr := s.deps.DB.GetProxyProfile(proxyID.Int64)
		if profileErr != nil || profile == nil {
			return a, "", "选择的代理档案不存在"
		}
	}
	a.IMAPHost = imapHost
	a.IMAPPort = imapPort
	a.IMAPTLSMode = imapTLS
	a.SMTPHost = smtpHost
	a.SMTPPort = smtpPort
	a.SMTPTLSMode = smtpTLS
	a.ProxyMode = proxyMode
	a.ProxyProfileID = proxyID
	if a.FolderConfig == "" {
		a.FolderConfig = "{}"
	}
	a.State = "IDLE_LOCAL"
	secret := r.FormValue("secret")
	if existing == nil && secret == "" && authType != "oauth2" {
		return a, "", "请填写密码或授权码"
	}
	if secret != "" && authType == "app_password" {
		secret = strings.Map(func(r rune) rune {
			if unicode.IsSpace(r) {
				return -1
			}
			return r
		}, secret)
	}
	return a, secret, ""
}

func (s *Server) renderAccountForm(w http.ResponseWriter, r *http.Request, account *storage.Account, isNew bool, presets []provider.Preset, errMsg string) {
	s.render(w, r, "account_form.html", pageData{
		"CSRF": s.csrf(r), "Presets": presets, "Proxies": s.proxiesForForm(),
		"Error": errMsg, "Account": account, "IsNew": isNew,
		"OAuthState":         r.FormValue("oauth_state"),
		"HasOAuthCredential": account != nil && account.AuthType == "oauth2" && len(account.SecretBlob) > 0,
	})
}

func (s *Server) accountPresets() []provider.Preset {
	presets := provider.All()
	if strings.TrimSpace(s.deps.Cfg.MicrosoftClientID) == "" {
		for i := range presets {
			if presets[i].ID == "microsoft" || presets[i].ID == "hotmail" {
				presets[i].Available = false
				presets[i].UnavailableReason = "Outlook 仅支持 OAuth2，请先在 config.toml 配置 microsoft_client_id 后重启程序。"
			}
		}
	}
	return presets
}

func (s *Server) consumeOAuthFormState(r *http.Request, account *storage.Account) (*storage.OAuthState, error) {
	id := strings.TrimSpace(r.FormValue("oauth_state"))
	if id == "" {
		return nil, fmt.Errorf("请先完成 Microsoft OAuth2 授权")
	}
	state, err := s.deps.DB.ReadAuthorizedOAuthState(id, sessionID(r), "microsoft", account.Email)
	if err != nil {
		return nil, fmt.Errorf("OAuth2 授权状态无效或已过期: %w", err)
	}
	if state == nil {
		return nil, fmt.Errorf("OAuth2 授权状态不存在或已过期")
	}
	return state, nil
}

// oauthAccessToken returns a valid access token. When the refresh rotated the
// credential and the account already exists (accountID > 0), the new refresh
// token is persisted — otherwise it would age toward Microsoft's sliding
// 90-day expiry whenever background polling is disabled, and every web request
// would repeat the refresh round-trip.
func (s *Server) oauthAccessToken(accountID int64, blob []byte) (string, error) {
	plain, err := s.deps.Secrets.Decrypt(blob)
	if err != nil {
		return "", err
	}
	cred, err := oauth.DecodeCredential(plain)
	if err != nil {
		return "", err
	}
	fresh, changed, err := oauth.NewMicrosoftClient(s.deps.Cfg.MicrosoftClientID).RefreshIfNeeded(context.Background(), cred)
	if err != nil {
		return "", err
	}
	if changed && accountID > 0 {
		if encoded, encErr := oauth.EncodeCredential(fresh); encErr == nil {
			if blob, secErr := s.deps.Secrets.Encrypt(encoded); secErr == nil {
				if dbErr := s.deps.DB.UpdateAccountSecret(accountID, blob); dbErr != nil {
					s.deps.Log.Warn("persist refreshed oauth credential", "account", accountID, "err", dbErr)
				}
			}
		}
	}
	return fresh.AccessToken, nil
}

func writeJSON(w http.ResponseWriter, status int, value any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(value)
}

func (s *Server) handleMicrosoftOAuthStart(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"error": "method"})
		return
	}
	if strings.TrimSpace(s.deps.Cfg.MicrosoftClientID) == "" {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "未配置 microsoft_client_id"})
		return
	}
	_ = r.ParseForm()
	if r.FormValue("imap_ready") != "1" {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "请先登录 Outlook 网页版完成邮箱初始化、开启 IMAP，并勾选确认"})
		return
	}
	// Email is optional: when empty (new-account flow) the address is adopted
	// from the id_token after authorization; when set (re-auth of an existing
	// account) the authorized account must match it.
	email := strings.TrimSpace(r.FormValue("email"))
	if email != "" {
		parsed, err := mail.ParseAddress(email)
		if err != nil || parsed.Address != email {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": "邮箱地址无效"})
			return
		}
	}
	client := oauth.NewMicrosoftClient(s.deps.Cfg.MicrosoftClientID)
	device, err := client.StartDeviceAuthorization(r.Context())
	if err != nil {
		writeJSON(w, http.StatusBadGateway, map[string]any{"error": err.Error()})
		return
	}
	stateID, err := secrets.RandomToken(24)
	if err != nil {
		writeJSON(w, 500, map[string]any{"error": "生成授权状态失败"})
		return
	}
	blob, err := s.deps.Secrets.EncryptString(device.DeviceCode)
	if err != nil {
		writeJSON(w, 500, map[string]any{"error": "保存授权状态失败"})
		return
	}
	expires := time.Now().UTC().Add(device.ExpiresIn)
	if device.ExpiresIn <= 0 {
		expires = time.Now().UTC().Add(15 * time.Minute)
	}
	if err := s.deps.DB.CreateOAuthState(storage.OAuthState{ID: stateID, SessionID: sessionID(r), Provider: "microsoft", Email: email, SecretBlob: blob, IntervalSec: int(device.Interval / time.Second), ExpiresAt: expires.Format(time.RFC3339)}); err != nil {
		writeJSON(w, 500, map[string]any{"error": "保存授权状态失败"})
		return
	}
	writeJSON(w, 200, map[string]any{"state": stateID, "user_code": device.UserCode, "verification_uri": device.VerificationURI, "verification_uri_complete": device.VerificationURIComplete, "message": device.Message, "interval": int(device.Interval / time.Second), "expires_in": int(time.Until(expires) / time.Second)})
}

func (s *Server) handleMicrosoftOAuthPoll(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeJSON(w, 405, map[string]any{"error": "method"})
		return
	}
	id := strings.TrimSpace(r.URL.Query().Get("state"))
	if id == "" {
		writeJSON(w, 400, map[string]any{"error": "缺少授权状态"})
		return
	}
	state, err := s.deps.DB.GetOAuthState(id, sessionID(r))
	if err != nil || state == nil {
		writeJSON(w, 404, map[string]any{"error": "授权状态不存在或已过期"})
		return
	}
	if state.Status == "authorized" {
		writeJSON(w, 200, map[string]any{"status": "authorized"})
		return
	}
	if state.Status == "failed" {
		writeJSON(w, 200, map[string]any{"status": "failed", "error": state.ErrorMessage})
		return
	}
	if exp, e := time.Parse(time.RFC3339, state.ExpiresAt); e == nil && time.Now().UTC().After(exp) {
		_ = s.deps.DB.MarkOAuthStateFailed(id, "设备码已过期")
		writeJSON(w, 200, map[string]any{"status": "failed", "error": "设备码已过期"})
		return
	}
	if state.LastPollAt.Valid {
		if last, e := time.Parse(time.RFC3339, state.LastPollAt.String); e == nil && time.Since(last) < time.Duration(state.IntervalSec)*time.Second {
			writeJSON(w, 200, map[string]any{"status": "pending"})
			return
		}
	}
	plain, err := s.deps.Secrets.Decrypt(state.SecretBlob)
	if err != nil {
		writeJSON(w, 500, map[string]any{"error": "读取授权状态失败"})
		return
	}
	_ = s.deps.DB.TouchOAuthStatePoll(id, state.IntervalSec)
	cred, pollErr := oauth.NewMicrosoftClient(s.deps.Cfg.MicrosoftClientID).PollDeviceToken(r.Context(), string(plain))
	if errors.Is(pollErr, oauth.ErrAuthorizationPending) {
		writeJSON(w, 200, map[string]any{"status": "pending"})
		return
	}
	if errors.Is(pollErr, oauth.ErrSlowDown) {
		_ = s.deps.DB.TouchOAuthStatePoll(id, state.IntervalSec+5)
		writeJSON(w, 200, map[string]any{"status": "pending"})
		return
	}
	if pollErr != nil {
		_ = s.deps.DB.MarkOAuthStateFailed(id, pollErr.Error())
		writeJSON(w, 200, map[string]any{"status": "failed", "error": pollErr.Error()})
		return
	}
	authorizedEmail := strings.TrimSpace(cred.Email)
	expectedEmail := strings.TrimSpace(state.Email)
	if expectedEmail != "" && authorizedEmail != "" && !strings.EqualFold(authorizedEmail, expectedEmail) {
		msg := fmt.Sprintf("实际授权的微软账号是 %s，与该账号的邮箱 %s 不一致。请重新授权并在 Microsoft 页面选择正确的账号（可点击“使用其他账户”）", authorizedEmail, expectedEmail)
		_ = s.deps.DB.MarkOAuthStateFailed(id, msg)
		writeJSON(w, 200, map[string]any{"status": "failed", "error": msg})
		return
	}
	finalEmail := expectedEmail
	if finalEmail == "" {
		// Microsoft addresses are case-insensitive; normalize so duplicate
		// checks and future re-auth comparisons match the stored account.
		authorizedEmail = strings.ToLower(authorizedEmail)
		if parsed, addrErr := mail.ParseAddress(authorizedEmail); authorizedEmail == "" || addrErr != nil || parsed.Address != authorizedEmail {
			msg := "未能从 Microsoft 获取授权账号的有效邮箱地址，请重试"
			_ = s.deps.DB.MarkOAuthStateFailed(id, msg)
			writeJSON(w, 200, map[string]any{"status": "failed", "error": msg})
			return
		}
		if existing, dupErr := s.deps.DB.GetAccountByEmail(authorizedEmail); dupErr == nil && existing != nil {
			msg := fmt.Sprintf("授权的账号 %s 已经添加过了。如需添加其他账号，请重新授权并在 Microsoft 页面选择“使用其他账户”", authorizedEmail)
			_ = s.deps.DB.MarkOAuthStateFailed(id, msg)
			writeJSON(w, 200, map[string]any{"status": "failed", "error": msg})
			return
		}
		finalEmail = authorizedEmail
	}
	encoded, err := oauth.EncodeCredential(*cred)
	if err != nil {
		_ = s.deps.DB.MarkOAuthStateFailed(id, err.Error())
		writeJSON(w, 200, map[string]any{"status": "failed", "error": "OAuth 凭据无效"})
		return
	}
	secretBlob, err := s.deps.Secrets.Encrypt(encoded)
	if err != nil {
		writeJSON(w, 500, map[string]any{"error": "保存 OAuth 凭据失败"})
		return
	}
	if err := s.deps.DB.MarkOAuthStateAuthorized(id, secretBlob, finalEmail); err != nil {
		writeJSON(w, 500, map[string]any{"error": "保存 OAuth 凭据失败"})
		return
	}
	writeJSON(w, 200, map[string]any{"status": "authorized", "email": finalEmail})
}

func (s *Server) handleAccountDelete(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method", 405)
		return
	}
	_ = r.ParseForm()
	id, err := strconv.ParseInt(r.FormValue("id"), 10, 64)
	if err != nil || id <= 0 {
		redirectFlash(w, r, "/accounts", "账号参数无效")
		return
	}
	s.deps.Scheduler.InvalidateAccount(id)
	if err := s.deps.DB.DeleteAccount(id); err != nil {
		redirectFlash(w, r, "/accounts", "删除账号失败："+err.Error())
		return
	}
	redirectFlash(w, r, "/accounts", "账号已删除")
}

func (s *Server) handleAccountToggle(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method", 405)
		return
	}
	_ = r.ParseForm()
	id, _ := strconv.ParseInt(r.FormValue("id"), 10, 64)
	acc, err := s.deps.DB.GetAccount(id)
	if err != nil {
		redirectFlash(w, r, "/accounts", "读取账号失败："+err.Error())
		return
	}
	if acc == nil {
		http.NotFound(w, r)
		return
	}
	acc.Enabled = !acc.Enabled
	if !acc.Enabled {
		acc.State = "DISABLED"
	} else {
		acc.State = "IDLE_LOCAL"
	}
	s.deps.Scheduler.InvalidateAccount(acc.ID)
	if err := s.deps.DB.UpdateAccount(acc); err != nil {
		redirectFlash(w, r, "/accounts", "更新账号状态失败："+err.Error())
		return
	}
	if acc.Enabled {
		s.deps.Scheduler.EnqueueAccount(acc.ID, true)
	}
	redirectFlash(w, r, "/accounts", "账号状态已更新")
}

func (s *Server) handleAccountRefresh(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method", 405)
		return
	}
	_ = r.ParseForm()
	id, _ := strconv.ParseInt(r.FormValue("id"), 10, 64)
	s.deps.Scheduler.EnqueueAccount(id, true)
	redirectFlash(w, r, "/accounts", "已加入拉取队列（若正在拉取会在结束后再拉一次）")
}

func (s *Server) handleAccountTest(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method", 405)
		return
	}
	_ = r.ParseForm()
	id, _ := strconv.ParseInt(r.FormValue("id"), 10, 64)
	acc, err := s.deps.DB.GetAccount(id)
	if err != nil || acc == nil {
		http.NotFound(w, r)
		return
	}
	pass, err := "", error(nil)
	if acc.AuthType == "oauth2" {
		pass, err = s.oauthAccessToken(acc.ID, acc.SecretBlob)
	} else {
		pass, err = s.deps.Secrets.DecryptString(acc.SecretBlob)
	}
	if err != nil || pass == "" {
		_ = s.deps.DB.AddEvent("warn", "TEST_FAIL", &id, "无法解密凭据")
		redirectFlash(w, r, "/accounts", "测试失败：无法解密凭据")
		return
	}
	label, err := s.testAccountConnection(acc, pass)
	if err != nil {
		_ = s.deps.DB.AddEvent("warn", "TEST_FAIL", &id, label+": "+err.Error())
		redirectFlash(w, r, "/accounts", "测试失败（"+label+"）："+err.Error())
		return
	}
	_ = s.deps.DB.AddEvent("info", "TEST_OK", &id, "ok via "+label+" for "+acc.Email)
	redirectFlash(w, r, "/accounts", "连接成功（"+label+"）")
}

func (s *Server) testAccountConnection(acc *storage.Account, password string) (string, error) {
	resolved, err := (&proxy.Resolver{DB: s.deps.DB, Secrets: s.deps.Secrets}).Resolve(acc)
	if err != nil {
		if resolved.ProfileID > 0 {
			_ = s.deps.DB.MarkProxyFail(resolved.ProfileID, err.Error())
		}
		return "代理配置", err
	}
	err = imapclient.TestConnection(imapclient.AccountConn{
		Email: acc.Email, Password: password, Host: acc.IMAPHost, Port: acc.IMAPPort,
		AuthType: acc.AuthType, AccessToken: password,
		TLSMode: acc.IMAPTLSMode, Timeout: 30 * time.Second, Proxy: resolved.Config,
	})
	if err != nil {
		if resolved.ProfileID > 0 {
			_ = s.deps.DB.MarkProxyFail(resolved.ProfileID, err.Error())
		}
		return resolved.Label, err
	}
	if resolved.ProfileID > 0 {
		_ = s.deps.DB.MarkProxyOK(resolved.ProfileID, 0)
	}
	return resolved.Label, nil
}

func (s *Server) handleInbox(w http.ResponseWriter, r *http.Request) {
	accountID, _ := strconv.ParseInt(r.URL.Query().Get("account"), 10, 64)
	onlyOTP := r.URL.Query().Get("otp") == "1"
	page, _ := strconv.Atoi(r.URL.Query().Get("page"))
	if page < 1 {
		page = 1
	}
	accs, _ := s.deps.DB.ListAccounts()
	var selectedAccount *storage.Account
	if accountID > 0 {
		for i := range accs {
			if accs[i].ID == accountID {
				selectedAccount = &accs[i]
				break
			}
		}
		if selectedAccount == nil {
			accountID = 0
		}
	}
	// Auto-refresh once when landing on the first page (skip pagination/filter navigations
	// that carry a page param, to avoid re-queueing on every click).
	if page == 1 && r.URL.Query().Get("page") == "" {
		if accountID > 0 {
			s.deps.Scheduler.EnqueueAccount(accountID, false)
		} else {
			_, _ = s.deps.Scheduler.EnqueueAllEnabled(false)
		}
	}
	const pageSize = 50
	offset := (page - 1) * pageSize
	msgs, err := s.deps.DB.ListMessages(accountID, onlyOTP, pageSize+1, offset)
	if err != nil {
		http.Error(w, err.Error(), 500)
		return
	}
	hasNext := len(msgs) > pageSize
	if hasNext {
		msgs = msgs[:pageSize]
	}
	messageIDs := make([]int64, 0, len(msgs))
	for i := range msgs {
		messageIDs = append(messageIDs, msgs[i].ID)
	}
	otpByMessage, err := s.deps.DB.ListOTPCandidates(messageIDs)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	for i := range msgs {
		if len(msgs[i].SubjectBlob) > 0 {
			if subj, err := s.deps.Secrets.DecryptString(msgs[i].SubjectBlob); err == nil {
				msgs[i].Subject = message.DecodeMIMEWord(subj)
			}
		}
		for _, candidate := range otpByMessage[msgs[i].ID] {
			if value, decryptErr := s.deps.Secrets.DecryptString(candidate.ValueBlob); decryptErr == nil {
				candidate.Value = value
				msgs[i].OTPs = append(msgs[i].OTPs, candidate)
			}
		}
	}
	s.render(w, r, "inbox.html", pageData{
		"CSRF":              s.csrf(r),
		"Messages":          msgs,
		"Accounts":          accs,
		"SidebarAccounts":   accs,
		"HasAccounts":       len(accs) > 0,
		"AccountID":         accountID,
		"SelectedAccount":   selectedAccount,
		"SelectedAccountID": accountID,
		"OnlyOTP":           onlyOTP,
		"Page":              page,
		"HasNext":           hasNext,
		"HasPrev":           page > 1,
	})
}

func (s *Server) handleMessageView(w http.ResponseWriter, r *http.Request) {
	id, _ := strconv.ParseInt(r.URL.Query().Get("id"), 10, 64)
	msg, err := s.deps.DB.GetMessage(id)
	if err != nil || msg == nil {
		http.NotFound(w, r)
		return
	}
	if len(msg.SubjectBlob) > 0 {
		msg.Subject, _ = s.deps.Secrets.DecryptString(msg.SubjectBlob)
		msg.Subject = message.DecodeMIMEWord(msg.Subject)
	}
	if len(msg.BodyBlob) > 0 {
		msg.Body, _ = s.deps.Secrets.DecryptString(msg.BodyBlob)
		msg.Body = message.CleanText(msg.Body)
	}
	hasHTML := len(msg.HTMLBlob) > 0
	var otps []storage.OTPCandidate
	for _, candidate := range otp.Extract(msg.Subject, msg.Body) {
		otps = append(otps, storage.OTPCandidate{Value: candidate.Value, Kind: candidate.Kind, Confidence: candidate.Confidence, Rule: candidate.Rule})
	}
	msg.OTPs = otps
	attachmentsKnown, attachmentCount := attachmentMetaState(msg.AttachmentMeta)
	s.render(w, r, "message.html", pageData{
		"CSRF": s.csrf(r), "Message": msg, "HasHTML": hasHTML,
		"HasAttachments": attachmentCount > 0, "AttachmentsUnknown": !attachmentsKnown,
		"SelectedAccountID": msg.AccountID,
	})
}

func attachmentMetaState(raw string) (known bool, count int) {
	var summary struct {
		Known bool `json:"known"`
		Count int  `json:"count"`
	}
	if err := json.Unmarshal([]byte(raw), &summary); err != nil || summary.Count < 0 {
		return false, 0
	}
	return summary.Known, summary.Count
}

// handleMessageRaw serves sanitized HTML inside a sandboxed iframe. Remote
// images are displayed by default; scripts, forms and referrer data stay blocked.
func (s *Server) handleMessageRaw(w http.ResponseWriter, r *http.Request) {
	id, _ := strconv.ParseInt(r.URL.Query().Get("id"), 10, 64)
	msg, err := s.deps.DB.GetMessage(id)
	if err != nil || msg == nil {
		http.NotFound(w, r)
		return
	}
	if len(msg.HTMLBlob) == 0 {
		http.NotFound(w, r)
		return
	}
	raw, decErr := s.deps.Secrets.DecryptString(msg.HTMLBlob)
	if decErr != nil {
		http.Error(w, "decrypt error", http.StatusInternalServerError)
		return
	}
	safe := message.SanitizeHTML(raw, false)

	// Strict CSP: scripts/forms stay disabled while remote mail images can load.
	csp := "default-src 'none'; img-src 'self' data: https: http:; style-src 'unsafe-inline'; font-src data:; base-uri 'none'; form-action 'none'; frame-ancestors 'self'"
	w.Header().Set("Content-Security-Policy", csp)
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Referrer-Policy", "no-referrer")
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	_, _ = w.Write([]byte(safe))
}

func (s *Server) handleInboxRefresh(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method", 405)
		return
	}
	_ = r.ParseForm()
	accountID, _ := strconv.ParseInt(r.FormValue("account"), 10, 64)
	if accountID > 0 {
		s.deps.Scheduler.EnqueueAccount(accountID, true)
		redirectFlash(w, r, "/inbox?account="+strconv.FormatInt(accountID, 10), "已排队刷新该账号邮件")
		return
	}
	n, _ := s.deps.Scheduler.EnqueueAllEnabled(true)
	redirectFlash(w, r, "/inbox", "已排队刷新 "+strconv.Itoa(n)+" 个启用账号")
}

func (s *Server) handleSettings(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodPost {
		_ = r.ParseForm()
		keys := []string{
			"retention_days", "fetch_workers",
			"background_poll_interval_m", "fetch_timeout_sec", "max_messages_per_fetch",
			"initial_sync_max_messages", "body_max_bytes",
		}
		values := make(map[string]string, len(keys)+1)
		for _, k := range keys {
			if v := r.FormValue(k); v != "" {
				// clamp workers
				if k == "fetch_workers" {
					n, _ := strconv.Atoi(v)
					if n < 1 {
						v = "1"
					}
					if n > 8 {
						v = "8"
					}
				}
				if k == "background_poll_interval_m" {
					n, _ := strconv.Atoi(v)
					if n < 5 {
						v = "5"
					}
					if n > 60 {
						v = "60"
					}
				}
				values[k] = v
			}
		}
		// checkbox
		if r.FormValue("background_poll_enabled") == "1" {
			values["background_poll_enabled"] = "true"
		} else {
			values["background_poll_enabled"] = "false"
		}
		if err := s.deps.DB.SetSettings(values); err != nil {
			redirectFlash(w, r, "/settings", "保存设置失败："+err.Error())
			return
		}
		redirectFlash(w, r, "/settings", "设置已保存（并发数与后台轮询会立即对后续任务生效）")
		return
	}
	get := func(k string) string {
		v, _ := s.deps.DB.GetSetting(k)
		return v
	}
	proxyList, _ := s.deps.DB.ListProxyProfiles()
	s.render(w, r, "settings.html", pageData{
		"CSRF":     s.csrf(r),
		"Listen":   s.deps.Cfg.Listen,
		"Proxies":  proxyList,
		"GlobalID": s.deps.DB.ParseGlobalProxyID(),
		"Settings": map[string]string{
			"retention_days":             get("retention_days"),
			"fetch_workers":              get("fetch_workers"),
			"background_poll_enabled":    get("background_poll_enabled"),
			"background_poll_interval_m": get("background_poll_interval_m"),
			"fetch_timeout_sec":          get("fetch_timeout_sec"),
			"max_messages_per_fetch":     get("max_messages_per_fetch"),
			"initial_sync_max_messages":  get("initial_sync_max_messages"),
			"body_max_bytes":             get("body_max_bytes"),
		},
	})
}

func (s *Server) handleMessageDelete(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method", 405)
		return
	}
	_ = r.ParseForm()
	id, err := strconv.ParseInt(r.FormValue("id"), 10, 64)
	accountID, _ := strconv.ParseInt(r.FormValue("account"), 10, 64)
	target := "/inbox"
	if accountID > 0 {
		target += "?account=" + strconv.FormatInt(accountID, 10)
	}
	if err != nil || id <= 0 {
		redirectFlash(w, r, target, "邮件参数无效")
		return
	}
	if err := s.deps.DB.DeleteMessage(id); err != nil {
		redirectFlash(w, r, target, "删除邮件失败："+err.Error())
		return
	}
	redirectFlash(w, r, target, "邮件已删除")
}

func (s *Server) handleChangePassword(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method", 405)
		return
	}
	_ = r.ParseForm()
	oldPass := r.FormValue("old_password")
	newPass := r.FormValue("new_password")
	if len(newPass) < 6 {
		redirectFlash(w, r, "/settings", "新密码至少 6 位")
		return
	}
	hash, err := s.deps.DB.GetAdminHash()
	if err != nil || !secrets.VerifyPassword(oldPass, hash) {
		redirectFlash(w, r, "/settings", "当前密码错误")
		return
	}
	newHash, err := secrets.HashPassword(newPass)
	if err != nil {
		http.Error(w, err.Error(), 500)
		return
	}
	if err := s.deps.DB.SetAdminPassword(newHash); err != nil {
		http.Error(w, err.Error(), 500)
		return
	}
	redirectFlash(w, r, "/settings", "密码已修改")
}
func (s *Server) handleEvents(w http.ResponseWriter, r *http.Request) {
	events, err := s.deps.DB.ListEvents(100)
	if err != nil {
		http.Error(w, err.Error(), 500)
		return
	}
	s.render(w, r, "events.html", pageData{"CSRF": s.csrf(r), "Events": events})
}
