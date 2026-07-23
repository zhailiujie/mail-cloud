package scheduler

import (
	"context"
	"database/sql"
	"fmt"
	"log/slog"
	"math/rand"
	"sort"
	"sync"
	"time"

	"mail-cloud/internal/message"
	"mail-cloud/internal/oauth"
	"mail-cloud/internal/otp"
	imapclient "mail-cloud/internal/protocol/imap"
	"mail-cloud/internal/proxy"
	"mail-cloud/internal/secrets"
	"mail-cloud/internal/storage"
)

const maxWorkers = 8

// Scheduler runs a bounded worker pool for short-lived IMAP fetches.
type Scheduler struct {
	db                *storage.DB
	secrets           *secrets.Manager
	proxy             *proxy.Resolver
	log               *slog.Logger
	microsoftClientID string

	mu           sync.Mutex
	queue        []job
	inflight     map[int64]bool
	pendingAgain map[int64]bool // re-fetch after current inflight finishes
	wake         chan struct{}

	ctx    context.Context
	cancel context.CancelFunc
	wg     sync.WaitGroup
}

type job struct {
	accountID int64
	manual    bool
}

// New creates a scheduler.
func New(db *storage.DB, sec *secrets.Manager, log *slog.Logger, microsoftClientID ...string) *Scheduler {
	clientID := ""
	if len(microsoftClientID) > 0 {
		clientID = microsoftClientID[0]
	}
	return &Scheduler{
		db:                db,
		secrets:           sec,
		proxy:             &proxy.Resolver{DB: db, Secrets: sec},
		log:               log,
		microsoftClientID: clientID,
		inflight:          make(map[int64]bool),
		pendingAgain:      make(map[int64]bool),
		wake:              make(chan struct{}, 1),
	}
}

// Start workers and optional background poller.
// Starts maxWorkers goroutines; concurrent fetches limited by setting fetch_workers (hot-reload).
func (s *Scheduler) Start(parent context.Context) {
	s.ctx, s.cancel = context.WithCancel(parent)
	for i := 0; i < maxWorkers; i++ {
		s.wg.Add(1)
		go s.worker(i)
	}
	s.wg.Add(1)
	go s.pollLoop()
	s.wg.Add(1)
	go s.cleanupLoop()
	s.log.Info("scheduler started", "max_workers", maxWorkers, "fetch_workers", s.fetchWorkers())
}

// Stop cancels and waits.
func (s *Scheduler) Stop() {
	if s.cancel != nil {
		s.cancel()
	}
	s.wg.Wait()
}

func (s *Scheduler) fetchWorkers() int {
	n := s.db.GetSettingInt("fetch_workers", 3)
	if n < 1 {
		n = 1
	}
	if n > maxWorkers {
		n = maxWorkers
	}
	return n
}

// EnqueueAccount queues a fetch. If already running, schedules another pass after it finishes.
// Manual jobs are prioritized and can upgrade a queued background job.
func (s *Scheduler) EnqueueAccount(accountID int64, manual bool) {
	s.mu.Lock()
	defer s.mu.Unlock()

	if s.inflight[accountID] {
		// Ensure a follow-up fetch after current job (manual preferred).
		if manual || !s.pendingAgain[accountID] {
			s.pendingAgain[accountID] = true
		}
		if manual {
			// mark pending as needing front-of-queue when re-enqueued
			s.pendingAgain[accountID] = true
		}
		s.notify()
		return
	}

	for i, j := range s.queue {
		if j.accountID == accountID {
			if manual && !j.manual {
				// upgrade to manual and move to front
				s.queue = append(s.queue[:i], s.queue[i+1:]...)
				s.queue = append([]job{{accountID: accountID, manual: true}}, s.queue...)
			}
			s.notify()
			return
		}
	}

	j := job{accountID: accountID, manual: manual}
	if manual {
		s.queue = append([]job{j}, s.queue...)
	} else {
		s.queue = append(s.queue, j)
	}
	_ = s.db.UpdateAccountState(accountID, "QUEUED", "", "")
	s.notify()
}

// EnqueueAllEnabled queues every enabled account (manual bulk refresh).
func (s *Scheduler) EnqueueAllEnabled() (int, error) {
	accs, err := s.db.ListEnabledAccounts()
	if err != nil {
		return 0, err
	}
	n := 0
	for _, a := range accs {
		if a.State == "AUTH_REQUIRED" {
			continue
		}
		s.EnqueueAccount(a.ID, true)
		n++
	}
	return n, nil
}

func (s *Scheduler) notify() {
	select {
	case s.wake <- struct{}{}:
	default:
	}
}

