package app

import (
	"context"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"mail-cloud/internal/config"
	"mail-cloud/internal/lock"
	"mail-cloud/internal/scheduler"
	"mail-cloud/internal/secrets"
	"mail-cloud/internal/storage"
	"mail-cloud/internal/web"
)

// Run boots the full service.
func Run(cfgPath string) error {
	if cfgPath == "" {
		cfgPath = "config.toml"
	}
	// Auto-create example config if missing.
	if _, err := os.Stat(cfgPath); os.IsNotExist(err) {
		if err := config.WriteExample(cfgPath); err != nil {
			return fmt.Errorf("write default config: %w", err)
		}
		fmt.Fprintf(os.Stderr, "created default config at %s\n", cfgPath)
	}

	cfg, err := config.Load(cfgPath)
	if err != nil {
		return err
	}
	if err := cfg.EnsureDataDir(); err != nil {
		return err
	}

	log := newLogger(cfg.LogLevel)
	log.Info("mail-cloud starting", "listen", cfg.Listen, "data_dir", cfg.DataDir)

	flock, err := lock.Acquire(cfg.LockPath())
	if err != nil {
		return err
	}
	defer flock.Release()

	var sec *secrets.Manager
	switch strings.ToLower(cfg.MasterKeySource) {
	case "env":
		sec, err = secrets.LoadFromEnv("MAIL_CLOUD_MASTER_KEY", cfg.MasterSaltPath(), cfg.DBPath())
	default:
		sec, err = secrets.LoadOrCreate(cfg.MasterKeyPath())
	}
	if err != nil {
		return fmt.Errorf("master key: %w", err)
	}

	db, err := storage.Open(cfg.DBPath())
	if err != nil {
		return fmt.Errorf("database: %w", err)
	}
	defer db.Close()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	sched := scheduler.New(db, sec, log, cfg.MicrosoftClientID)
	sched.Start(ctx)
	defer sched.Stop()

	srv := web.New(web.Deps{
		Cfg:       cfg,
		DB:        db,
		Secrets:   sec,
		Scheduler: sched,
		Log:       log,
	})

	httpSrv := &http.Server{
		Addr:              cfg.Listen,
		Handler:           srv.Handler(),
		ReadHeaderTimeout: 10 * time.Second,
		// Form posts are small; attachment downloads are writes, so no
		// WriteTimeout (IMAP-backed streams can legitimately take minutes).
		ReadTimeout: 60 * time.Second,
		IdleTimeout: 120 * time.Second,
	}

	errCh := make(chan error, 1)
	go func() {
		log.Info("http listen", "addr", cfg.Listen)
		errCh <- httpSrv.ListenAndServe()
	}()

	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, os.Interrupt, syscall.SIGTERM)

	select {
	case sig := <-sigCh:
		log.Info("shutdown signal", "sig", sig.String())
	case err := <-errCh:
		if err != nil && err != http.ErrServerClosed {
			return err
		}
	}

	cancel()
	shutdownCtx, c2 := context.WithTimeout(context.Background(), 30*time.Second)
	defer c2()
	if err := httpSrv.Shutdown(shutdownCtx); err != nil {
		// Force-close stragglers so the deferred db.Close() cannot run
		// underneath still-active handlers.
		log.Warn("http shutdown incomplete, forcing close", "err", err)
		_ = httpSrv.Close()
	}
	return nil
}

func newLogger(level string) *slog.Logger {
	var lv slog.Level
	switch strings.ToLower(level) {
	case "debug":
		lv = slog.LevelDebug
	case "warn":
		lv = slog.LevelWarn
	case "error":
		lv = slog.LevelError
	default:
		lv = slog.LevelInfo
	}
	h := slog.NewTextHandler(os.Stdout, &slog.HandlerOptions{Level: lv})
	return slog.New(h)
}

// ResolveConfigPath helps CLI.
func ResolveConfigPath(flag string) string {
	if flag != "" {
		return flag
	}
	if _, err := os.Stat("config.toml"); err == nil {
		return "config.toml"
	}
	// next to executable
	exe, err := os.Executable()
	if err == nil {
		p := filepath.Join(filepath.Dir(exe), "config.toml")
		if _, err := os.Stat(p); err == nil {
			return p
		}
	}
	return "config.toml"
}
