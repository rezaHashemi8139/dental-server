// Dental server: accounts, installations, database keys, patient records synced
// from the clinics, downloadable interface languages and updates for the desktop app.
// RPCs are defined in proto/ and served with ConnectRPC, which speaks the gRPC,
// gRPC-Web and Connect protocols over plain net/http.
package main

import (
	"context"
	"crypto/tls"
	"errors"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"connectrpc.com/connect"

	"dental-server/gen/dental/v1/dentalv1connect"
	"dental-server/internal/ai/disclosure"
	"dental-server/internal/ai/provider"
	"dental-server/internal/ai/provider/avalai"
	"dental-server/internal/config"
	"dental-server/internal/database"
	"dental-server/internal/languages"
	"dental-server/internal/logging"
	"dental-server/internal/releases"
	"dental-server/internal/secure"
	"dental-server/internal/service"
	"dental-server/internal/statuspage"
	"dental-server/internal/webpush"
)

// Set at build time: go build -ldflags "-X main.version=1.2.3"
var version = "0.1.0-dev"

func main() {
	// Before anything is logged: no secret may reach the log.
	logging.Setup(os.Stderr)
	defer logging.ExitOnPanic("main")
	if len(os.Args) > 1 && os.Args[1] == "migrate" {
		if err := migrate(); err != nil {
			slog.Error("migrate failed", "error", err)
			os.Exit(1)
		}
		return
	}
	if len(os.Args) > 1 && os.Args[1] == "create-admin" {
		if err := createAdmin(os.Args[2:]); err != nil {
			slog.Error("create-admin failed", "error", err)
			os.Exit(1)
		}
		return
	}
	if len(os.Args) > 1 && os.Args[1] == "rewrap-keys" {
		if err := rewrapKeys(); err != nil {
			slog.Error("rewrap-keys failed", "error", err)
			os.Exit(1)
		}
		return
	}
	if len(os.Args) > 1 && os.Args[1] == "try-topic-filter" {
		if err := tryTopicFilter(os.Args[2:]); err != nil {
			slog.Error("try-topic-filter failed", "error", err)
			os.Exit(1)
		}
		return
	}
	if len(os.Args) > 1 {
		slog.Error("unknown command", "command", os.Args[1])
		os.Exit(2)
	}
	if err := run(); err != nil {
		slog.Error("server stopped", "error", err)
		os.Exit(1)
	}
}

// loadConfig reads the settings and keeps the AI key out of the log from then on.
func loadConfig() (config.Config, error) {
	cfg, err := config.Load()
	logging.Protect(cfg.AvalAIKey)
	return cfg, err
}

