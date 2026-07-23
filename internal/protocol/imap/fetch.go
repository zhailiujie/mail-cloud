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
}

// FetchResult is the outcome of one short session.
type FetchResult struct {
	Messages    []FetchedMessage
	UIDValidity uint32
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

	if uidValidity != 0 && uv != uidValidity {
		lastUID = 0
		initial = true
	}

	res := &FetchResult{UIDValidity: uv}
	if sel.NumMessages == 0 {
		return res, nil
	}

	var uids []imap.UID
	if lastUID == 0 {
		all, err := searchAllUIDs(c)
		if err != nil {
			return nil, err
		}
		if len(all) == 0 {
			return res, nil
		}
		if initial && initialMax > 0 && len(all) > initialMax {
			all = all[len(all)-initialMax:]
		}
		if len(all) > maxPerFetch {
			all = all[len(all)-maxPerFetch:]
		}
		uids = all
	} else {
		found, err := searchUIDFrom(c, lastUID+1)
		if err != nil {
			return nil, err
		}
		if len(found) == 0 {
			return res, nil
		}
		if len(found) > maxPerFetch {
			found = found[:maxPerFetch]
		}
		uids = found
	}

	if len(uids) == 0 {
		return res, nil
	}

	uidSet := imap.UIDSetNum(uids...)
	fetchOpts := &imap.FetchOptions{
		Envelope: true,
		UID:      true,
		BodySection: []*imap.FetchItemBodySection{
			{Peek: true},
		},
	}

	messages, err := c.Fetch(uidSet, fetchOpts).Collect()
	if err != nil {
		return nil, fmt.Errorf("fetch: %w", err)
	}

	for _, msg := range messages {
		fm := convertMessage(msg, folder, uv, bodyMax)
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
		return c.Authenticate(&xoauth2Client{email: conn.Email, token: conn.AccessToken})
	}
	return c.Login(conn.Email, conn.Password).Wait()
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

	// Apply overall deadline on the connection.
	_ = raw.SetDeadline(time.Now().Add(timeout))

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

func dialRaw(ctx context.Context, addr string, px *proxy.Config, timeout time.Duration) (net.Conn, error) {
	if px != nil && px.Valid() {
		return px.DialContext(ctx, "tcp", addr)
	}
	d := net.Dialer{Timeout: timeout}
	return d.DialContext(ctx, "tcp", addr)
}

func searchAllUIDs(c *imapclient.Client) ([]imap.UID, error) {
	data, err := c.UIDSearch(&imap.SearchCriteria{}, nil).Wait()
	if err != nil {
		return nil, err
	}
	return data.AllUIDs(), nil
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
		trunc := false
		if len(s) > bodyMax {
			s, trunc = s[:bodyMax], true
		}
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
				parseErr = true
				continue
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
				if len(s) > bodyMax {
					s = s[:bodyMax]
				}
				plainBodies = append(plainBodies, message.CleanText(s))
			case isHTML:
				full := string(b)
				if len(full) > htmlMax {
					full = full[:htmlMax]
				}
				htmlRaw = append(htmlRaw, full)
				textPart := full
				if len(textPart) > bodyMax {
					textPart = textPart[:bodyMax]
				}
				htmlTextBodies = append(htmlTextBodies, message.CleanText(message.HTMLToText(textPart)))
			}
		case *mail.AttachmentHeader:
			_, _ = io.Copy(io.Discard, p.Body)
		}
	}
	out := extractedBody{ParseErr: parseErr}
	out.Text = chooseBody(append(plainBodies, htmlTextBodies...))
	if len(out.Text) > bodyMax {
		out.Text, out.Truncated = out.Text[:bodyMax], true
	}
	// Pick the longest HTML part as the primary renderable body.
	for _, h := range htmlRaw {
		if len(h) > len(out.HTML) {
			out.HTML = h
		}
	}
	return out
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
