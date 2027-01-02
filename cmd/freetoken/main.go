// Command freetoken is the single binary for the free-model aggregation
// platform: public data plane (/v1), console API, migrations and admin CLI.
package main

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/316878750/freetoken/internal/alerts"
	"github.com/316878750/freetoken/internal/auth"
	"github.com/316878750/freetoken/internal/catalog"
	"github.com/316878750/freetoken/internal/config"
	"github.com/316878750/freetoken/internal/console"
	"github.com/316878750/freetoken/internal/db"
	"github.com/316878750/freetoken/internal/egress"
	"github.com/316878750/freetoken/internal/gateway"
	"github.com/316878750/freetoken/internal/httpapi"
	"github.com/316878750/freetoken/internal/metrics"
	"github.com/316878750/freetoken/internal/requestlog"
	"github.com/316878750/freetoken/internal/store"
	"github.com/316878750/freetoken/internal/upstream"
	"github.com/316878750/freetoken/internal/vault"
	"github.com/316878750/freetoken/web"
)

const version = "0.1.0"

func main() {
	args := os.Args[1:]
	cmd := "serve"
	if len(args) > 0 && !strings.HasPrefix(args[0], "-") {
		cmd = args[0]
		args = args[1:]
	}
	switch cmd {
	case "serve":
		runServe()
	case "migrate":
		runMigrate()
	case "seed":
		runSeed()
	case "admin":
		runAdmin(args)
	case "genkey":
		runGenkey()
	case "version":
		fmt.Println("freetoken", version)
	case "help":
		usage()
	default:
		fmt.Fprintf(os.Stderr, "unknown command %q\n\n", cmd)
		usage()
		os.Exit(2)
	}
}

func usage() {
	fmt.Fprint(os.Stderr, `freetoken — model aggregation gateway

Usage:
  freetoken serve                 Start the public API (:8080) and console API (127.0.0.1:8081)
  freetoken migrate               Apply embedded SQL migrations and exit
  freetoken seed                  Upsert the built-in provider/model catalog and exit
  freetoken admin create -email x -password y
                                  Create (or promote) an admin account
  freetoken genkey                Print a random base64 master key for FREETOKEN_MASTER_KEY
  freetoken version               Print version

Configuration is read from FREETOKEN_* environment variables; see README.md.
`)
}

