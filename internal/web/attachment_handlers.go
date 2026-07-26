package web

import (
	"errors"
	"mime"
	"net/http"
	"path"
	"strconv"
	"strings"
	"time"

	imapclient "mail-cloud/internal/protocol/imap"
	"mail-cloud/internal/proxy"
	"mail-cloud/internal/storage"
)

func (s *Server) handleMessageAttachments(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "method", http.StatusMethodNotAllowed)
		return
	}
	messageID, err := strconv.ParseInt(r.URL.Query().Get("id"), 10, 64)
	if err != nil || messageID <= 0 {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "邮件参数无效"})
		return
	}
	msg, conn, err := s.attachmentSource(messageID)
	if err != nil {
		writeJSON(w, http.StatusBadGateway, map[string]any{"error": err.Error()})
		return
	}
	attachments, err := imapclient.ListAttachments(conn, msg.Folder, msg.UIDValidity, msg.UID)
	if err != nil {
		writeJSON(w, http.StatusBadGateway, map[string]any{"error": "读取附件列表失败：" + err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"attachments": attachments})
}

func (s *Server) handleMessageAttachmentDownload(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "method", http.StatusMethodNotAllowed)
		return
	}
	messageID, err := strconv.ParseInt(r.URL.Query().Get("id"), 10, 64)
	partID := strings.TrimSpace(r.URL.Query().Get("part"))
	if err != nil || messageID <= 0 || partID == "" {
		http.Error(w, "附件参数无效", http.StatusBadRequest)
		return
	}
	msg, conn, err := s.attachmentSource(messageID)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadGateway)
		return
	}
	info, data, err := imapclient.DownloadAttachment(conn, msg.Folder, msg.UIDValidity, msg.UID, partID)
	if err != nil {
		if errors.Is(err, imapclient.ErrAttachmentTooLarge) {
			http.Error(w, "附件超过 25 MB，未下载", http.StatusRequestEntityTooLarge)
			return
		}
		http.Error(w, "下载附件失败："+err.Error(), http.StatusBadGateway)
		return
	}
	filename := safeAttachmentFilename(info.Filename)
	contentType := info.ContentType
	if _, _, parseErr := mime.ParseMediaType(contentType); parseErr != nil {
		contentType = "application/octet-stream"
	}
	disposition := mime.FormatMediaType("attachment", map[string]string{"filename": filename})
	w.Header().Set("Content-Type", contentType)
	w.Header().Set("Content-Disposition", disposition)
	w.Header().Set("Content-Length", strconv.Itoa(len(data)))
	w.Header().Set("Cache-Control", "private, no-store")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(data)
}

func (s *Server) attachmentSource(messageID int64) (*storage.Message, imapclient.AccountConn, error) {
	msg, err := s.deps.DB.GetMessage(messageID)
	if err != nil {
		return nil, imapclient.AccountConn{}, errors.New("读取邮件失败")
	}
	if msg == nil {
		return nil, imapclient.AccountConn{}, errors.New("邮件不存在")
	}
	acc, err := s.deps.DB.GetAccount(msg.AccountID)
	if err != nil || acc == nil {
		return nil, imapclient.AccountConn{}, errors.New("邮箱账号不存在")
	}
	credential := ""
	if acc.AuthType == "oauth2" {
		credential, err = s.oauthAccessToken(acc.ID, acc.SecretBlob)
	} else {
		credential, err = s.deps.Secrets.DecryptString(acc.SecretBlob)
	}
	if err != nil || credential == "" {
		return nil, imapclient.AccountConn{}, errors.New("无法读取邮箱认证信息")
	}
	resolved, err := (&proxy.Resolver{DB: s.deps.DB, Secrets: s.deps.Secrets}).Resolve(acc)
	if err != nil {
		return nil, imapclient.AccountConn{}, errors.New("代理配置不可用：" + err.Error())
	}
	conn := imapclient.AccountConn{
		Email: acc.Email, Password: credential, AccessToken: credential,
		AuthType: acc.AuthType, Host: acc.IMAPHost, Port: acc.IMAPPort,
		TLSMode: acc.IMAPTLSMode, Timeout: 90 * time.Second, Proxy: resolved.Config,
	}
	return msg, conn, nil
}

func safeAttachmentFilename(filename string) string {
	filename = strings.ReplaceAll(strings.TrimSpace(filename), "\\", "/")
	filename = path.Base(filename)
	filename = strings.Map(func(r rune) rune {
		if r < 32 || r == 127 {
			return -1
		}
		return r
	}, filename)
	if filename == "" || filename == "." || filename == "/" {
		return "attachment"
	}
	return filename
}
