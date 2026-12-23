package service

import (
	"context"
	"log/slog"
	"sync"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
)

// AIGate is the kill switch (ai_settings.ai_enabled) as the provider client asks it before
// every request. It remembers the answer for aiGateMaxAge, and is closed whenever the
// switch cannot be read.
type AIGate struct {
	read func(context.Context) (bool, error)
	now  func() time.Time

	mu    sync.Mutex
	open  bool
	until time.Time // open is known until then
}

const (
	// How long after SetAiEnabled another server process may still use the old value.
	aiGateMaxAge = 5 * time.Second
	// How long a failed read counts as "off", so that calls do not queue up behind a dead database.
	aiGateRetry = time.Second
	aiGateRead  = 2 * time.Second
)

func NewAIGate(db *pgxpool.Pool) *AIGate {
	return &AIGate{now: time.Now, read: func(ctx context.Context) (enabled bool, err error) {
		err = db.QueryRow(ctx, `SELECT ai_enabled FROM ai_settings`).Scan(&enabled)
		return enabled, err
	}}
}

// Open reports whether anything may be sent to an AI provider now.
func (g *AIGate) Open(ctx context.Context) bool {
	if g == nil {
		return false
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.now().Before(g.until) {
		return g.open
	}
	started := g.now()
	readCtx, cancel := context.WithTimeout(ctx, aiGateRead)
	defer cancel()
	open, err := g.read(readCtx)
	if err != nil {
		slog.Error("AI kill switch not readable: treated as off", "error", err)
		g.open, g.until = false, g.now().Add(aiGateRetry)
		if ctx.Err() != nil { // the caller left: says nothing about the database
			g.until = time.Time{}
		}
		return false
	}
	g.open, g.until = open, started.Add(aiGateMaxAge)
	return open
}

// Changed makes the next Open read the switch again. Called after the change is committed;
// a read that began earlier holds the lock, so it cannot bring the old value back.
func (g *AIGate) Changed() {
	if g == nil {
		return
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	g.until = time.Time{}
}