func (s *Scheduler) pop() (job, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.queue) == 0 {
		return job{}, false
	}
	// Hot-reload concurrent limit from settings.
	if len(s.inflight) >= s.fetchWorkers() {
		return job{}, false
	}
	j := s.queue[0]
	s.queue = s.queue[1:]
	s.inflight[j.accountID] = true
	return j, true
}

func (s *Scheduler) done(accountID int64) {
	s.mu.Lock()
	delete(s.inflight, accountID)
	again := s.pendingAgain[accountID]
	delete(s.pendingAgain, accountID)
	if again {
		// re-queue at front as manual-ish follow-up
		s.queue = append([]job{{accountID: accountID, manual: true}}, s.queue...)
		_ = s.db.UpdateAccountState(accountID, "QUEUED", "", "")
	}
	s.mu.Unlock()
	if again {
		s.notify()
	}
}

func (s *Scheduler) worker(id int) {
	defer s.wg.Done()
	for {
		select {
		case <-s.ctx.Done():
			return
		default:
		}
		j, ok := s.pop()
		if !ok {
			select {
			case <-s.ctx.Done():
				return
			case <-s.wake:
			case <-time.After(500 * time.Millisecond):
			}
			continue
		}
		s.runJob(j)
		s.done(j.accountID)
	}
}

