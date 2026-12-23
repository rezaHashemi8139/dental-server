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
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"dental-server/internal/ai/provider"
	"dental-server/internal/ai/provider/avalai"
	"dental-server/internal/config"
	"dental-server/internal/logging"
	"dental-server/internal/service"
)

// Commands for the local trial of the AI assistant, only in builds with the tag aidev:
//
//	dental-server ai-dev-on -admin root -model NAME -daily-cap-toman N -toman-per-usd N -markup-percent N
//		-max-calls-per-turn N -max-output-tokens N -turns-per-minute N [-clinic ID]
//	dental-server ai-dev-off -admin root
//	dental-server ai-dev-cap -admin root -daily-cap-toman N    another daily cap, nothing else
//	dental-server ai-dev-cost                                  recorded cost of the latest turn
//
// They work only on the database dental_gateway on this computer, with the server's own
// login. Such a build is never given to anyone.

const (
	aiDevDatabase = "dental_gateway"
	aiDevLogin    = "dental_app"
)

// An init function, so that main.go has no trace of the commands.
func init() {
	if len(os.Args) < 2 || !strings.HasPrefix(os.Args[1], "ai-dev-") {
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
	if command != "ai-dev-cost" {
		flags.StringVar(&o.Admin, "admin", "", "username of an existing administrator; the audit names him")
	}
	if command == "ai-dev-on" || command == "ai-dev-cap" {
		flags.Func("daily-cap-toman", "most that all calls of a day may cost; 0.1 lets no call through", func(text string) (err error) {
			o.DailyCapRials, err = rialsFromToman(text)
			return err
		})
	}
	switch command {
	case "ai-dev-off", "ai-dev-cap", "ai-dev-cost":
	default:
		return errors.New("unknown command")
	case "ai-dev-on":
		flags.StringVar(&o.ClinicID, "clinic", "", "id of the clinic, when there is more than one")
		flags.StringVar(&o.Model, "model", "", "AvalAI's name of the model")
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
	deps := &service.Deps{DB: db, Now: time.Now, AIGate: gate, AIAllowedClinics: cfg.AIAllowedClinics}
	var summary string
	switch command {
	case "ai-dev-on":
		// Only now, after every check above. As a provider.Provider it cannot send a chat.
		var avalAI provider.Provider
		if avalAI, err = avalai.New(cfg.AvalAIBaseURL, cfg.AvalAIKey, gate.Open); err != nil {
			return err
		}
		deps.AIProviders = []provider.Provider{avalAI}
		summary, err = service.AIDevOn(ctx, deps, o)
	case "ai-dev-cap":
		summary, err = service.AIDevCap(ctx, deps, o.Admin, o.DailyCapRials)
	case "ai-dev-cost":
		summary, err = service.AIDevCost(ctx, deps)
	default:
		summary, err = "AI is off.", service.AIDevOff(ctx, deps, o.Admin)
	}
	if err != nil {
		return err
	}
	fmt.Fprintln(os.Stderr, summary)
	return nil
}

var tomanPattern = regexp.MustCompile(`^[0-9]{1,8}(\.[0-9])?$`)

// rialsFromToman reads an amount such as 100000 or 0.1.
func rialsFromToman(text string) (int64, error) {
	if !tomanPattern.MatchString(text) {
		return 0, errors.New("must be a number of toman, with at most one decimal")
	}
	whole, tenth, _ := strings.Cut(text, ".")
	if tenth == "" {
		tenth = "0"
	}
	return strconv.ParseInt(whole+tenth, 10, 64)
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
