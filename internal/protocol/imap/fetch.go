package imapclient

import (
	"context"
	"crypto/tls"
	"fmt"
	"io"
	"net"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/emersion/go-imap/v2"
	"github.com/emersion/go-imap/v2/imapclient"
	gomessage "github.com/emersion/go-message"
	"github.com/emersion/go-message/mail"
	"golang.org/x/net/html/charset"

	"mail-cloud/internal/message"
	"mail-cloud/internal/proxy"
)

// AccountConn describes how to connect.
type AccountConn struct {
	Email       string
	Password    string
	AuthType    string
	AccessToken string
	Host        string
	Port        int
	TLSMode     string // ssl | starttls | plain
	Timeout     time.Duration
	// Proxy nil = direct connection.
	Proxy *proxy.Config
}

// FetchedMessage is a raw fetched message for storage.
type FetchedMessage struct {
	UID         uint32
	UIDValidity uint32
	Folder      string
	MessageID   string
	From        string
	To          string
	Subject     string
	ServerTime  time.Time
	TextBody    string
	HTMLBody    string
	Truncated   bool
	ParseError  bool
	// AttachmentMeta is a non-sensitive summary such as
	// {"known":true,"count":1}; attachment bytes and filenames are not stored.
	AttachmentMeta string
}

// FetchResult is the outcome of one short session.
type FetchResult struct {
	Messages       []FetchedMessage
	UIDValidity    uint32
	ResetCursor    bool
	EmptyCursorUID uint32 // safe baseline when an initial/reset scan returns no messages
	HasMore        bool   // another bounded batch is immediately available
}

// FetchNew connects, pulls UIDs > lastUID (or initial window), disconnects.
func FetchNew(conn AccountConn, folder string, uidValidity uint32, lastUID uint32, initial bool, initialMax int, maxPerFetch int, bodyMax int) (*FetchResult, error) {
	if conn.Timeout <= 0 {
		conn.Timeout = 90 * time.Second
	}
	if maxPerFetch <= 0 {
		maxPerFetch = 50
	}
	if bodyMax <= 0 {
		bodyMax = 1 << 20
	}
	if folder == "" {
		folder = "INBOX"
	}

	c, err := dial(conn)
	if err != nil {
		return nil, err
	}
	defer c.Close()

	if err := c.WaitGreeting(); err != nil {
		return nil, fmt.Errorf("greeting: %w", err)
	}
	if err := authenticate(c, conn); err != nil {
		return nil, fmt.Errorf("auth: %w", err)
	}
	defer func() { _ = c.Logout().Wait() }()

	sel, err := c.Select(folder, nil).Wait()
	if err != nil {
		return nil, fmt.Errorf("select: %w", err)
	}
	uv := sel.UIDValidity

	resetCursor := uidValidity == 0 || uv != uidValidity
	if uidValidity != 0 && uv != uidValidity {
		lastUID = 0
		initial = true
	}

	res := &FetchResult{UIDValidity: uv, ResetCursor: resetCursor}
	if resetCursor && sel.UIDNext > 0 {
		res.EmptyCursorUID = uint32(sel.UIDNext - 1)
	}
	if sel.NumMessages == 0 {
		return res, nil
	}

	var uids []imap.UID
	if lastUID == 0 {
		criteria := &imap.SearchCriteria{}
		if initial {
			// Initial and UIDVALIDITY-reset scans only look back 24 hours.
			criteria.Since = time.Now().UTC().Add(-24 * time.Hour)
		}
		all, err := searchUIDs(c, criteria)
		if err != nil {
			return nil, err
		}
		if len(all) == 0 {
			return res, nil
		}
		limit := maxPerFetch
		if initial && initialMax > 0 {
			limit = initialMax
		}
		uids, res.HasMore = boundedNewestBatch(all, limit, maxPerFetch)
	} else {
		found, err := searchUIDFrom(c, lastUID+1)
		if err != nil {
			return nil, err
		}
		// RFC 3501: the range n:* always matches the highest-UID message even
		// when its UID < n, so servers return the newest already-stored message
		// on every poll. Without this filter it would be re-downloaded each time
		// and its retention timer reset when re-inserted after cleanup.
		kept := found[:0]
		for _, uid := range found {
			if uint32(uid) > lastUID {
				kept = append(kept, uid)
			}
		}
		found = kept
		if len(found) == 0 {
			return res, nil
		}
		if len(found) > maxPerFetch {
			res.HasMore = true
			found = found[:maxPerFetch]
		}
		uids = found
	}

	if len(uids) == 0 {
		return res, nil
	}

	uidSet := imap.UIDSetNum(uids...)
	rawLimit := bodyMax + 128*1024 // MIME headers/boundaries plus configured body budget
	fetchOpts := &imap.FetchOptions{
		Envelope:      true,
		UID:           true,
		BodyStructure: &imap.FetchItemBodyStructure{Extended: true},
		BodySection: []*imap.FetchItemBodySection{
			{Peek: true, Partial: &imap.SectionPartial{Offset: 0, Size: int64(rawLimit + 1)}},
		},
	}

	messages, err := c.Fetch(uidSet, fetchOpts).Collect()
	if err != nil {
		return nil, fmt.Errorf("fetch: %w", err)
	}

	for _, msg := range messages {
		fm := convertMessage(msg, folder, uv, bodyMax)
		if msg.BodyStructure != nil {
			fm.AttachmentMeta = fmt.Sprintf(`{"known":true,"count":%d}`, len(attachmentInfos(msg.BodyStructure)))
		} else {
			fm.AttachmentMeta = `{"known":false,"count":0}`
		}
		for _, sec := range msg.BodySection {
			if len(sec.Bytes) > rawLimit {
				fm.Truncated = true
				break
			}
		}
		res.Messages = append(res.Messages, fm)
	}
	return res, nil
}