func runServe() {
	cfg, err := config.Load()
	if err != nil {
		fatal("configuration error", err)
	}
	logger := newLogger(cfg.LogLevel)

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	pool, err := connectWithRetry(ctx, cfg.DatabaseURL, logger, 30*time.Second)
	if err != nil {
		logger.Error("database connection failed", "error", err)
		os.Exit(1)
	}
	defer pool.Close()

	if err := db.Migrate(ctx, pool); err != nil {
		logger.Error("migration failed", "error", err)
		os.Exit(1)
	}
	if err := db.EnsureUsagePartitions(ctx, pool, time.Now()); err != nil {
		logger.Error("usage partition setup failed", "error", err)
		os.Exit(1)
	}

	st := store.New(pool)
	// Recover wallet holds left behind by a crashed process (older than 15m).
	if n, err := st.ReleaseStaleHolds(ctx, 15*time.Minute); err != nil {
		logger.Warn("stale wallet hold recovery failed", "error", err)
	} else if n > 0 {
		logger.Info("released stale wallet holds", "count", n)
	}
	if cfg.SignupBonusMicro > 0 {
		logger.Info("signup bonus enabled", "micro", cfg.SignupBonusMicro)
	}
	if cfg.SeedCatalog {
		if err := catalog.Seed(ctx, pool); err != nil {
			logger.Error("catalog seed failed", "error", err)
			os.Exit(1)
		}
	}

	v, err := vault.New(cfg.MasterKey)
	if err != nil {
		logger.Error("vault init failed", "error", err)
		os.Exit(1)
	}
	st.SetTOTPVault(v)

	eg := egress.New(cfg.AllowPrivateEgress, cfg.UpstreamTimeout)
	if cfg.UpstreamProxy != "" {
		if err := eg.SetProxy(cfg.UpstreamProxy); err != nil {
			logger.Error("upstream proxy config failed", "error", err)
			os.Exit(1)
		}
		logger.Info("upstream calls use proxy", "proxy", cfg.UpstreamProxy)
	}
	providers, err := st.ListProviders(ctx)
	if err != nil {
		logger.Error("load providers failed", "error", err)
		os.Exit(1)
	}
	baseURLs := make([]string, 0, len(providers))
	for _, p := range providers {
		baseURLs = append(baseURLs, p.BaseURL)
	}
	if err := eg.SetAllowedBaseURLs(baseURLs); err != nil {
		logger.Error("egress allowlist failed", "error", err)
		os.Exit(1)
	}

	gw := gateway.New(st, v, eg, upstream.NewRegistry(), cfg.UpstreamTimeout)
	gw.SetLogger(logger)

	// Periodically reclaim wallet holds orphaned by crashed processes or
	// exhausted release retries. The 2h age keeps active long streams safe.
	go func() {
		t := time.NewTicker(10 * time.Minute)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
				bg, cancel := context.WithTimeout(ctx, 30*time.Second)
				n, err := st.ReleaseStaleHolds(bg, 2*time.Hour)
				cancel()
				if err != nil {
					logger.Error("periodic stale wallet hold recovery failed", "error", err)
					metrics.Default.Inc("freetoken_billing_errors_total", map[string]string{"op": "stale_hold_reaper"})
				} else if n > 0 {
					logger.Info("released stale wallet holds", "count", n)
				}
			}
		}
	}()

	// Expire unpaid plan orders every minute.
	go func() {
		t := time.NewTicker(time.Minute)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
				if n, err := st.ExpirePaymentOrders(ctx); err != nil {
					logger.Warn("expire payment orders failed", "error", err)
				} else if n > 0 {
					logger.Info("expired payment orders", "count", n)
				}
			}
		}
	}()

	publicApp := httpapi.New(st, gw, logger, cfg.MaxBodyBytes)
	publicApp.SetMetricsToken(cfg.MetricsToken)
	publicApp.SetTrustProxy(cfg.TrustProxy)
	publicApp.SetEnv(cfg.Env)
	publicApp.SetStreamIdleTimeout(cfg.UpstreamTimeout)
	if cfg.Env == "production" {
		logger.Warn("rate limiters and key cooldowns are in-process per instance; multi-instance deployments must enforce shared rate limits at a gateway or use sticky sessions")
	}
	publicHandler := publicApp.Router()
	consoleApp := console.New(st, v, gw, cfg, logger, web.Dist())
	// Operational alerts: the gateway fires key/quota alerts into the console's
	// feed and the background monitor evaluates upstream 5xx spikes.
	gw.SetAlerts(consoleApp.Alerts())
	monitor := alerts.NewMonitor(st, consoleApp.Alerts(), logger)
	go monitor.Run(ctx)
	// Scheduled upstream key health inspection (interval 0 disables the loop).
	go consoleApp.Health().Run(ctx)
	// Persistent HTTP request logs.
	logWriter := requestlog.NewWriter(st, logger)
	metrics.SetRequestLogSink(logWriter.Enqueue)
	logDone := make(chan struct{})
	go func() {
		defer close(logDone)
		logWriter.Run(ctx)
	}()
	metrics.Default.Set("freetoken_build_info", 1, map[string]string{"version": version})
	consoleHandler := consoleApp.Router()

	publicSrv := &http.Server{
		Addr:              cfg.Addr,
		Handler:           publicHandler,
		ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout:       120 * time.Second,
	}
	consoleSrv := &http.Server{
		Addr:              cfg.ConsoleAddr,
		Handler:           consoleHandler,
		ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout:       120 * time.Second,
	}

	errCh := make(chan error, 2)
	go func() {
		logger.Info("public API listening", "addr", cfg.Addr, "env", cfg.Env, "region", cfg.Region)
		if err := publicSrv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			errCh <- fmt.Errorf("public server: %w", err)
		}
	}()
	go func() {
		logger.Info("console API listening", "addr", cfg.ConsoleAddr, "exposed", cfg.ConsoleExpose)
		if err := consoleSrv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			errCh <- fmt.Errorf("console server: %w", err)
		}
	}()
	if cfg.ConsoleExpose && !strings.HasPrefix(cfg.ConsoleAddr, "127.0.0.1") && !strings.HasPrefix(cfg.ConsoleAddr, "localhost") {
		logger.Warn("console is listening on a non-loopback address; protect it with a private network or reverse proxy", "addr", cfg.ConsoleAddr)
	}

	select {
	case <-ctx.Done():
		logger.Info("shutting down")
	case err := <-errCh:
		logger.Error("server error", "error", err)
	}

	shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	_ = publicSrv.Shutdown(shutdownCtx)
	_ = consoleSrv.Shutdown(shutdownCtx)
	metrics.SetRequestLogSink(nil)
	select {
	case <-logDone:
	case <-time.After(6 * time.Second):
	}
}

