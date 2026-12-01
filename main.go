package main

import (
	"bytes"
	"context"
	"log"
	"log/slog"
	"os"
	"os/signal"
	"path/filepath"
	"sync"
	"syscall"
	"time"

	"github.com/gofiber/fiber/v2"
	"github.com/gofiber/fiber/v2/middleware/cors"
	"github.com/gofiber/fiber/v2/middleware/helmet"
	pdfcpu "github.com/pdfcpu/pdfcpu/pkg/api"

	"ta-payment-back/internal/audit"
	"ta-payment-back/internal/auth"
	"ta-payment-back/internal/config"
	"ta-payment-back/internal/db"
	"ta-payment-back/internal/demo"
	"ta-payment-back/internal/errtrack"
	"ta-payment-back/internal/handler"
	"ta-payment-back/internal/mail"
	"ta-payment-back/internal/pii"
	"ta-payment-back/internal/rbac"
	"ta-payment-back/internal/scheduler"
	"ta-payment-back/internal/service"
	"ta-payment-back/internal/storage"
	"ta-payment-back/internal/telemetry"
)

// proxyHeader decides whether c.IP() reads X-Forwarded-For at all.
//
// Returning "" makes fiber use the socket address, which is the only address
// that means anything when there is no proxy in front whose header can be
// trusted. See the ProxyHeader comment in the fiber config for the audit-trail
// bug this fixes.
func proxyHeader(trusted []string) string {
	if len(trusted) == 0 {
		return ""
	}
	return fiber.HeaderXForwardedFor
}

// initLogging installs the process-wide structured logger.
//
// JSON in production because the lines are read by a log collector and by grep
// with a filter, never by eye; text in development because they are read by eye
// and nothing else. LOG_LEVEL raises or lowers the floor without a rebuild —
// during an incident "give me debug for an hour" should not need a deploy.
func initLogging(env string) {
	level := slog.LevelInfo
	if v := os.Getenv("LOG_LEVEL"); v != "" {
		_ = level.UnmarshalText([]byte(v))
	}
	opts := &slog.HandlerOptions{Level: level}
	var h slog.Handler = slog.NewTextHandler(os.Stdout, opts)
	if env == "production" {
		h = slog.NewJSONHandler(os.Stdout, opts)
	}
	logger := slog.New(telemetry.NewLogHandler(h)).With("service", "ta-payment-api", "environment", env, "release", os.Getenv("SENTRY_RELEASE"))
	slog.SetDefault(logger)
	// The standard log package still has ~100 call sites in this codebase and
	// third-party libraries write to it too. Routing it through slog means one
	// stream, one format, one place to point a collector — rather than half the
	// output being structured and half of it not.
	slog.SetLogLoggerLevel(slog.LevelInfo)
}

