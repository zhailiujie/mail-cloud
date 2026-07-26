package web

import (
	"database/sql"
	"net/http"
	"strconv"
	"strings"
	"time"

	"mail-cloud/internal/proxy"
	"mail-cloud/internal/storage"
)

func (s *Server) handleProxies(w http.ResponseWriter, r *http.Request) {
	// Proxy management now lives under Settings.
	http.Redirect(w, r, webPath("/settings#socks5"), http.StatusFound)
}

func (s *Server) handleProxyNew(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodPost {
		_ = r.ParseForm()
		p, errMsg := s.parseProxyForm(r, nil)
		if errMsg != "" {
			s.render(w, r, "proxy_form.html", pageData{"CSRF": s.csrf(r), "Error": errMsg, "Proxy": p, "IsNew": true})
			return
		}
		if pw := r.FormValue("password"); pw != "" {
			blob, err := s.deps.Secrets.EncryptString(pw)
			if err != nil {
				http.Error(w, err.Error(), 500)
				return
			}
			p.PasswordBlob = blob
		}
		if _, err := s.deps.DB.CreateProxyProfile(p); err != nil {
			s.render(w, r, "proxy_form.html", pageData{"CSRF": s.csrf(r), "Error": err.Error(), "Proxy": p, "IsNew": true})
			return
		}
		redirectFlash(w, r, "/settings#socks5", "代理已创建")
		return
	}
	s.render(w, r, "proxy_form.html", pageData{
		"CSRF":  s.csrf(r),
		"IsNew": true,
		"Proxy": &storage.ProxyProfile{Port: 1080},
	})
}

func (s *Server) handleProxyEdit(w http.ResponseWriter, r *http.Request) {
	id, _ := strconv.ParseInt(r.URL.Query().Get("id"), 10, 64)
	p, err := s.deps.DB.GetProxyProfile(id)
	if err != nil || p == nil {
		http.NotFound(w, r)
		return
	}
	if r.Method == http.MethodPost {
		_ = r.ParseForm()
		np, errMsg := s.parseProxyForm(r, p)
		if errMsg != "" {
			s.render(w, r, "proxy_form.html", pageData{"CSRF": s.csrf(r), "Error": errMsg, "Proxy": np})
			return
		}
		np.ID = p.ID
		if pw := r.FormValue("password"); pw != "" {
			blob, err := s.deps.Secrets.EncryptString(pw)
			if err != nil {
				http.Error(w, err.Error(), 500)
				return
			}
			np.PasswordBlob = blob
		} else {
			np.PasswordBlob = p.PasswordBlob
		}
		np.LastOKAt = p.LastOKAt
		np.LastLatencyMS = p.LastLatencyMS
		np.ConsecutiveFails = p.ConsecutiveFails
		np.LastError = p.LastError
		if err := s.deps.DB.UpdateProxyProfile(np); err != nil {
			s.render(w, r, "proxy_form.html", pageData{"CSRF": s.csrf(r), "Error": err.Error(), "Proxy": np})
			return
		}
		redirectFlash(w, r, "/settings#socks5", "代理已保存")
		return
	}
	s.render(w, r, "proxy_form.html", pageData{"CSRF": s.csrf(r), "Proxy": p})
}

func (s *Server) handleProxyDelete(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method", 405)
		return
	}
	_ = r.ParseForm()
	id, err := strconv.ParseInt(r.FormValue("id"), 10, 64)
	if err != nil || id <= 0 {
		redirectFlash(w, r, "/settings#socks5", "代理参数无效")
		return
	}
	if err := s.deps.DB.DeleteProxyProfile(id); err != nil {
		redirectFlash(w, r, "/settings#socks5", "删除代理失败："+err.Error())
		return
	}
	redirectFlash(w, r, "/settings#socks5", "代理已删除")
}