// TestConnection dials and logs in, then disconnects.
func TestConnection(conn AccountConn) error {
	if conn.Timeout <= 0 {
		conn.Timeout = 30 * time.Second
	}
	c, err := dial(conn)
	if err != nil {
		return err
	}
	defer c.Close()
	if err := c.WaitGreeting(); err != nil {
		return fmt.Errorf("greeting: %w", err)
	}
	if err := authenticate(c, conn); err != nil {
		return fmt.Errorf("auth: %w", err)
	}
	if _, err := c.Select("INBOX", &imap.SelectOptions{ReadOnly: true}).Wait(); err != nil {
		return fmt.Errorf("select INBOX: %w", err)
	}
	_ = c.Logout().Wait()
	return nil
}

func authenticate(c *imapclient.Client, conn AccountConn) error {
	if strings.EqualFold(conn.AuthType, "oauth2") {
		if conn.AccessToken == "" {
			return fmt.Errorf("oauth access token is empty")
		}
		err := c.Authenticate(&xoauth2Client{email: conn.Email, token: conn.AccessToken})
		return explainOAuthAuthError(err)
	}
	err := c.Login(conn.Email, conn.Password).Wait()
	return explainPasswordAuthError(err, conn)
}

func explainOAuthAuthError(err error) error {
	if err == nil {
		return nil
	}
	if strings.Contains(strings.ToLower(err.Error()), "user is authenticated but not connected") {
		return fmt.Errorf("Microsoft OAuth 已授权，但 Outlook 邮箱无法建立 IMAP 会话；请先登录 Outlook 网页版完成邮箱初始化，并在“设置 → 邮件 → 转发和 IMAP”中开启 IMAP；如果该地址只是另一个 Microsoft 账号的别名，则不能作为独立邮箱添加: %w", err)
	}
	return err
}

func explainPasswordAuthError(err error, conn AccountConn) error {
	if err == nil {
		return nil
	}
	if strings.EqualFold(conn.Host, "imap.gmail.com") &&
		(strings.Contains(strings.ToLower(err.Error()), "authenticationfailed") ||
			strings.Contains(strings.ToLower(err.Error()), "invalid credentials")) {
		return fmt.Errorf("Gmail 认证失败；个人 Gmail 请先开启 Google 两步验证，并使用 16 位应用专用密码，不能填写普通登录密码；如果无法打开应用专用密码页面，账号可能受 Workspace 管理员或高级保护限制: %w", err)
	}
	return err
}

