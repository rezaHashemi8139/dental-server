//go:build aidev

package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net"
	"os"
	"strings"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"dental-server/internal/ai/provider"
	"dental-server/internal/ai/provider/avalai"
	"dental-server/internal/config"
	"dental-server/internal/logging"
	"dental-server/internal/service"
)

// Two commands for the local trial of the AI assistant, only in builds with the tag aidev:
//
//	dental-server ai-dev-on -admin root -model NAME -daily-cap-toman N -toman-per-usd N -markup-percent N
//		-max-calls-per-turn N -max-output-tokens N -turns-per-minute N [-clinic ID]
//	dental-server ai-dev-off -admin root
//
// They work only on the database dental_gateway on this computer, with the server's own
// login. Such a build is never given to anyone.

const (
	aiDevDatabase = "dental_gateway"
	aiDevLogin    = "dental_app"
)

// An init function, so that main.go has no trace of the commands.
func init() {
	if len(os.Args) < 2 || (os.Args[1] != "ai-dev-on" && os.Args[1] != "ai-dev-off") {
		return
	}
	logging.Setup(os.Stderr)
	defer logging.ExitOnPanic("ai-dev")
	if err := aiDev(os.Args[1], os.Args[2:]); err != nil {
		slog.Error(os.Args[1]+" failed", "error", err)
		os.Exit(1)
	}
	os.Exit(0)
}

func aiDev(command string, args []string) error {
	var o service.AIDevOptions
	flags := flag.NewFlagSet(command, flag.ContinueOnError)
	flags.StringVar(&o.Admin, "admin", "", "username of an existing administrator; the audit names him")
	if command == "ai-dev-on" {
		flags.StringVar(&o.ClinicID, "clinic", "", "id of the clinic, when there is more than one")
		flags.StringVar(&o.Model, "model", "", "AvalAI's name of the model")
		flags.Int64Var(&o.DailyCapToman, "daily-cap-toman", 0, "most that all calls of a day may cost")
		flags.Int64Var(&o.TomanPerUSD, "toman-per-usd", 0, "exchange rate; rather too high than too low")
		flags.Int64Var(&o.MarkupPercent, "markup-percent", -1, "added to the cost for the owner's charge")
		flags.Int64Var(&o.MaxCallsPerTurn, "max-calls-per-turn", 0, "at most 4")
		flags.Int64Var(&o.MaxOutputTokensPerCall, "max-output-tokens", 0, "at most 2048")
		flags.Int64Var(&o.UserTurnsPerMinute, "turns-per-minute", 0, "at most 6")
	}
	if err := flags.Parse(args); err != nil {
		return err
	}
	if flags.NArg() > 0 {
		return errors.New("unexpected argument after the options")
	}

	cfg, err := loadConfig()
	if err != nil {
		return err
	}
	poolConfig, err := checkAiDevConfig(cfg)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	// Not database.Open: these commands never apply a migration.
	db, err := pgxpool.NewWithConfig(ctx, poolConfig)
	if err != nil {
		return errors.New("connect to the database")
	}
	defer db.Close()
	var name, login, session string
	if err := db.QueryRow(ctx, `SELECT current_database(), current_user, session_user`).Scan(&name, &login, &session); err != nil {
		return fmt.Errorf("reach the database: %w", err)
	}
	if name != aiDevDatabase || login != aiDevLogin || session != aiDevLogin {
		return fmt.Errorf("connected to %q as %q: only %q as %q is allowed", name, login, aiDevDatabase, aiDevLogin)
	}

	gate := service.NewAIGate(db)
	avalAI, err := avalai.New(cfg.AvalAIBaseURL, cfg.AvalAIKey, gate.Open)
	if err != nil {
		return err
	}
	deps := &service.Deps{DB: db, Now: time.Now, AIProviders: []provider.Provider{avalAI}, AIGate: gate}
	if command == "ai-dev-off" {
		if err := service.AIDevOff(ctx, deps, o.Admin); err != nil {
			return err
		}
		fmt.Fprintln(os.Stderr, "AI is off.")
		return nil
	}
	summary, err := service.AIDevOn(ctx, deps, o)
	if err != nil {
		return err
	}
	fmt.Fprintln(os.Stderr, summary)
	return nil
}

// checkAiDevConfig allows only the trial's database, login and address. It looks at the
// settings as the database driver reads them, so PGHOST and the like are covered too.
func checkAiDevConfig(cfg config.Config) (*pgxpool.Config, error) {
	if cfg.MigrationDatabaseURL != "" {
		return nil, errors.New("MIGRATION_DATABASE_URL is set: this command must not have the owner's login")
	}
	host, _, err := net.SplitHostPort(cfg.Addr)
	if err != nil || !isLoopback(host) {
		return nil, errors.New("ADDR must be an address of this computer only, such as 127.0.0.1:8090")
	}
	pool, err := pgxpool.ParseConfig(cfg.DatabaseURL)
	if err != nil {
		return nil, errors.New("DATABASE_URL is not a connection string") // the error itself could quote it
	}
	conn := pool.ConnConfig
	if conn.Database != aiDevDatabase {
		return nil, fmt.Errorf("DATABASE_URL must name the database %q", aiDevDatabase)
	}
	if conn.User != aiDevLogin {
		return nil, fmt.Errorf("DATABASE_URL must use the login %q", aiDevLogin)
	}
	hosts := []string{conn.Host}
	for _, fallback := range conn.Fallbacks {
		hosts = append(hosts, fallback.Host)
	}
	for _, host := range hosts {
		if !isLoopback(host) {
			return nil, errors.New("DATABASE_URL must name only this computer (127.0.0.1)")
		}
	}
	return pool, nil
}

func isLoopback(host string) bool {
	if strings.EqualFold(host, "localhost") {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}
