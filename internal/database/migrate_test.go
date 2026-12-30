package database

import (
	"context"
	"errors"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/jackc/pgx/v5/stdlib"
)

// The version before the AI gateway's migrations (00040 to 00047).
const beforeAI = 39

// downTo rolls the schema back to version, as the owner.
func downTo(t *testing.T, db *pgxpool.Pool, version int64) {
	t.Helper()
	sqlDB := stdlib.OpenDBFromPool(db)
	defer sqlDB.Close()
	provider, err := newProvider(sqlDB)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := provider.DownTo(context.Background(), version); err != nil {
		t.Fatal(err)
	}
}

// schemaOf describes every table, view, sequence, column, constraint, index, trigger and
// function of the schema, one line each.
func schemaOf(t *testing.T, db *pgxpool.Pool) []string {
	t.Helper()
	return queryAll[string](t, db, `
		SELECT line FROM (
			SELECT format('column %s %s.%s %s notnull=%s default=%s identity=%s generated=%s', c.relkind, c.relname,
			              a.attname, format_type(a.atttypid, a.atttypmod), a.attnotnull,
			              pg_get_expr(d.adbin, d.adrelid), a.attidentity, a.attgenerated) AS line
			FROM pg_class c JOIN pg_attribute a ON a.attrelid = c.oid AND a.attnum > 0 AND NOT a.attisdropped
			LEFT JOIN pg_attrdef d ON d.adrelid = c.oid AND d.adnum = a.attnum
			WHERE c.relnamespace = 'public'::regnamespace AND c.relkind IN ('r', 'v', 'S')
			UNION ALL SELECT format('constraint %s %s %s', conrelid::regclass, conname, pg_get_constraintdef(oid))
			FROM pg_constraint WHERE connamespace = 'public'::regnamespace
			UNION ALL SELECT 'index ' || indexdef FROM pg_indexes WHERE schemaname = 'public'
			UNION ALL SELECT format('trigger %s %s', tgenabled, pg_get_triggerdef(oid)) FROM pg_trigger WHERE NOT tgisinternal
			UNION ALL SELECT 'function ' || pg_get_functiondef(oid) FROM pg_proc WHERE pronamespace = 'public'::regnamespace
			UNION ALL SELECT format('view %s %s', viewname, definition) FROM pg_views WHERE schemaname = 'public'
		) s ORDER BY line COLLATE "C"`)
}

func TestMigrationsUpDownUp(t *testing.T) {
	db := openTestDB(t)
	first := schemaOf(t, db)

	downTo(t, db, beforeAI)
	for _, line := range schemaOf(t, db) {
		if strings.Contains(line, "ai_") {
			t.Errorf("left after the rollback: %s", line)
		}
	}

	if err := ensureMigrated(context.Background(), db); err != nil {
		t.Fatal(err)
	}
	second := schemaOf(t, db)
	for _, line := range first {
		if !slices.Contains(second, line) {
			t.Errorf("missing or different after down and up: %s", line)
		}
	}
	if len(first) != len(second) {
		t.Errorf("%d schema objects at first, %d after down and up", len(first), len(second))
	}

	// The rows the migrations add: AI off, no amount set, so every turn is refused (AC-30).
	if !queryOne[bool](t, db, `
		SELECT NOT ai_enabled AND num_nonnulls(default_monthly_budget_rials, daily_cost_cap_rials,
			spend_alarm_margin_rials, balance_floor_rials, unexplained_spend_trip_rials) = 0 FROM ai_settings`) {
		t.Error("AI is on, or an amount is set, after the migration")
	}
	if !queryOne[bool](t, db, `SELECT count(*) = 2 AND bool_and(key IN ('avalai', 'freemodel') AND NOT enabled) FROM ai_providers`) {
		t.Error("want two providers, avalai and freemodel, switched off")
	}
	if n := queryOne[int](t, db, `SELECT count(*) FROM ai_routing_policies WHERE mode = 'auto'`); n != 6 {
		t.Errorf("%d routing rows, want 6", n)
	}
}

