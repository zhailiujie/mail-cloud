package scheduler

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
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
	pendingAgain map[int64]bool   // explicit/manual or bounded-batch follow-up
	accountEpoch map[int64]uint64 // invalidates work that captured old account settings
	wake         chan struct{}

	// fetch_workers setting cache; read on every pop(), refreshed lazily.
	// Guarded by mu.
	cachedWorkers   int
	cachedWorkersAt time.Time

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
		accountEpoch:      make(map[int64]uint64),
		wake:              make(chan struct{}, 1),
	}
}

// InvalidateAccount cancels queued/follow-up work and prevents an in-flight
// fetch from committing state after account settings change or deletion.
func (s *Scheduler) InvalidateAccount(accountID int64) {
	s.mu.Lock()
	s.accountEpoch[accountID]++
	delete(s.pendingAgain, accountID)
	for i := 0; i < len(s.queue); {
		if s.queue[i].accountID == accountID {
			s.queue = append(s.queue[:i], s.queue[i+1:]...)
			continue
		}
		i++
	}
	s.mu.Unlock()
}

func (s *Scheduler) epoch(accountID int64) uint64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.accountEpoch[accountID]
}

func (s *Scheduler) currentEpoch(accountID int64, epoch uint64) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.accountEpoch[accountID] == epoch
}

func (s *Scheduler) commitIfCurrent(accountID int64, epoch uint64, fn func() error) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.accountEpoch[accountID] != epoch {
		return false, nil
	}
	return true, fn()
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
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.fetchWorkersLocked()
}

// fetchWorkersLocked returns the concurrency limit, caching the settings read
// for 30s so the worker hot loop does not hit the DB on every pop(). Caller
// must hold s.mu.
func (s *Scheduler) fetchWorkersLocked() int {
	if s.cachedWorkers > 0 && time.Since(s.cachedWorkersAt) < 30*time.Second {
		return s.cachedWorkers
	}
	n := s.db.GetSettingInt("fetch_workers", 3)
	if n < 1 {
		n = 1
	}
	if n > maxWorkers {
		n = maxWorkers
	}
	s.cachedWorkers = n
	s.cachedWorkersAt = time.Now()
	return n
}