func dial(conn AccountConn) (*imapclient.Client, error) {
	addr := net.JoinHostPort(conn.Host, strconv.Itoa(conn.Port))
	timeout := conn.Timeout
	if timeout <= 0 {
		timeout = 30 * time.Second
	}
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()

	raw, err := dialRaw(ctx, addr, conn.Proxy, timeout)
	if err != nil {
		return nil, err
	}

	// Idle timeout instead of one absolute session deadline: a single stalled
	// read/write still fails after `timeout`, but a large batch that keeps
	// making progress through a slow proxy is never killed mid-FETCH. An
	// absolute deadline would abort the same oversized batch on every retry
	// and wedge the account in a permanent backoff loop.
	raw = &idleTimeoutConn{Conn: raw, timeout: timeout}

	tlsCfg := &tls.Config{
		ServerName: conn.Host,
		MinVersion: tls.VersionTLS12,
		NextProtos: []string{"imap"},
	}

	mode := strings.ToLower(conn.TLSMode)
	switch mode {
	case "ssl", "":
		tconn := tls.Client(raw, tlsCfg)
		if err := tconn.HandshakeContext(ctx); err != nil {
			_ = raw.Close()
			return nil, fmt.Errorf("tls: %w", err)
		}
		return imapclient.New(tconn, nil), nil
	case "starttls":
		c, err := imapclient.NewStartTLS(raw, &imapclient.Options{TLSConfig: tlsCfg})
		if err != nil {
			return nil, fmt.Errorf("starttls: %w", err)
		}
		return c, nil
	case "plain":
		return imapclient.New(raw, nil), nil
	default:
		_ = raw.Close()
		return nil, fmt.Errorf("unknown tls_mode %q", conn.TLSMode)
	}
}

// idleTimeoutConn pushes the deadline forward on every I/O operation.
type idleTimeoutConn struct {
	net.Conn
	timeout time.Duration
}

func (c *idleTimeoutConn) Read(p []byte) (int, error) {
	_ = c.Conn.SetReadDeadline(time.Now().Add(c.timeout))
	return c.Conn.Read(p)
}

func (c *idleTimeoutConn) Write(p []byte) (int, error) {
	_ = c.Conn.SetWriteDeadline(time.Now().Add(c.timeout))
	return c.Conn.Write(p)
}

func dialRaw(ctx context.Context, addr string, px *proxy.Config, timeout time.Duration) (net.Conn, error) {
	if px != nil && px.Valid() {
		return px.DialContext(ctx, "tcp", addr)
	}
	d := net.Dialer{Timeout: timeout}
	return d.DialContext(ctx, "tcp", addr)
}

func searchUIDs(c *imapclient.Client, criteria *imap.SearchCriteria) ([]imap.UID, error) {
	data, err := c.UIDSearch(criteria, nil).Wait()
	if err != nil {
		return nil, err
	}
	return data.AllUIDs(), nil
}

func newestUIDs(uids []imap.UID, limit int) []imap.UID {
	if limit > 0 && len(uids) > limit {
		return uids[len(uids)-limit:]
	}
	return uids
}

func boundedNewestBatch(uids []imap.UID, windowLimit, batchLimit int) ([]imap.UID, bool) {
	window := newestUIDs(uids, windowLimit)
	if batchLimit > 0 && len(window) > batchLimit {
		return window[:batchLimit], true
	}
	return window, false
}

func searchUIDFrom(c *imapclient.Client, from uint32) ([]imap.UID, error) {
	var set imap.UIDSet
	set.AddRange(imap.UID(from), 0)
	crit := &imap.SearchCriteria{
		UID: []imap.UIDSet{set},
	}
	data, err := c.UIDSearch(crit, nil).Wait()
	if err != nil {
		return nil, err
	}
	return data.AllUIDs(), nil
}

func convertMessage(msg *imapclient.FetchMessageBuffer, folder string, uv uint32, bodyMax int) FetchedMessage {
	fm := FetchedMessage{
		UID:         uint32(msg.UID),
		UIDValidity: uv,
		Folder:      folder,
	}
	if msg.Envelope != nil {
		env := msg.Envelope
		fm.Subject = message.DecodeMIMEWord(env.Subject)
		fm.MessageID = env.MessageID
		if !env.Date.IsZero() {
			fm.ServerTime = env.Date
		}
		if len(env.From) > 0 {
			fm.From = formatAddr(env.From[0])
		}
		if len(env.To) > 0 {
			var parts []string
			for _, a := range env.To {
				parts = append(parts, formatAddr(a))
			}
			fm.To = strings.Join(parts, ", ")
		}
	}

	var raw []byte
	for _, sec := range msg.BodySection {
		if len(sec.Bytes) > 0 {
			raw = sec.Bytes
			break
		}
	}

	if len(raw) > 0 {
		eb := extractText(raw, bodyMax)
		fm.TextBody = eb.Text
		fm.HTMLBody = eb.HTML
		if eb.Truncated {
			fm.Truncated = true
		}
		if eb.ParseErr {
			fm.ParseError = true
		}
	}
	return fm
}

func formatAddr(a imap.Address) string {
	if a.Mailbox == "" {
		return a.Name
	}
	email := a.Mailbox + "@" + a.Host
	if a.Name != "" {
		return fmt.Sprintf("%s <%s>", a.Name, email)
	}
	return email
}