// Credits, debits and trial credits from before 00045 have no request id and stay; a new one
// needs it.
func TestAdjustmentsBeforeTheRequestID(t *testing.T) {
	db := openTestDB(t)
	downTo(t, db, 44)
	t.Cleanup(func() { // nothing else removes these rows
		downTo(t, db, beforeAI)
		if err := ensureMigrated(context.Background(), db); err != nil {
			t.Error(err)
		}
	})
	statement := valid["ai_statements"].insert("ai_statements")
	entry := row{"period_start": nextStart, "occurred_at": nextStart}
	exec(t, db, statement)
	old := func(table string, with row) string {
		r := valid[table].with(with)
		delete(r, "request_id")
		return r.insert(table)
	}
	exec(t, db, old("ai_ledger", entry))
	exec(t, db, old("ai_trial_credits", nil))

	if err := ensureMigrated(context.Background(), db); err != nil {
		t.Fatal(err)
	}
	if !queryOne[bool](t, db, `SELECT (SELECT count(*) FROM ai_ledger WHERE request_id IS NULL) = 1 AND (SELECT count(*) FROM ai_trial_credits WHERE request_id IS NULL) = 1`) {
		t.Error("the old rows are gone or were changed")
	}
	tx := begin(t, db)
	refused(t, tx, "ai_ledger_request", old("ai_ledger", entry))
	refused(t, tx, "ai_trial_credits_request", old("ai_trial_credits", row{"owner_user_id": "uuidv7()"}))
	same := q(turn1)
	exec(t, tx, valid["ai_ledger"].with(entry, row{"request_id": same}).insert("ai_ledger"))
	refused(t, tx, "ai_ledger_request_id_key", valid["ai_ledger"].with(entry, row{"request_id": same}).insert("ai_ledger"))
	exec(t, tx, valid["ai_trial_credits"].with(row{"owner_user_id": "uuidv7()", "request_id": same}).insert("ai_trial_credits"))
	refused(t, tx, "ai_trial_credits_request_id_key", valid["ai_trial_credits"].with(row{"owner_user_id": "uuidv7()", "request_id": same}).insert("ai_trial_credits"))
}

// Servers that start at the same time take turns, also with a pool of one connection.
func TestStartsAtTheSameTime(t *testing.T) {
	url := testURL(t)
	downTo(t, openTestDB(t), beforeAI)

	separator := "?"
	if strings.Contains(url, "?") {
		separator = "&"
	}
	var wg sync.WaitGroup
	for range 4 {
		wg.Go(func() {
			db, err := Open(context.Background(), url+separator+"pool_max_conns=1")
			if err != nil {
				t.Error(err)
				return
			}
			db.Close()
		})
	}
	wg.Wait()
}

// Without MIGRATION_DATABASE_URL a server migrates with its own login, as before the role split.
func TestStartWithoutMigrationURL(t *testing.T) {
	url := testURL(t)
	downTo(t, openTestDB(t), beforeAI)

	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	db, err := Start(ctx, url, WithMigrationURL(""))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Pool.Close()
	for db.NotReady() != nil {
		select {
		case <-ctx.Done():
			t.Fatalf("not ready: %v", db.NotReady())
		case <-time.After(50 * time.Millisecond):
		}
	}
	if !queryOne[bool](t, db.Pool, `SELECT to_regclass('ai_statements') IS NOT NULL`) {
		t.Error("ready, but not migrated")
	}
	if active, err := SplitActive(ctx, db.Pool); err != nil || active {
		t.Errorf("role split active for the owner: %v, %v", active, err)
	}
}

// The role split was asked for but not set up: nothing is migrated.
func TestMigrateWithoutAppRole(t *testing.T) {
	url := testURL(t)
	owner := openTestDB(t)
	if queryOne[bool](t, owner, `SELECT EXISTS (SELECT 1 FROM pg_roles WHERE rolname = $1)`, AppRole) {
		t.Skipf("the login %s exists: this case cannot be tested here", AppRole)
	}
	downTo(t, owner, beforeAI)
	if err := Migrate(context.Background(), url); !errors.Is(err, ErrNoAppRole) {
		t.Errorf("got %v, want ErrNoAppRole", err)
	}
	if queryOne[bool](t, owner, `SELECT to_regclass('ai_settings') IS NOT NULL`) {
		t.Error("migrated although the login does not exist")
	}
	if err := ensureMigrated(context.Background(), owner); err != nil {
		t.Fatal(err)
	}
}

// AppRole never migrates: it waits until the owner did.
func TestAppRoleDoesNotMigrate(t *testing.T) {
	ctx := context.Background()
	url := testURL(t)
	owner := openTestDB(t)
	app := appURL(t, owner)
	if err := Migrate(ctx, url); err != nil {
		t.Fatal(err)
	}

	downTo(t, owner, 43)
	if _, err := Open(ctx, app); !errors.Is(err, ErrMigrationsPending) {
		t.Errorf("one migration pending: got %v, want ErrMigrationsPending", err)
	}
	if err := Migrate(ctx, app); !errors.Is(err, ErrNotOwner) {
		t.Errorf("migrate as %s: got %v, want ErrNotOwner", AppRole, err)
	}

	// Development: the owner migrates first, then the server's own login is used.
	db, err := Open(ctx, app, WithMigrationURL(url))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if user := queryOne[string](t, db, `SELECT current_user::text`); user != AppRole {
		t.Errorf("connected as %s, want %s", user, AppRole)
	}
	if active, err := SplitActive(ctx, db); err != nil || !active {
		t.Errorf("role split not active for %s: %v", AppRole, err)
	}
}
