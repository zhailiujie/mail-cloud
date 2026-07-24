package web

import (
	"net/http"
	"net/url"
	"strings"
)

func flashIsError(msg string) bool {
	for _, marker := range []string{"失败", "错误", "无效", "不存在", "无法", "至少"} {
		if strings.Contains(msg, marker) {
			return true
		}
	}
	return false
}

func setFlash(w http.ResponseWriter, msg string) {
	http.SetCookie(w, &http.Cookie{
		Name:     "mc_flash",
		Value:    url.QueryEscape(msg),
		Path:     webBasePath,
		MaxAge:   60,
		HttpOnly: true,
		SameSite: http.SameSiteLaxMode,
	})
}

func takeFlash(w http.ResponseWriter, r *http.Request) string {
	c, err := r.Cookie("mc_flash")
	if err != nil || c.Value == "" {
		return ""
	}
	for _, path := range []string{webBasePath, "/"} {
		http.SetCookie(w, &http.Cookie{Name: "mc_flash", Value: "", Path: path, MaxAge: -1, HttpOnly: true})
	}
	msg, err := url.QueryUnescape(c.Value)
	if err != nil {
		return c.Value
	}
	return msg
}

func redirectFlash(w http.ResponseWriter, r *http.Request, path, msg string) {
	setFlash(w, msg)
	http.Redirect(w, r, webPath(path), http.StatusFound)
}