func (s *Server) handleProxyTest(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method", 405)
		return
	}
	_ = r.ParseForm()
	id, _ := strconv.ParseInt(r.FormValue("id"), 10, 64)
	p, err := s.deps.DB.GetProxyProfile(id)
	if err != nil || p == nil {
		http.NotFound(w, r)
		return
	}
	pw := ""
	if len(p.PasswordBlob) > 0 {
		pw, _ = s.deps.Secrets.DecryptString(p.PasswordBlob)
	}
	cfg := proxy.ProfileToConfig(p, pw)
	start := time.Now()
	// TCP to proxy first
	if err := cfg.TestTCP(8 * time.Second); err != nil {
		_ = s.deps.DB.MarkProxyFail(id, err.Error())
		_ = s.deps.DB.AddEvent("warn", "PROXY_TEST", &id, err.Error())
		redirectFlash(w, r, "/settings#socks5", "代理测试失败，请查看日志")
		return
	}
	// Try SOCKS5 dial to a public host (DNS remote) — optional second stage
	conn, err := cfg.Dial("tcp", "1.1.1.1:443", 12*time.Second)
	if err != nil {
		_ = s.deps.DB.MarkProxyFail(id, err.Error())
		_ = s.deps.DB.AddEvent("warn", "PROXY_TEST", &id, "socks: "+err.Error())
		redirectFlash(w, r, "/settings#socks5", "代理测试失败，请查看日志")
		return
	}
	_ = conn.Close()
	lat := time.Since(start).Milliseconds()
	_ = s.deps.DB.MarkProxyOK(id, lat)
	_ = s.deps.DB.AddEvent("info", "PROXY_TEST", &id, "ok")
	redirectFlash(w, r, "/settings#socks5", "代理测试成功")
}

func (s *Server) handleProxyGlobal(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method", 405)
		return
	}
	_ = r.ParseForm()
	id := strings.TrimSpace(r.FormValue("global_proxy_profile_id"))
	if id == "" {
		id = "0"
	}
	profileID, err := strconv.ParseInt(id, 10, 64)
	if err != nil || profileID < 0 {
		redirectFlash(w, r, "/settings#socks5", "默认代理参数无效")
		return
	}
	if profileID > 0 {
		profile, err := s.deps.DB.GetProxyProfile(profileID)
		if err != nil {
			redirectFlash(w, r, "/settings#socks5", "验证默认代理失败："+err.Error())
			return
		}
		if profile == nil {
			redirectFlash(w, r, "/settings#socks5", "所选默认代理不存在")
			return
		}
	}
	if err := s.deps.DB.SetSetting("global_proxy_profile_id", strconv.FormatInt(profileID, 10)); err != nil {
		redirectFlash(w, r, "/settings#socks5", "保存默认代理失败："+err.Error())
		return
	}
	redirectFlash(w, r, "/settings#socks5", "默认代理已保存")
}

func (s *Server) parseProxyForm(r *http.Request, existing *storage.ProxyProfile) (*storage.ProxyProfile, string) {
	name := strings.TrimSpace(r.FormValue("name"))
	host := strings.TrimSpace(r.FormValue("host"))
	port, _ := strconv.Atoi(r.FormValue("port"))
	// Always return a populated profile: the error paths re-render the form,
	// and the template dereferences .Proxy unconditionally.
	p := &storage.ProxyProfile{
		Name:     name,
		Host:     host,
		Port:     port,
		AuthUser: strings.TrimSpace(r.FormValue("auth_user")),
	}
	if existing != nil {
		p.ID = existing.ID
	}
	if name == "" {
		return p, "名称不能为空"
	}
	if host == "" {
		return p, "主机不能为空"
	}
	if port <= 0 || port > 65535 {
		return p, "端口无效"
	}
	return p, ""
}

func (s *Server) proxiesForForm() []storage.ProxyProfile {
	list, _ := s.deps.DB.ListProxyProfiles()
	return list
}

func nullProfileID(v string) sql.NullInt64 {
	id, _ := strconv.ParseInt(v, 10, 64)
	if id <= 0 {
		return sql.NullInt64{}
	}
	return sql.NullInt64{Int64: id, Valid: true}
}