// EnqueueAccount queues a fetch. Manual jobs are prioritized and, unlike
// background scans, request a follow-up when the account is already running.
func (s *Scheduler) EnqueueAccount(accountID int64, manual bool) {
	if !manual {
		acc, err := s.db.GetAccount(accountID)
		if err != nil || acc == nil || !acc.Enabled || acc.State == "AUTH_REQUIRED" ||
			shouldDeferForBackoff(false, acc.NextPollAt, time.Now().UTC()) {
			return
		}
	}
	s.mu.Lock()
	defer s.mu.Unlock()

	if s.inflight[accountID] {
		// Background scans do not need a redundant pass after the current fetch.
		// Manual refreshes and bounded initial-sync batches explicitly set this flag.
		if manual {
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

// EnqueueAllEnabled queues every enabled account.
func (s *Scheduler) EnqueueAllEnabled(manual bool) (int, error) {
	accs, err := s.db.ListEnabledAccounts()
	if err != nil {
		return 0, err
	}
	n := 0
	for _, a := range accs {
		if a.State == "AUTH_REQUIRED" {
			continue
		}
		s.EnqueueAccount(a.ID, manual)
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
	if len(s.inflight) >= s.fetchWorkersLocked() {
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
	}
	s.mu.Unlock()
	if again {
		_ = s.db.UpdateAccountState(accountID, "QUEUED", "", "")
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
	epoch := s.epoch(acc.ID)
	if !acc.Enabled {
		s.updateStateIfCurrent(acc.ID, epoch, "DISABLED", "", "")
		return
	}
	if shouldDeferForBackoff(j.manual, acc.NextPollAt, time.Now().UTC()) {
		return
	}
	if !s.updateStateIfCurrent(acc.ID, epoch, "FETCHING", "", "") {
		return
	}

	password, accessToken := "", ""
	if len(acc.SecretBlob) > 0 {
		plain, decErr := s.secrets.Decrypt(acc.SecretBlob)
		if decErr != nil {
			s.updateStateIfCurrent(acc.ID, epoch, "AUTH_REQUIRED", "SECRET_DECRYPT", decErr.Error())
			return
		}
		if acc.AuthType == "oauth2" {
			cred, decErr := oauth.DecodeCredential(plain)
			if decErr != nil {
				s.updateStateIfCurrent(acc.ID, epoch, "AUTH_REQUIRED", "OAUTH_CREDENTIAL", decErr.Error())
				return
			}
			client := oauth.NewMicrosoftClient(s.microsoftClientID)
			fresh, changed, refErr := client.RefreshIfNeeded(s.ctx, cred)
			if refErr != nil {
				if errors.Is(refErr, oauth.ErrReauthorizationRequired) {
					_, _ = s.commitIfCurrent(acc.ID, epoch, func() error {
						return s.db.UpdateAccountState(acc.ID, "AUTH_REQUIRED", "OAUTH_REFRESH", refErr.Error())
					})
				} else {
					s.markTemporaryFailureIfCurrent(acc, epoch, "BACKOFF", "OAUTH_REFRESH_TEMPORARY", refErr.Error())
				}
				return
			}
			cred = fresh
			accessToken = cred.AccessToken
			if changed {
				if b, e := oauth.EncodeCredential(cred); e == nil {
					if eb, e := s.secrets.Encrypt(b); e == nil {
						committed, updateErr := s.commitIfCurrent(acc.ID, epoch, func() error {
							return s.db.UpdateAccountSecret(acc.ID, eb)
						})
						if updateErr != nil || !committed {
							return
						}
						acc.SecretBlob = bytes.Clone(eb)
					}
				}
			}
		} else {
			password = string(plain)
		}
	}
	if acc.AuthType == "oauth2" && accessToken == "" {
		s.updateStateIfCurrent(acc.ID, epoch, "AUTH_REQUIRED", "NO_SECRET", "missing OAuth credential")
		return
	}
	if acc.AuthType != "oauth2" && password == "" {
		s.updateStateIfCurrent(acc.ID, epoch, "AUTH_REQUIRED", "NO_SECRET", "missing password")
		return
	}

	timeoutSec := s.db.GetSettingInt("fetch_timeout_sec", 90)
	bodyMax := s.db.GetSettingInt("body_max_bytes", 1<<20)
	maxMsg := s.db.GetSettingInt("max_messages_per_fetch", 50)
	initMax := s.db.GetSettingInt("initial_sync_max_messages", 100)
	if timeoutSec < 10 {
		timeoutSec = 10
	} else if timeoutSec > 120 {
		timeoutSec = 120
	}
	if bodyMax < 32*1024 {
		bodyMax = 32 * 1024
	} else if bodyMax > 1<<20 {
		bodyMax = 1 << 20
	}
	if maxMsg < 1 {
		maxMsg = 1
	} else if maxMsg > 200 {
		maxMsg = 200
	}
	if initMax < 1 {
		initMax = 1
	} else if initMax > 500 {
		initMax = 500
	}

	cur, _ := s.db.GetCursor(acc.ID, "INBOX")
	var uv uint32
	var lastUID uint32
	initial := true
	if cur != nil {
		uv = cur.UIDValidity
		lastUID = cur.LastUID
		// A zero UID remains an initial scan even when UIDVALIDITY was already
		// persisted after an empty mailbox or a failed first message store.
		initial = lastUID == 0
	}

	resolved, err := s.proxy.Resolve(acc)
	if err != nil {
		s.markTemporaryFailureIfCurrent(acc, epoch, "PROXY_ERROR", "PROXY_RESOLVE", err.Error())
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
		if state == "AUTH_REQUIRED" {
			s.updateStateIfCurrent(acc.ID, epoch, state, code, msg)
		} else {
			s.markTemporaryFailureIfCurrent(acc, epoch, state, code, msg)
		}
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
		if !s.currentEpoch(acc.ID, epoch) {
			return
		}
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
	cursorUID := nextCursorUID(lastUID, committedUID, res, storeFailed)

	committed, err := s.commitIfCurrent(acc.ID, epoch, func() error {
		return s.db.UpsertCursor(storage.Cursor{
			AccountID:   acc.ID,
			Folder:      "INBOX",
			UIDValidity: res.UIDValidity,
			LastUID:     cursorUID,
		})
	})
	if err != nil {
		s.markTemporaryFailureIfCurrent(acc, epoch, "STORAGE_ERROR", "CURSOR_STORE_FAIL", err.Error())
		s.log.Error("store mailbox cursor", "account", acc.ID, "err", err)
		return
	}
	if !committed {
		return
	}

	if storeFailed {
		s.markTemporaryFailureIfCurrent(acc, epoch, "STORAGE_ERROR", "STORE_FAIL", "message storage failed; cursor was not advanced past the failed message")
		return
	}

	committed, err = s.commitIfCurrent(acc.ID, epoch, func() error {
		return s.db.MarkAccountFetchSuccess(acc.ID, had, next)
	})
	if err != nil || !committed {
		return
	}
	if res.HasMore {
		s.mu.Lock()
		s.pendingAgain[acc.ID] = true
		s.mu.Unlock()
	}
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
			sessions, sessionErr := s.db.CleanupExpiredSessions(200)
			if sessionErr != nil {
				s.log.Warn("cleanup expired sessions", "err", sessionErr)
			} else if sessions > 0 {
				s.log.Info("cleanup expired sessions", "count", sessions)
			}
		}
	}
}

func nextCursorUID(lastUID, committedUID uint32, res *imapclient.FetchResult, storeFailed bool) uint32 {
	if res == nil || len(res.Messages) > 0 || storeFailed {
		return committedUID
	}
	if res.ResetCursor {
		return res.EmptyCursorUID
	}
	return lastUID
}

func shouldDeferForBackoff(manual bool, nextPoll sql.NullString, now time.Time) bool {
	if manual || !nextPoll.Valid {
		return false
	}
	next, err := time.Parse(time.RFC3339, nextPoll.String)
	return err == nil && now.Before(next)
}

func retryDelay(failureCount, jitterPercent int) time.Duration {
	if failureCount < 0 {
		failureCount = 0
	}
	if failureCount > 5 {
		failureCount = 5
	}
	delay := 30 * time.Second * time.Duration(1<<failureCount)
	if delay > 15*time.Minute {
		delay = 15 * time.Minute
	}
	if jitterPercent < -20 {
		jitterPercent = -20
	}
	if jitterPercent > 20 {
		jitterPercent = 20
	}
	return delay + delay*time.Duration(jitterPercent)/100
}

func (s *Scheduler) updateStateIfCurrent(accountID int64, epoch uint64, state, code, message string) bool {
	committed, err := s.commitIfCurrent(accountID, epoch, func() error {
		return s.db.UpdateAccountState(accountID, state, code, message)
	})
	return committed && err == nil
}

func (s *Scheduler) markTemporaryFailureIfCurrent(acc *storage.Account, epoch uint64, state, code, message string) bool {
	delay := retryDelay(acc.FailureCount, rand.Intn(41)-20)
	next := time.Now().UTC().Add(delay)
	committed, err := s.commitIfCurrent(acc.ID, epoch, func() error {
		return s.db.MarkAccountFetchFailure(acc.ID, state, code, message, next)
	})
	return committed && err == nil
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