func runMigrate() {
	cfg, err := config.Load()
	if err != nil {
		fatal("configuration error", err)
	}
	ctx := context.Background()
	pool, err := connectWithRetry(ctx, cfg.DatabaseURL, newLogger(cfg.LogLevel), 30*time.Second)
	if err != nil {
		fatal("database connection failed", err)
	}
	defer pool.Close()
	if err := db.Migrate(ctx, pool); err != nil {
		fatal("migration failed", err)
	}
	if err := db.EnsureUsagePartitions(ctx, pool, time.Now()); err != nil {
		fatal("usage partition setup failed", err)
	}
	fmt.Println("migrations applied")
}

func runSeed() {
	cfg, err := config.Load()
	if err != nil {
		fatal("configuration error", err)
	}
	ctx := context.Background()
	pool, err := connectWithRetry(ctx, cfg.DatabaseURL, newLogger(cfg.LogLevel), 30*time.Second)
	if err != nil {
		fatal("database connection failed", err)
	}
	defer pool.Close()
	if err := catalog.Seed(ctx, pool); err != nil {
		fatal("catalog seed failed", err)
	}
	fmt.Printf("seeded %d providers and %d models\n", len(catalog.SeedProviders()), len(catalog.SeedModels()))
}

func runAdmin(args []string) {
	if len(args) == 0 || args[0] != "create" {
		fatal("usage", errors.New("freetoken admin create -email <email> -password <password>"))
	}
	fs := flag.NewFlagSet("admin create", flag.ExitOnError)
	email := fs.String("email", "", "admin email")
	password := fs.String("password", "", "admin password (or set FREETOKEN_ADMIN_PASSWORD)")
	_ = fs.Parse(args[1:])

	cfg, err := config.Load()
	if err != nil {
		fatal("configuration error", err)
	}
	em := auth.NormalizeEmail(*email)
	pw := *password
	if pw == "" {
		pw = os.Getenv("FREETOKEN_ADMIN_PASSWORD")
	}
	if err := auth.ValidateEmail(em); err != nil {
		fatal("invalid email", err)
	}
	if err := auth.ValidatePassword(pw); err != nil {
		fatal("invalid password", err)
	}
	ctx := context.Background()
	pool, err := connectWithRetry(ctx, cfg.DatabaseURL, newLogger(cfg.LogLevel), 30*time.Second)
	if err != nil {
		fatal("database connection failed", err)
	}
	defer pool.Close()
	st := store.New(pool)

	hash, err := auth.HashPassword(pw)
	if err != nil {
		fatal("hash password", err)
	}
	u, err := st.CreateUser(ctx, em, hash, "admin", cfg.Region)
	if err == nil {
		if err := st.SetUserRole(ctx, u.ID, "admin"); err != nil {
			fatal("promote admin", err)
		}
		fmt.Printf("admin created: id=%d email=%s\n", u.ID, u.Email)
		return
	}
	if !errors.Is(err, store.ErrConflict) {
		fatal("create admin", err)
	}
	existing, gerr := st.GetUserByEmail(ctx, em)
	if gerr != nil {
		fatal("load existing user", gerr)
	}
	if err := st.SetUserRole(ctx, existing.ID, "admin"); err != nil {
		fatal("promote admin", err)
	}
	fmt.Printf("existing user promoted to admin: id=%d email=%s\n", existing.ID, existing.Email)
}

func runGenkey() {
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		fatal("generate key", err)
	}
	fmt.Println(base64.StdEncoding.EncodeToString(b))
}

func connectWithRetry(ctx context.Context, dsn string, logger *slog.Logger, maxWait time.Duration) (*pgxpool.Pool, error) {
	deadline := time.Now().Add(maxWait)
	var lastErr error
	for attempt := 1; ; attempt++ {
		pool, err := db.Connect(ctx, dsn)
		if err == nil {
			return pool, nil
		}
		lastErr = err
		if time.Now().After(deadline) {
			return nil, lastErr
		}
		logger.Warn("database not ready; retrying", "attempt", attempt, "error", err)
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(time.Second):
		}
	}
}

func newLogger(level string) *slog.Logger {
	var lvl slog.Level
	switch level {
	case "debug":
		lvl = slog.LevelDebug
	case "warn":
		lvl = slog.LevelWarn
	case "error":
		lvl = slog.LevelError
	default:
		lvl = slog.LevelInfo
	}
	return slog.New(slog.NewJSONHandler(os.Stdout, &slog.HandlerOptions{Level: lvl}))
}

func fatal(msg string, err error) {
	fmt.Fprintf(os.Stderr, "freetoken: %s: %v\n", msg, err)
	os.Exit(1)
}

var _ = strconv.Itoa