func main() {
	// pdfcpu writes a config.yml under os.UserConfigDir() the first time any
	// call builds a default configuration, and it reports failure to create
	// that directory by PANICKING (model.NewDefaultConfiguration → fault.Fail),
	// not by returning an error. In the container the app runs as `nobody`,
	// whose home is /, so the write landed on /.config and every creditor-form
	// render died with "pdfcpu: config problem: mkdir /.config: permission
	// denied" — a stack trace rendered into the page where the PDF should be.
	//
	// Nothing here customises pdfcpu, so the config file has no purpose: this
	// tells pdfcpu to use its compiled-in defaults and never touch the disk.
	// The one documented side effect is that user fonts become unavailable,
	// which costs us nothing — the only pdfcpu text is the Helvetica watermark
	// in internal/watermark, a core font. Thai text is drawn by gopdf with its
	// own TTF registration and never goes through pdfcpu at all.
	//
	// Must run before the first NewDefaultConfiguration call. All three call
	// sites (pdfgen.normalizedTemplate, service.mergePDFs, watermark.applyPDF)
	// are inside request handlers, so main() is early enough.
	pdfcpu.DisableConfigDir()

	cfg, err := config.Load()
	if err != nil {
		log.Fatalf("config: %v", err)
	}
	initLogging(cfg.AppEnv)
	// Before anything else can fail at request time. A no-op without
	// SENTRY_DSN; see internal/errtrack for what an event does and does not
	// carry.
	if err := errtrack.Init(errtrack.Options{
		DSN:         cfg.SentryDSN,
		Environment: cfg.SentryEnvironment,
		Release:     cfg.SentryRelease,
	}); err != nil {
		// A typo in the DSN must not keep the API down; it only costs the
		// error reports, and this line says so.
		slog.Error("errtrack init failed, continuing without error reporting", "error", err)
	}
	defer errtrack.Flush(5 * time.Second)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if shutdown, err := telemetry.Start(ctx, cfg.AppEnv, cfg.SentryRelease); err != nil {
		slog.Error("telemetry_start_failed", "error", err)
	} else {
		defer func() {
			flush, done := context.WithTimeout(context.Background(), 5*time.Second)
			defer done()
			_ = shutdown(flush)
		}()
	}

	pool, err := db.Connect(ctx, cfg.DatabaseURL)
	if err != nil {
		log.Fatalf("db: %v", err)
	}
	defer pool.Close()
	telemetry.ObservePool(pool)

	migrationDir := os.Getenv("MIGRATIONS_DIR")
	if migrationDir == "" {
		migrationDir = "./migrations"
	}
	if cfg.AutoMigrate {
		if err := db.Migrate(ctx, pool, migrationDir); err != nil {
			log.Fatalf("migrate: %v", err)
		}
	} else if err := db.CheckMigrations(ctx, pool, migrationDir); err != nil {
		log.Fatalf("schema readiness: %v", err)
	}

	var encKey []byte
	if cfg.TADocsEncKey != "" {
		encKey, err = storage.ParseKeyFromBase64(cfg.TADocsEncKey)
		if err != nil {
			log.Fatalf("TA_DOCS_ENC_KEY: %v", err)
		}
	} else {
		log.Printf("WARN: TA_DOCS_ENC_KEY not set — uploaded TA documents will be stored unencrypted")
	}
	store, err := storage.NewLocalWithKey(cfg.UploadDir, encKey)
	if err != nil {
		log.Fatalf("storage: %v", err)
	}

	// PII_ENC_KEY is validated as present by config.Load — parse it the same
	// way as TA_DOCS_ENC_KEY (32 bytes, hex or base64), but into its own
	// cipher. See internal/pii for why this is a separate key from encKey.
	piiKey, err := storage.ParseKeyFromBase64(cfg.PIIEncKey)
	if err != nil {
		log.Fatalf("PII_ENC_KEY: %v", err)
	}
	piiCipher, err := pii.New(piiKey)
	if err != nil {
		log.Fatalf("pii: %v", err)
	}

	// TOTP_ENC_KEY is validated as present by config.Load, same as
	// PII_ENC_KEY — a deliberately separate key/cipher pair, see
	// config.Config.TOTPEncKey's doc comment for why.
	totpKey, err := storage.ParseKeyFromBase64(cfg.TOTPEncKey)
	if err != nil {
		log.Fatalf("TOTP_ENC_KEY: %v", err)
	}
	totpCipher, err := pii.New(totpKey)
	if err != nil {
		log.Fatalf("pii (totp): %v", err)
	}

	if cfg.AppEnv == "production" && (bytes.Equal(piiKey, totpKey) || bytes.Equal(piiKey, encKey) || bytes.Equal(totpKey, encKey)) {
		log.Fatal("PII, TOTP and document encryption keys must be distinct in production")
	}

	mailer := mail.New(cfg)
	auditor := audit.New(pool)
	tokens := auth.NewTokenService(cfg.JWTSecret, cfg.JWTIssuer)

	services := service.NewContainer(pool, store, mailer, auditor, cfg, piiCipher, totpCipher)

	if cfg.AppEnv == "production" && len(cfg.TrustedProxyIPs) == 0 {
		// Not fatal — the app still runs correctly for cookie security (that's
		// derived from AppBaseURL, not this). But every caller's c.IP() will
		// collapse to the Next.js hop's address, silently defeating the per-IP
		// login rate limiter (router.go) and mislabeling every audit log IP.
		log.Printf("WARN: APP_ENV=production but TRUSTED_PROXY_IPS is empty — " +
			"c.IP() will return the Next.js proxy's address for every request, " +
			"not the real client. Set TRUSTED_PROXY_IPS to the Next.js server's " +
			"IP/CIDR to fix per-IP rate limiting and audit-log IPs.")
	}

	app := fiber.New(fiber.Config{
		AppName: "TA Payment API",
		// Signed edit views accompany forms and multi-course approval batches.
		ReadBufferSize: 32 * 1024,
		ReadTimeout:    30 * time.Second,
		WriteTimeout:   60 * time.Second,
		BodyLimit:      32 * 1024 * 1024,
		ErrorHandler:   handler.ErrorHandler,
		// Without this, fasthttp falls back to ReadTimeout (30s) as the
		// keep-alive idle timeout too (see its idleTimeout()) — too short
		// against Next.js's rewrite proxy, which pools persistent connections
		// to this backend and can leave one sitting idle well past 30s
		// between requests (confirmed live: 244 "Failed to proxy ... Error:
		// write ECONNRESET" entries in the frontend container's own log,
		// 2026-09-15 09:38–09:47 UTC, every one of them the backend closing a
		// pooled connection out from under Next mid-reuse — this is what a
		// ZAP scan misreported as SQL Injection on two upload endpoints: a
		// bare "Internal Server Error" from Next's proxy layer, never a
		// request this process ever saw — its own access log has no trace of
		// any of the 244). 120s comfortably outlasts the proxy's own pool
		// idle window, so this backend is never the one racing to close first.
		IdleTimeout: 120 * time.Second,
		// See config.TrustedProxyIPs: only a listed peer's X-Forwarded-For is
		// honoured, so c.IP() resolves to the real browser IP instead of the
		// Next.js hop's — everyone else's copy of the header is ignored.
		EnableTrustedProxyCheck: len(cfg.TrustedProxyIPs) > 0,
		TrustedProxies:          cfg.TrustedProxyIPs,
		// ProxyHeader is set ONLY when there is a trusted proxy to read it
		// from. It used to be set unconditionally, and that is why every one of
		// the 407 audit rows on the live database had a NULL ip while 141 of
		// them had a user agent: with no trusted-proxy list fiber trusts every
		// peer, takes c.IP() from X-Forwarded-For, and — its own comment —
		// returns that header "even if it is empty or invalid". Nothing sends
		// the header in dev, so c.IP() was the empty string, every time.
		//
		// The same default was worse than useless in production: with the
		// header unvalidated and every peer trusted, any client could put any
		// string in X-Forwarded-For and have it stored verbatim as the source
		// address of their own actions.
		ProxyHeader: proxyHeader(cfg.TrustedProxyIPs),
		// Belt and braces behind that: with validation on, a header that is
		// absent or not an IP falls back to the real socket address instead of
		// being passed through.
		EnableIPValidation: true,
	})
	var requests sync.WaitGroup
	app.Use(func(c *fiber.Ctx) error {
		requests.Add(1)
		defer requests.Done()
		return c.Next()
	})
	// Order matters. RequestID is first so that everything below it — including
	// a panic recovered above, and the access log's own line — can name the
	// request. AccessLog wraps the rest so its duration covers the real work.
	app.Use(handler.RequestID())
	app.Use(handler.AccessLog())
	// Recovery must be INSIDE the logger/trace so panics return through both.
	app.Use(handler.Recover())
	app.Use(handler.TranslateErrors())
	app.Use(handler.TranslateFields())
	app.Use(helmet.New(helmet.Config{
		ContentTypeNosniff: "nosniff",
		XFrameOptions:      "SAMEORIGIN",
		ReferrerPolicy:     "strict-origin-when-cross-origin",
		// HSTS is deliberately NOT set here. This process is two hops behind
		// the browser (browser → TLS-terminating reverse proxy → Next.js →
		// here), so it never reliably knows whether the original connection
		// was HTTPS — see config.TrustedProxyIPs for the same problem applied
		// to the cookie Secure flag. Set HSTS at the reverse proxy (closest to
		// the browser) or in ta_payment_front/next.config.ts (see headers()).
		//
		// CrossOriginResourcePolicy is overridden from fiber's default
		// ("same-origin") to "cross-origin": same-origin is enforced by the
		// browser independently of CORS and would silently break the
		// documented cross-origin upload path (UPLOAD_ORIGIN in
		// ta_payment_front/app/lib/api.ts) whenever NEXT_PUBLIC_API_ORIGIN is
		// configured.
		//
		// Cross-Origin-Embedder-Policy is "unsafe-none" (the browser's own
		// default, i.e. no policy) rather than fiber's "require-corp". This
		// API DOES serve documents: the inline PDFs — the staff review
		// preview embedded by PdfFrame's <iframe>, the creditor form, the
		// TA's own uploads. Chromium's PDF viewer loads its own resources
		// into that document, and require-corp blocks them, so Edge/Chrome
		// showed staff a blank white page instead of the file. COEP only
		// buys cross-origin isolation (SharedArrayBuffer and friends), which
		// nothing here uses. Opener-Policy stays at fiber's "same-origin".
		CrossOriginEmbedderPolicy: "unsafe-none",
		CrossOriginResourcePolicy: "cross-origin",
	}))
	app.Use(cors.New(cors.Config{
		AllowOrigins:     cfg.CORSOrigins,
		AllowCredentials: true,
		AllowHeaders:     "Origin,Content-Type,Accept,Authorization,X-Edit-Views,Idempotency-Key",
		ExposeHeaders:    "X-Edit-Views,Content-Disposition,X-Request-Id,X-Trace-Id,X-Edge-Request-Id",
		AllowMethods:     "GET,POST,PUT,PATCH,DELETE,OPTIONS",
	}))
	// Second layer of CSRF defence, under the cookie's own SameSite=Lax — see
	// handler.OriginCheck's doc comment for why this reuses CORS_ORIGINS and
	// why it cannot reject requests with no Origin/Referer at all.
	app.Use(handler.OriginCheck(cfg.CORSOrigins))

	if cfg.DemoMode {
		// A browser that has ever logged into the demo sandbox carries
		// "demo_access_token"/"demo_base_path" cookies at Path "/" (see
		// internal/demo/auth.go) — root-scoped on purpose, so the Next.js
		// server can read them for ANY page (see that file's doc comment).
		// Left alone, those cookies survive a completely unrelated REAL
		// login: ta_payment_front/app/lib/session.ts's resolveSession()
		// checks them FIRST, so a fresh, successful login to production in
		// that same browser would still have every subsequent
		// server-rendered page quietly querying the (possibly stale or
		// gone) demo workspace instead of the account that just logged in
		// — surfacing as pages 404ing right after a login that itself
		// reported success. Clearing the demo cookies here, symmetrically
		// with demo.LoginHandler.Login clearing "access_token" on the way
		// in, is what keeps the two sessions from ever fighting over which
		// one a page load belongs to.
		// Scoped to /api/v1/auth (not a bare app.Use) so this runs only where
		// it's relevant, not on every request the process ever serves —
		// including, previously, every request inside the demo sandbox
		// itself. The inner switch narrows further, to just login/logout
		// specifically (not e.g. /api/v1/auth/heartbeat).
		app.Use("/api/v1/auth", func(c *fiber.Ctx) error {
			err := c.Next()
			switch c.Path() {
			case "/api/v1/auth/login", "/api/v1/auth/logout":
				for _, name := range []string{demo.CookieName, demo.BasePathCookieName} {
					c.Cookie(&fiber.Cookie{
						Name: name, Value: "", HTTPOnly: true, SameSite: "Lax",
						Secure: cfg.CookieSecure, Path: demo.CookiePath, Expires: time.Now().Add(-time.Hour),
					})
				}
			}
			return err
		})
	}

	handler.Mount(app, services, tokens, rbac.New(pool), auditor)

	// Permanent onboarding sandbox — see docs/PLAN-demo-sandbox.md and
	// config.DemoDatabaseURL's doc comment. DEMO_MODE defaults to false, so
	// most deployments never open a second database connection, provision a
	// slot, or mount a single extra route. When it's on, everything demo
	// touches lives in its OWN database (DemoDatabaseURL) — self-provisioned
	// here if it doesn't exist yet, never the production `pool` above. Must
	// run before app.Listen: Fiber route registration is not safe once the
	// app is serving live traffic (see demo.Mount's doc comment), so every
	// slot is migrated and mounted here, up front, rather than lazily on
	// someone's first visit.
	if cfg.DemoMode {
		if cfg.AutoMigrate {
			if err := db.EnsureDatabase(ctx, cfg.DemoDatabaseURL); err != nil {
				log.Fatalf("demo: provisioning database: %v", err)
			}
		}
		demoPool, err := db.Connect(ctx, cfg.DemoDatabaseURL)
		if err != nil {
			log.Fatalf("demo: connecting to database: %v", err)
		}
		defer demoPool.Close()
		// citext (demo_workspaces.owner_email, demo_authorized_testers.email)
		// normally arrives via migrations/0001_init, which only ever runs
		// per-slot (inside Bootstrap, below) — on a BRAND NEW demo database
		// the registry migration right after this would be the first thing
		// to touch it, before any slot has run 0001_init to install it.
		// Idempotent and per-DATABASE (not per-schema), so every later
		// per-slot 0001_init run just sees it already there and skips it.
		if cfg.AutoMigrate {
			for _, ext := range []string{"pgcrypto", "citext"} {
				if _, err := demoPool.Exec(ctx, `CREATE EXTENSION IF NOT EXISTS "`+ext+`"`); err != nil {
					log.Fatalf("demo: enabling %s: %v", ext, err)
				}
			}
			// The registry (demo_workspaces, demo_authorized_testers) — its own
			// small migration set, applied only here, never against the real
			// migrationDir/production pool. See migrations/demo_registry's own
			// doc comment for why this is a separate directory rather than just
			// more files in migrationDir.
			if err := db.Migrate(ctx, demoPool, filepath.Join(migrationDir, "demo_registry")); err != nil {
				log.Fatalf("demo: migrating registry: %v", err)
			}
		} else if err := db.CheckMigrations(ctx, demoPool, filepath.Join(migrationDir, "demo_registry")); err != nil {
			log.Fatalf("demo registry readiness: %v", err)
		}
		mgr, err := demo.Bootstrap(ctx, demoPool, cfg, piiCipher, totpCipher, encKey, migrationDir)
		if err != nil {
			log.Fatalf("demo: %v", err)
		}
		defer mgr.Close()
		demo.Mount(app, mgr)
		// Who is ALLOWED into the sandbox is managed from the real app
		// (/staff/settings), not from inside it — see MountAdmin's own doc
		// comment for why these routes register on the production router
		// group instead of under demo.Mount's /api/demo prefix.
		demo.MountAdmin(app, services, tokens, demoPool, mgr)
	}

	go func() {
		if err := app.Listen(":" + cfg.Port); err != nil {
			log.Fatalf("listen: %v", err)
		}
	}()
	log.Printf("TA Payment API listening on :%s", cfg.Port)
	// Said once at startup because "no KKU button on /login" otherwise
	// needs a curl to /auth/sso/url to tell a missing credential from a bug.
	if cfg.SSOEnabled {
		log.Printf("sso: enabled — login %s, callback %s", services.SSO.LoginURL(), cfg.SSORedirect)
	} else {
		log.Printf("sso: disabled — KKU_SSO_APP_ID, KKU_SSO_CLIENT_ID and KKU_SSO_CLIENT_SECRET must all be set")
	}

	// Background sweep for scheduled-but-not-yet-fanned-out announcements.
	// Lazy fanout on GET /announcements handles the common case; this loop
	// covers windows where no one is reading, so a scheduled 08:00 post
	// still lands in inboxes if the office opens at 08:15.
	var workers sync.WaitGroup
	startWorker := func(run func(context.Context)) {
		workers.Add(1)
		go func() { defer workers.Done(); run(ctx) }()
	}
	startWorker(services.Announce.RunScheduler)

	// Retention sweep: delete on-disk blobs 7 days after approval and mark
	// file_deleted_at on the row for audit. See docs_review.go.
	startWorker(services.Docs.RunRetention)
	startWorker(func(ctx context.Context) { services.Support.RunFileGC(ctx, services.Storage) })
	if !cfg.IsDemoSlot {
		startWorker(func(ctx context.Context) { services.Support.RunEmails(ctx, services.SendSupportEmail) })
		startWorker(func(ctx context.Context) {
			services.Support.RunProblemReportEmails(ctx, services.SendProblemReportEmail)
		})
	}
	startWorker(services.RunOperationalMetrics)
	if cfg.AsyncNotifications {
		startWorker(services.Notify.RunOutbox)
	}

	// Monthly submission-period scheduler: hourly reminders + daily auto-close.
	// Runs in-process; extract to cmd/scheduler if the reminder volume grows.
	startWorker(scheduler.New(services).Run)

	// Finalise any TA request whose TAs have all filed their timetables while
	// the server was down. The fast path is the trigger on the TA's own save
	// (WorkloadService.ReplaceClasses); this catches what that missed. Requests
	// still waiting on someone are left untouched — 'submitted' is a valid
	// resting state under the deferred-decision model.
	if n, err := services.TARequest.SweepPendingRequests(ctx); err != nil {
		log.Printf("ta_request sweep warning: %v", err)
	} else if n > 0 {
		log.Printf("ta_request sweep: finalised %d pending request(s)", n)
	}

	sig := make(chan os.Signal, 1)
	signal.Notify(sig, os.Interrupt, syscall.SIGTERM)
	<-sig
	log.Println("shutting down...")
	signal.Stop(sig)
	// Stop accepting work, drain requests, then stop/join workers before any
	// deferred database pool close. SMTP has a bounded transport deadline.
	if err := app.ShutdownWithTimeout(30 * time.Second); err != nil {
		log.Printf("HTTP drain deadline reached: %v", err)
	}
	cancel()
	requests.Wait()
	service.ShutdownBackgroundJobs()
	workers.Wait()
}
