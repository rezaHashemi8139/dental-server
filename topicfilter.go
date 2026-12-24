package main

import (
	"context"
	"errors"
	"flag"
	"os"
	"os/signal"
	"time"

	"dental-server/internal/ai/provider"
	"dental-server/internal/ai/provider/avalai"
	"dental-server/internal/database"
	"dental-server/internal/service"
)

// tryTopicFilter asks the assistant's topic filter about sentences from a file, before the
// filter is switched on:
//
//	dental-server try-topic-filter -file sentences.txt
//
// The calls are real and paid. See service.TryTopicFilter for the file and the result.
func tryTopicFilter(args []string) error {
	flags := flag.NewFlagSet("try-topic-filter", flag.ContinueOnError)
	path := flags.String("file", "", `UTF-8 text with lines "inside: ..." and "outside: ..."`)
	if err := flags.Parse(args); err != nil {
		return err
	}
	if *path == "" {
		flags.Usage()
		return errors.New("-file is required")
	}
	file, err := os.Open(*path)
	if err != nil {
		return err
	}
	defer file.Close()

	cfg, err := loadConfig()
	if err != nil {
		return err
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()
	db, err := database.Open(ctx, cfg.DatabaseURL, database.WithMigrationURL(cfg.MigrationDatabaseURL))
	if err != nil {
		return err
	}
	defer db.Close()
	gate := service.NewAIGate(db)
	avalAI, err := avalai.New(cfg.AvalAIBaseURL, cfg.AvalAIKey, gate.Open)
	if err != nil {
		return err
	}
	deps := &service.Deps{DB: db, Now: time.Now, AIProviders: []provider.Provider{avalAI}, AIGate: gate}
	return service.TryTopicFilter(ctx, deps, file, os.Stdout)
}