func run() error {
	started := time.Now()
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	cfg, err := loadConfig()
	if err != nil {
		return err
	}

	// Does not wait for PostgreSQL: the server comes up anyway, keeps retrying in the
	// background and reports the problem on the status page until the database is ready.
	db, err := database.Start(ctx, cfg.DatabaseURL, database.WithMigrationURL(cfg.MigrationDatabaseURL))
	if err != nil {
		return err
	}
	defer db.Pool.Close()

	keys, err := secure.NewKeyWrapper(cfg.KeyEncryptionKey, cfg.PreviousKeyEncryptionKeys...)
	if err != nil {
		return err
	}
	if len(cfg.PreviousKeyEncryptionKeys) > 0 {
		slog.Warn("previous key-encryption keys are set: run `dental-server rewrap-keys`, then remove them",
			"count", len(cfg.PreviousKeyEncryptionKeys))
	}
	if cfg.PlainHTTP {
		slog.Warn("serving plain HTTP (PLAIN_HTTP=true): only for development, or behind a reverse proxy that serves HTTPS")
	}
	// The assistant's running turns are sealed with keys derived from the same secret.
	turnKeys, err := secure.NewTurnKeys(cfg.KeyEncryptionKey, cfg.PreviousKeyEncryptionKeys...)
	if err != nil {
		return err
	}
	signer, err := secure.NewSigner(cfg.SigningKey)
	if err != nil {
		return err
	}
	adminTokens, err := secure.NewTokenSigner(cfg.AdminTokenKey)
	if err != nil {
		return err
	}
	// Checked at startup: a broken language file must not ship.
	langs, err := languages.Load()
	if err != nil {
		return err
	}

	// Checked at startup too: a broken release.json must not ship. Reread when it changes.
	appReleases, err := releases.Open(cfg.UpdatesDir)
	if err != nil {
		return err
	}

	// Without a key the provider is listed as "missing credentials" and nothing is ever sent.
	aiGate := service.NewAIGate(db.Pool)
	avalAI, err := avalai.New(cfg.AvalAIBaseURL, cfg.AvalAIKey, aiGate.Open)
	if err != nil {
		return err
	}

	deps := &service.Deps{
		DB: db.Pool, Keys: keys, Signer: signer, AdminTokens: adminTokens, AdminSessionTTL: cfg.AdminSessionTTL,
		Attempts: service.NewAttempts(), Now: time.Now,
		AIProviders: []provider.Provider{avalAI}, AIGate: aiGate,
		AIDisclosure: disclosure.Current(),
		Releases:     appReleases,

		PatientLoginTestCode: cfg.PatientLoginTestCode,
	}
	if cfg.PatientLoginTestCode != "" {
		slog.Warn("anyone can log in to the patient portal as any patient with the test code (PATIENT_LOGIN_TEST_CODE): only for development")
	}
	if cfg.VAPIDPrivateKey != nil {
		if deps.PatientPush, err = webpush.New(cfg.VAPIDPrivateKey, cfg.VAPIDSubject); err != nil {
			return err
		}
	}
	if cfg.AvalAIKey.IsSet() {
		slog.Info("AI key set", "disclosure_approved", deps.AIDisclosure != nil)
	}

	// Outermost first: log everything, note the caller's address (for the limit on
	// password guessing), refuse desktop apps that must update first, reject invalid
	// input (before any database work), refuse calls while the database is not ready,
	// then check the session.
	interceptors := connect.WithInterceptors(
		loggingInterceptor(),
		service.ClientAddressInterceptor(cfg.ClientIPHeader),
		service.AppVersionInterceptor(appReleases),
		service.ValidateInterceptor(),
		service.ReadyInterceptor(db.NotReady),
		service.SessionInterceptor(deps),
	)

	mux := http.NewServeMux()
	mux.Handle(dentalv1connect.NewHealthServiceHandler(service.NewHealthService(db.Pool, version, db.NotReady, appReleases), interceptors))
	mux.Handle(dentalv1connect.NewInstallationServiceHandler(service.NewInstallationService(deps), interceptors))
	mux.Handle(dentalv1connect.NewAuthServiceHandler(service.NewAuthService(deps), interceptors))
	mux.Handle(dentalv1connect.NewMemberServiceHandler(service.NewMemberService(deps), interceptors))
	mux.Handle(dentalv1connect.NewSyncServiceHandler(service.NewSyncService(deps), interceptors))
	mux.Handle(dentalv1connect.NewPatientServiceHandler(service.NewPatientService(deps), interceptors))
	mux.Handle(dentalv1connect.NewSupplierServiceHandler(service.NewSupplierService(deps), interceptors))
	mux.Handle(dentalv1connect.NewBillingServiceHandler(service.NewBillingService(deps), interceptors))
	mux.Handle(dentalv1connect.NewLanguageServiceHandler(service.NewLanguageService(langs), interceptors))
	// A request can hold a recording, so the session is checked before its body is read.
	assistantPath, assistant := dentalv1connect.NewAssistantServiceHandler(service.NewAssistantService(deps, turnKeys, langs), interceptors,
		service.AssistantReadLimits())
	mux.Handle(assistantPath, service.GuardUploads(deps, appReleases, db.NotReady, assistant))
	// Deletes the content of turns that are over.
	go service.CleanAssistantTurns(ctx, deps, db.NotReady)
	// The ledger, the exact costs and the monthly statements.
	go service.RunAiBilling(ctx, deps, db.NotReady)
	// Compares AvalAI's account with our own calls, and switches AI off when money is missing.
	go service.RunAiSpendChecks(ctx, deps, db.NotReady)
	// Tells patients about their appointments.
	if deps.PatientPush != nil {
		go service.RunPatientPush(ctx, deps, db.NotReady)
	}
	// The desktop app's updater: release info, installers and the speech model (plain HTTP, no session).
	releases.Register(mux, appReleases, signer)
	// The public website's list of clinics (plain HTTP, no session).
	mux.Handle(service.PublicClinicsPattern, service.PublicClinicsHandler(db.Pool, db.NotReady))
	// The admin panel has its own sessions: AdminSessionInterceptor instead of SessionInterceptor.
	mux.Handle(dentalv1connect.NewAdminServiceHandler(service.NewAdminService(deps), connect.WithInterceptors(
		loggingInterceptor(),
		service.ClientAddressInterceptor(cfg.ClientIPHeader),
		service.ValidateInterceptor(),
		service.ReadyInterceptor(db.NotReady),
		service.AdminSessionInterceptor(deps),
	)))
	// So has the patient portal.
	mux.Handle(dentalv1connect.NewPatientPortalServiceHandler(service.NewPatientPortalService(deps), connect.WithInterceptors(
		loggingInterceptor(),
		service.ClientAddressInterceptor(cfg.ClientIPHeader),
		service.ValidateInterceptor(),
		service.ReadyInterceptor(db.NotReady),
		service.PatientSessionInterceptor(deps),
	)))
	// Status page for people and uptime monitors. Raw errors only without TLS (development).
	mux.Handle("GET /{$}", &statuspage.Handler{DB: db.Pool, NotReady: db.NotReady, Version: version, Started: started, ShowErrors: !cfg.TLS()})

	var handler http.Handler = mux
	if cfg.TLS() {
		handler = strictTransportSecurity(mux)
	}
	server := &http.Server{
		Addr:              cfg.Addr,
		Handler:           handler,
		ReadHeaderTimeout: 10 * time.Second,
		// gRPC needs HTTP/2. Over TLS it is negotiated; without TLS (development) allow h2c.
		Protocols: protocols(cfg.TLS()),
		// TLS 1.2 or later only; Go picks strong cipher suites by itself.
		TLSConfig: &tls.Config{MinVersion: tls.VersionTLS12},
	}

	errs := make(chan error, 1)
	go func() {
		defer logging.ExitOnPanic("listener")
		slog.Info("server listening", "addr", cfg.Addr, "tls", cfg.TLS(), "version", version)
		if cfg.TLS() {
			errs <- server.ListenAndServeTLS(cfg.TLSCertFile, cfg.TLSKeyFile)
		} else {
			errs <- server.ListenAndServe()
		}
	}()

	select {
	case err := <-errs:
		if !errors.Is(err, http.ErrServerClosed) {
			return err
		}
	case <-ctx.Done():
		slog.Info("shutting down")
	}

	shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	return server.Shutdown(shutdownCtx)
}

// strictTransportSecurity tells browsers (the admin panel) to use only HTTPS for
// this host from now on, so a later plain http:// link cannot be intercepted.
func strictTransportSecurity(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Strict-Transport-Security", "max-age=63072000")
		next.ServeHTTP(w, r)
	})
}

func protocols(useTLS bool) *http.Protocols {
	p := new(http.Protocols)
	p.SetHTTP1(true)
	if useTLS {
		p.SetHTTP2(true)
	} else {
		p.SetUnencryptedHTTP2(true)
	}
	return p
}

// loggingInterceptor logs every RPC with its duration and error code.
func loggingInterceptor() connect.UnaryInterceptorFunc {
	return func(next connect.UnaryFunc) connect.UnaryFunc {
		return func(ctx context.Context, req connect.AnyRequest) (connect.AnyResponse, error) {
			start := time.Now()
			res, err := next(ctx, req)
			attrs := []any{"procedure", req.Spec().Procedure, "duration", time.Since(start)}
			if err != nil {
				slog.Warn("rpc failed", append(attrs, "code", connect.CodeOf(err), "error", err)...)
			} else {
				slog.Info("rpc", attrs...)
			}
			return res, err
		}
	}
}