func (s *Scheduler) runJob(j job) {
	acc, err := s.db.GetAccount(j.accountID)
	if err != nil || acc == nil {
		return
	}
	if !acc.Enabled {
		_ = s.db.UpdateAccountState(acc.ID, "DISABLED", "", "")
		return
	}
	_ = s.db.UpdateAccountState(acc.ID, "FETCHING", "", "")

	password, accessToken := "", ""
	if len(acc.SecretBlob) > 0 {
		plain, decErr := s.secrets.Decrypt(acc.SecretBlob)
		if decErr != nil {
			_ = s.db.UpdateAccountState(acc.ID, "AUTH_REQUIRED", "SECRET_DECRYPT", decErr.Error())
			return
		}
		if acc.AuthType == "oauth2" {
			cred, decErr := oauth.DecodeCredential(plain)
			if decErr != nil {
				_ = s.db.UpdateAccountState(acc.ID, "AUTH_REQUIRED", "OAUTH_CREDENTIAL", decErr.Error())
				return
			}
			client := oauth.NewMicrosoftClient(s.microsoftClientID)
			fresh, changed, refErr := client.RefreshIfNeeded(s.ctx, cred)
			if refErr != nil {
				_ = s.db.UpdateAccountState(acc.ID, "AUTH_REQUIRED", "OAUTH_REFRESH", refErr.Error())
				return
			}
			cred = fresh
			accessToken = cred.AccessToken
			if changed {
				if b, e := oauth.EncodeCredential(cred); e == nil {
					if eb, e := s.secrets.Encrypt(b); e == nil {
						_ = s.db.UpdateAccountSecret(acc.ID, eb)
					}
				}
			}
		} else {
			password = string(plain)
		}
	}
	if acc.AuthType == "oauth2" && accessToken == "" {
		_ = s.db.UpdateAccountState(acc.ID, "AUTH_REQUIRED", "NO_SECRET", "missing OAuth credential")
		return
	}
	if acc.AuthType != "oauth2" && password == "" {
		_ = s.db.UpdateAccountState(acc.ID, "AUTH_REQUIRED", "NO_SECRET", "missing password")
		return
	}

	timeoutSec := s.db.GetSettingInt("fetch_timeout_sec", 90)
	bodyMax := s.db.GetSettingInt("body_max_bytes", 1<<20)
	maxMsg := s.db.GetSettingInt("max_messages_per_fetch", 50)
	initMax := s.db.GetSettingInt("initial_sync_max_messages", 100)

	cur, _ := s.db.GetCursor(acc.ID, "INBOX")
	var uv uint32
	var lastUID uint32
	initial := true
	if cur != nil {
		uv = cur.UIDValidity
		lastUID = cur.LastUID
		initial = lastUID == 0 && uv == 0
	}

	resolved, err := s.proxy.Resolve(acc)
	if err != nil {
		_ = s.db.UpdateAccountState(acc.ID, "PROXY_ERROR", "PROXY_RESOLVE", err.Error())
		aid := acc.ID
		_ = s.db.AddEvent("warn", "PROXY_RESOLVE", &aid, err.Error())
		if resolved.ProfileID > 0 {
			_ = s.db.MarkProxyFail(resolved.ProfileID, err.Error())
		}
		return
	}

	conn := imapclient.AccountConn{
		Email:    acc.Email,
		Password: password,
		AuthType: acc.AuthType, AccessToken: accessToken,
		Host:    acc.IMAPHost,
		Port:    acc.IMAPPort,
		TLSMode: acc.IMAPTLSMode,
		Timeout: time.Duration(timeoutSec) * time.Second,
		Proxy:   resolved.Config,
	}

	res, err := imapclient.FetchNew(conn, "INBOX", uv, lastUID, initial, initMax, maxMsg, bodyMax)
	intervalMin := s.db.GetSettingInt("background_poll_interval_m", 10)
	if intervalMin < 5 {
		intervalMin = 5
	}
	next := time.Now().Add(time.Duration(intervalMin) * time.Minute)
	jitt := time.Duration(float64(intervalMin)*0.2*float64(time.Minute)) * time.Duration(rand.Intn(200)-100) / 100
	next = next.Add(jitt)

	if err != nil {
		if resolved.ProfileID > 0 {
			_ = s.db.MarkProxyFail(resolved.ProfileID, err.Error())
		}
		code := "NETWORK_ERROR"
		state := "BACKOFF"
		msg := err.Error()
		if containsFold(msg, "auth") || containsFold(msg, "login") || containsFold(msg, "credentials") {
			code = "AUTH_ERROR"
			state = "AUTH_REQUIRED"
		} else if containsFold(msg, "socks") || containsFold(msg, "proxy") {
			code = "PROXY_ERROR"
			state = "PROXY_ERROR"
		}
		_ = s.db.UpdateAccountState(acc.ID, state, code, msg)
		aid := acc.ID
		_ = s.db.AddEvent("warn", code, &aid, fmt.Sprintf("fetch %s via %s: %s", acc.Email, resolved.Label, msg))
		s.log.Warn("fetch failed", "account", acc.ID, "proxy", resolved.Label, "err", err)
		return
	}
	if resolved.ProfileID > 0 {
		_ = s.db.MarkProxyOK(resolved.ProfileID, 0)
	}

	// Sort by UID ascending so cursor advances contiguously through the batch.
	sort.Slice(res.Messages, func(i, j int) bool {
		return res.Messages[i].UID < res.Messages[j].UID
	})

	retentionDays := s.db.GetSettingInt("retention_days", 7)
	if retentionDays < 1 {
		retentionDays = 1
	}
	expires := time.Now().UTC().Add(time.Duration(retentionDays) * 24 * time.Hour).Format(time.RFC3339)

	committedUID := lastUID
	if cur != nil && cur.UIDValidity == res.UIDValidity {
		committedUID = lastUID
	} else {
		// UIDVALIDITY changed or first sync: start from 0 then advance through stored UIDs only.
		committedUID = 0
	}
	had := false
	storeFailed := false

	for _, fm := range res.Messages {
		if err := s.storeMessage(acc.ID, fm, expires); err != nil {
			storeFailed = true
			aid := acc.ID
			_ = s.db.AddEvent("warn", "STORE_FAIL", &aid,
				fmt.Sprintf("uid=%d: %v (cursor kept at %d)", fm.UID, err, committedUID))
			s.log.Warn("store message failed, stop cursor advance",
				"account", acc.ID, "uid", fm.UID, "committed", committedUID, "err", err)
			break
		}
		committedUID = fm.UID
		had = true
	}

	// Only advance cursor to last successfully stored UID in this batch.
	// If nothing new and no store failure, still refresh scan time with existing lastUID / validity.
	cursorUID := committedUID
	if !storeFailed && len(res.Messages) == 0 {
		// No new mail: keep previous lastUID, update validity if needed.
		cursorUID = lastUID
		if cur != nil && cur.UIDValidity == res.UIDValidity {
			cursorUID = cur.LastUID
		}
	}

	_ = s.db.UpsertCursor(storage.Cursor{
		AccountID:   acc.ID,
		Folder:      "INBOX",
		UIDValidity: res.UIDValidity,
		LastUID:     cursorUID,
	})

	// On partial store failure, schedule another fetch soon so we retry remaining UIDs.
	if storeFailed {
		s.mu.Lock()
		s.pendingAgain[acc.ID] = true
		s.mu.Unlock()
	}

	_ = s.db.MarkAccountFetchSuccess(acc.ID, had, next)
	if had {
		aid := acc.ID
		_ = s.db.AddEvent("info", "FETCH_OK", &aid,
			fmt.Sprintf("fetched mail for %s cursor=%d via %s", acc.Email, cursorUID, resolved.Label))
	}
	s.log.Info("fetch done",
		"account", acc.ID,
		"proxy", resolved.Label,
		"stored_up_to", cursorUID,
		"batch", len(res.Messages),
		"store_failed", storeFailed,
	)
}