// extractedBody carries both the plain-text rendering (for lists and OTP
// extraction) and the original HTML (for full rendering in the detail view).
type extractedBody struct {
	Text      string
	HTML      string
	Truncated bool
	ParseErr  bool
}

func extractText(raw []byte, bodyMax int) extractedBody {
	mr, createErr := mail.CreateReader(strings.NewReader(string(raw)))
	if mr == nil {
		s := string(raw)
		s, trunc := truncateUTF8(s, bodyMax)
		return extractedBody{Text: s, Truncated: trunc, ParseErr: true}
	}
	defer mr.Close()

	// htmlMax allows the raw HTML to be larger than the text body cap so that
	// rendering keeps styling/images; still bounded to avoid unbounded storage.
	htmlMax := bodyMax * 4
	if htmlMax < 512*1024 {
		htmlMax = 512 * 1024
	}

	var plainBodies, htmlTextBodies, htmlRaw []string
	partTruncated := false
	parseErr := createErr != nil && !gomessage.IsUnknownCharset(createErr)
	for {
		p, err := mr.NextPart()
		if err == io.EOF {
			break
		}
		if err != nil && !gomessage.IsUnknownCharset(err) {
			parseErr = true
			break
		}
		if p == nil {
			continue
		}
		switch h := p.Header.(type) {
		case *mail.InlineHeader:
			ct, params, _ := h.ContentType()
			isHTML := strings.HasPrefix(strings.ToLower(ct), "text/html")
			limit := int64(bodyMax) + 1
			if isHTML {
				limit = int64(htmlMax) + 1
			}
			b, err := io.ReadAll(io.LimitReader(p.Body, limit))
			if err != nil {
				// A part cut mid-stream by the raw fetch cap makes the decoder
				// fail on its final read; keep whatever was decoded so far
				// instead of discarding an almost-complete body.
				parseErr = true
				if len(b) == 0 {
					continue
				}
				partTruncated = true
			}
			// Mail clients commonly send Chinese bodies as GBK/GB18030. Decode the
			// declared charset before HTML stripping and OTP extraction.
			contentType := ct
			if label := strings.TrimSpace(params["charset"]); label != "" {
				contentType += "; charset=" + label
			}
			if reader, decodeErr := charset.NewReader(strings.NewReader(string(b)), contentType); decodeErr == nil {
				if decoded, readErr := io.ReadAll(reader); readErr == nil {
					b = decoded
				}
			}
			switch {
			case strings.HasPrefix(strings.ToLower(ct), "text/plain"):
				s := string(b)
				if clipped, truncated := truncateUTF8(s, bodyMax); truncated {
					s = clipped
					partTruncated = true
				}
				plainBodies = append(plainBodies, message.CleanText(s))
			case isHTML:
				full := string(b)
				if clipped, truncated := truncateUTF8(full, htmlMax); truncated {
					full = clipped
					partTruncated = true
				}
				htmlRaw = append(htmlRaw, full)
				textPart := full
				textPart, _ = truncateUTF8(textPart, bodyMax)
				htmlTextBodies = append(htmlTextBodies, message.CleanText(message.HTMLToText(textPart)))
			}
		case *mail.AttachmentHeader:
			_, _ = io.Copy(io.Discard, p.Body)
		}
	}
	out := extractedBody{ParseErr: parseErr, Truncated: partTruncated}
	out.Text = chooseBody(append(plainBodies, htmlTextBodies...))
	if clipped, truncated := truncateUTF8(out.Text, bodyMax); truncated {
		out.Text, out.Truncated = clipped, true
	}
	// Pick the longest HTML part as the primary renderable body.
	for _, h := range htmlRaw {
		if len(h) > len(out.HTML) {
			out.HTML = h
		}
	}
	return out
}

func truncateUTF8(s string, maxBytes int) (string, bool) {
	if maxBytes < 0 {
		maxBytes = 0
	}
	if len(s) <= maxBytes {
		return s, false
	}
	cut := maxBytes
	for cut > 0 && cut < len(s) && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return s[:cut], true
}

func chooseBody(candidates []string) string {
	best, bestScore := "", -1
	for _, candidate := range candidates {
		candidate = strings.TrimSpace(candidate)
		if candidate == "" {
			continue
		}
		lower := strings.ToLower(candidate)
		noise := 0
		for _, marker := range []string{"@font-face", "font-family:", "font-weight:", "url(", "woff", "{", "}"} {
			noise += strings.Count(lower, marker)
		}
		score := len([]rune(candidate))/8 - noise*500
		if score > bestScore {
			best, bestScore = candidate, score
		}
	}
	return best
}