// storeMessage encrypts and inserts one message. Duplicate UID is success (idempotent).
func (s *Scheduler) storeMessage(accountID int64, fm imapclient.FetchedMessage, expires string) error {
	subjBlob, err := s.secrets.EncryptString(fm.Subject)
	if err != nil {
		return fmt.Errorf("encrypt subject: %w", err)
	}
	bodyBlob, err := s.secrets.EncryptString(fm.TextBody)
	if err != nil {
		return fmt.Errorf("encrypt body: %w", err)
	}
	var htmlBlob []byte
	if fm.HTMLBody != "" {
		htmlBlob, err = s.secrets.EncryptString(fm.HTMLBody)
		if err != nil {
			return fmt.Errorf("encrypt html: %w", err)
		}
	}
	cands := otp.Extract(fm.Subject, fm.TextBody)
	var otpRows []storage.OTPCandidate
	for _, c := range cands {
		vb, err := s.secrets.EncryptString(c.Value)
		if err != nil {
			return fmt.Errorf("encrypt otp: %w", err)
		}
		otpRows = append(otpRows, storage.OTPCandidate{
			ValueBlob:  vb,
			Kind:       c.Kind,
			Confidence: c.Confidence,
			Rule:       c.Rule,
		})
	}
	st := sql.NullString{}
	if !fm.ServerTime.IsZero() {
		st = sql.NullString{String: fm.ServerTime.UTC().Format(time.RFC3339), Valid: true}
	}
	msg := &storage.Message{
		AccountID:      accountID,
		Folder:         fm.Folder,
		UIDValidity:    fm.UIDValidity,
		UID:            fm.UID,
		MessageID:      fm.MessageID,
		FromAddr:       fm.From,
		FromDomain:     message.DomainOf(fm.From),
		ToAddrs:        fm.To,
		SubjectBlob:    subjBlob,
		BodyBlob:       bodyBlob,
		HTMLBlob:       htmlBlob,
		BodyTruncated:  fm.Truncated,
		ParseError:     fm.ParseError,
		HasOTP:         len(otpRows) > 0,
		AttachmentMeta: "[]",
		ServerTime:     st,
		ReceivedAt:     storage.Now(),
		ExpiresAt:      expires,
	}
	_, _, err = s.db.InsertMessageWithOTPs(msg, otpRows)
	if err != nil {
		return fmt.Errorf("insert: %w", err)
	}
	// inserted==false means duplicate — still OK for cursor advance
	return nil
}

func (s *Scheduler) pollLoop() {
	defer s.wg.Done()
	t := time.NewTicker(30 * time.Second)
	defer t.Stop()
	for {
		select {
		case <-s.ctx.Done():
			return
		case <-t.C:
			_ = s.db.CleanupOAuthStates()
			// Hot-reload: re-read enabled flag every tick.
			if !s.db.GetSettingBool("background_poll_enabled", true) {
				continue
			}
			accs, err := s.db.ListEnabledAccounts()
			if err != nil {
				continue
			}
			now := time.Now().UTC()
			for _, a := range accs {
				if a.State == "AUTH_REQUIRED" {
					continue
				}
				// FETCHING/QUEUED handled by enqueue merge
				if a.NextPollAt.Valid {
					tp, err := time.Parse(time.RFC3339, a.NextPollAt.String)
					if err == nil && now.Before(tp) {
						continue
					}
				}
				s.EnqueueAccount(a.ID, false)
			}
		}
	}
}

func (s *Scheduler) cleanupLoop() {
	defer s.wg.Done()
	t := time.NewTicker(30 * time.Minute)
	defer t.Stop()
	for {
		select {
		case <-s.ctx.Done():
			return
		case <-t.C:
			n, err := s.db.CleanupExpired(200)
			if err != nil {
				s.log.Warn("cleanup", "err", err)
			} else if n > 0 {
				s.log.Info("cleanup expired messages", "count", n)
			}
		}
	}
}

func containsFold(s, sub string) bool {
	return stringsContainsFold(s, sub)
}

func stringsContainsFold(s, sub string) bool {
	s = toLower(s)
	sub = toLower(sub)
	return len(sub) == 0 || (len(s) >= len(sub) && indexOf(s, sub) >= 0)
}

func toLower(s string) string {
	b := make([]byte, len(s))
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c >= 'A' && c <= 'Z' {
			c += 'a' - 'A'
		}
		b[i] = c
	}
	return string(b)
}

func indexOf(s, sub string) int {
	for i := 0; i+len(sub) <= len(s); i++ {
		if s[i:i+len(sub)] == sub {
			return i
		}
	}
	return -1
}
