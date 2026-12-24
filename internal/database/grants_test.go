package database

import (
	"context"
	"io/fs"
	"maps"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// ---- Without a database: grants.sql against the migration files ----

var (
	sqlComment    = regexp.MustCompile(`--[^\n]*`)
	schemaChange  = regexp.MustCompile(`(?m)^\s*(CREATE|DROP) (TABLE|VIEW|SEQUENCE) (\w+)`)
	createTable   = regexp.MustCompile(`(?ms)^CREATE TABLE (ai_\w+) \((.*?)^\);`)
	columnLine    = regexp.MustCompile(`(?m)^    ([a-z]\w*) +[a-z]`)
	grantLine     = regexp.MustCompile(`(?s)^GRANT (.+?)\s+ON\s+(?:SEQUENCE |SCHEMA )?([\w\s,]+?)\s+TO (\w+)$`)
	columnsOf     = regexp.MustCompile(`(?s)^UPDATE \((.+)\)$`)
	appendTrigger = regexp.MustCompile(`BEFORE UPDATE OR DELETE ON (\w+)\s+FOR EACH ROW EXECUTE FUNCTION ai_append_only`)
)

// upMigrations returns the Up part of every migration, in order, without comments.
func upMigrations(t *testing.T) string {
	t.Helper()
	files, err := fs.Glob(migrations, "migrations/*.sql")
	if err != nil || len(files) == 0 {
		t.Fatalf("no migrations: %v", err)
	}
	var b strings.Builder
	for _, name := range files {
		data, err := fs.ReadFile(migrations, name)
		if err != nil {
			t.Fatal(err)
		}
		up, _, ok := strings.Cut(strings.ReplaceAll(string(data), "\r\n", "\n"), "-- +goose Down")
		if !ok {
			t.Errorf("%s has no Down part", name)
		}
		b.WriteString(sqlComment.ReplaceAllString(up, ""))
	}
	return b.String()
}

// grants returns what grants.sql gives, as object -> rights. UPDATE of single columns is
// kept as "UPDATE (a, b)".
func grants(t *testing.T) map[string][]string {
	t.Helper()
	all := map[string][]string{}
	sql := strings.ReplaceAll(sqlComment.ReplaceAllString(grantsSQL, ""), "\r\n", "\n")
	for statement := range strings.SplitSeq(sql, ";") {
		statement = strings.TrimSpace(statement)
		if statement == "" || strings.HasPrefix(statement, "REVOKE ALL ON ALL ") {
			continue
		}
		m := grantLine.FindStringSubmatch(statement)
		if m == nil {
			t.Fatalf("grants.sql: not understood: %s", statement)
		}
		if m[3] != AppRole {
			t.Errorf("grants.sql gives rights to %s", m[3])
		}
		rights := []string{m[1]}
		if !columnsOf.MatchString(m[1]) {
			rights = splitList(m[1])
		}
		for _, object := range splitList(m[2]) {
			all[object] = append(all[object], rights...)
		}
	}
	return all
}

func splitList(s string) []string {
	parts := strings.Split(s, ",")
	for i := range parts {
		parts[i] = strings.TrimSpace(parts[i])
	}
	return parts
}

// A new table, view or sequence needs a line in grants.sql, or the server cannot use it.
func TestGrantsCoverTheSchema(t *testing.T) {
	existing := map[string]bool{"goose_db_version": true, "public": true}
	for _, m := range schemaChange.FindAllStringSubmatch(upMigrations(t), -1) {
		if m[1] == "CREATE" {
			existing[m[3]] = true
		} else {
			delete(existing, m[3])
		}
	}
	given := grants(t)
	for object := range existing {
		if len(given[object]) == 0 {
			t.Errorf("%s has no line in grants.sql", object)
		}
	}
	for object := range given {
		if !existing[object] {
			t.Errorf("grants.sql names %s, which no migration creates", object)
		}
	}
}

func TestGrantedColumnsExist(t *testing.T) {
	columns := map[string][]string{}
	for _, m := range createTable.FindAllStringSubmatch(upMigrations(t), -1) {
		for _, c := range columnLine.FindAllStringSubmatch(m[2], -1) {
			columns[m[1]] = append(columns[m[1]], c[1])
		}
	}
	checked := 0
	for table, rights := range grants(t) {
		for _, right := range rights {
			m := columnsOf.FindStringSubmatch(right)
			if m == nil {
				continue
			}
			for _, column := range splitList(m[1]) {
				checked++
				if !slices.Contains(columns[table], column) {
					t.Errorf("grants.sql: %s has no column %s", table, column)
				}
			}
		}
	}
	if checked < 100 {
		t.Errorf("only %d columns checked", checked)
	}
}

// The gate for finalizing a statement (SplitActive), grants.sql and the triggers protect the same tables.
func TestInsertOnlyTablesAgree(t *testing.T) {
	var fromGrants []string
	for object, rights := range grants(t) {
		if slices.Equal(rights, []string{"SELECT", "INSERT"}) {
			fromGrants = append(fromGrants, object)
		}
		if strings.HasPrefix(object, "ai_") && slices.Contains(rights, "UPDATE") {
			t.Errorf("%s: UPDATE of the whole table; name the columns", object)
		}
	}
	slices.Sort(fromGrants)
	if !slices.Equal(fromGrants, insertOnlyTables) {
		t.Errorf("insert-only in grants.sql: %v\ninsertOnlyTables:        %v", fromGrants, insertOnlyTables)
	}

	for _, m := range appendTrigger.FindAllStringSubmatch(upMigrations(t), -1) {
		if !slices.Contains(insertOnlyTables, m[1]) {
			t.Errorf("%s has an insert-only trigger but is not in insertOnlyTables", m[1])
		}
	}
}

// ---- With the test database and AppRole (skipped while the login does not exist) ----

// rightsOf lists every right that role has on the tables, columns and sequences, "object column RIGHT".
func rightsOf(t *testing.T, q querier, role string) []string {
	t.Helper()
	return queryAll[string](t, q, `
		SELECT format('%s %s %s', c.relname, x.attname, x.privilege_type) FROM pg_class c
		CROSS JOIN LATERAL (
			SELECT '' AS attname, g.grantee, g.privilege_type FROM aclexplode(c.relacl) g
			UNION ALL
			SELECT a.attname, g.grantee, g.privilege_type FROM pg_attribute a, aclexplode(a.attacl) g
			WHERE a.attrelid = c.oid
		) x JOIN pg_roles r ON r.oid = x.grantee
		WHERE c.relnamespace = 'public'::regnamespace AND r.rolname = $1 ORDER BY 1`, role)
}

// PostgreSQL really has what the file says, also after a second run and after drift.
func TestGrantsAreApplied(t *testing.T) {
	db := openTestDB(t)
	needAppRole(t, db)
	ctx := context.Background()
	tx := begin(t, db)
	if err := applyGrants(ctx, tx); err != nil {
		t.Fatal(err)
	}

	var want []string
	for object, rights := range grants(t) {
		if object == "public" {
			continue
		}
		for _, right := range rights {
			if m := columnsOf.FindStringSubmatch(right); m != nil {
				for _, column := range splitList(m[1]) {
					want = append(want, object+" "+column+" UPDATE")
				}
			} else {
				want = append(want, object+"  "+right)
			}
		}
	}
	slices.Sort(want)
	compare := func(when string) {
		t.Helper()
		got := rightsOf(t, tx, AppRole)
		slices.Sort(got)
		if !slices.Equal(got, want) {
			t.Errorf("%s: rights differ from grants.sql\n got %v\nwant %v", when, got, want)
		}
	}
	compare("first run")
	exec(t, tx, `GRANT ALL ON ai_ledger, users TO `+AppRole)
	exec(t, tx, `GRANT UPDATE (charge_rials) ON ai_ledger TO `+AppRole)
	if err := applyGrants(ctx, tx); err != nil {
		t.Fatal(err)
	}
	compare("after too many rights and a second run")
}

// What the running server's login cannot do, tried for real (AC-130).
func TestAppRoleIsRefused(t *testing.T) {
	ctx := context.Background()
	url := testURL(t)
	owner := openTestDB(t)
	appConn := appURL(t, owner)
	if err := Migrate(ctx, url); err != nil {
		t.Fatal(err)
	}
	app, err := pgxpool.New(ctx, appConn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(app.Close)

	for _, table := range insertOnlyTables {
		column := queryOne[string](t, owner, `
			SELECT attname::text FROM pg_attribute WHERE attrelid = to_regclass($1) AND attnum = 1`, table)
		refused(t, app, denied, "UPDATE "+table+" SET "+column+" = "+column)
		refused(t, app, denied, "DELETE FROM "+table)
		refused(t, app, denied, "TRUNCATE "+table)
	}
	refused(t, app, denied, `DELETE FROM ai_statements`)
	refused(t, app, denied, `DELETE FROM ai_provider_calls`)
	refused(t, app, denied, `DELETE FROM ai_turns`)
	refused(t, app, denied, `UPDATE ai_statements SET owner_user_id = owner_user_id`)
	refused(t, app, denied, `UPDATE ai_provider_calls SET owner_user_id = owner_user_id`)
	refused(t, app, denied, `UPDATE ai_turn_states SET stored_at = now()`)
	refused(t, app, denied, `UPDATE ai_settings SET turn_state_max_ttl = '1 hour'`)
	refused(t, app, denied, `INSERT INTO ai_settings DEFAULT VALUES`)
	refused(t, app, denied, `CREATE TABLE ai_test_of_rights (id integer)`)
	refused(t, app, denied, `ALTER TABLE ai_ledger DISABLE TRIGGER USER`)
	refused(t, app, denied, `DROP TABLE ai_ledger`)
	refused(t, app, denied, `SET session_replication_role = replica`) // would switch the triggers off
	refused(t, app, denied, `CREATE OR REPLACE FUNCTION ai_append_only() RETURNS trigger LANGUAGE plpgsql AS 'BEGIN RETURN NEW; END'`)
	refused(t, app, denied, `UPDATE goose_db_version SET is_applied = false`)
}

// Any single right too many closes the gate again (SEC-018, C-5).
func TestSplitActive(t *testing.T) {
	ctx := context.Background()
	url := testURL(t)
	owner := openTestDB(t)
	appConn := appURL(t, owner)
	if err := Migrate(ctx, url); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := Migrate(ctx, url); err != nil {
			t.Error(err)
		}
	})
	app, err := pgx.Connect(ctx, appConn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = app.Close(ctx) })

	check := func(when string, want bool) {
		t.Helper()
		if got, err := SplitActive(ctx, app); err != nil || got != want {
			t.Errorf("%s: active = %v (%v), want %v", when, got, err, want)
		}
	}
	check("after the grants", true)
	for _, table := range append([]string{"ai_statements"}, insertOnlyTables...) {
		column := queryOne[string](t, owner, `
			SELECT attname::text FROM pg_attribute WHERE attrelid = to_regclass($1) AND attnum = 1`, table)
		for _, right := range []string{"DELETE", "TRUNCATE", "TRIGGER", "UPDATE", "UPDATE (" + column + ")"} {
			if table == "ai_statements" && strings.HasPrefix(right, "UPDATE") {
				continue // its trigger decides
			}
			exec(t, owner, "GRANT "+right+" ON "+table+" TO "+AppRole)
			check(right+" on "+table, false)
			exec(t, owner, "REVOKE "+right+" ON "+table+" FROM "+AppRole)
		}
	}
	check("after taking them back", true)
}

// The logs of who saw patient data are insert-only for the server, but a deleted patient still
// takes its rows along, because the cascade runs as the owner of the tables.
func TestAppRoleDeletesPatients(t *testing.T) {
	ctx := context.Background()
	url := testURL(t)
	owner := openTestDB(t)
	appConn := appURL(t, owner)
	if err := Migrate(ctx, url); err != nil {
		t.Fatal(err)
	}
	app, err := pgxpool.New(ctx, appConn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(app.Close)

	tx := begin(t, app)
	admin := queryOne[string](t, tx, `
		INSERT INTO admins (username, password_hash, full_name) VALUES ('ai-grant-test', 'x', 'Test') RETURNING id::text`)
	exec(t, tx, `INSERT INTO patients (id, identity, first_name, last_name, updated_at) VALUES ($1, 'AITEST0001', 'Test', 'Test', now())`, id(1))
	exec(t, tx, `INSERT INTO admin_patient_views (patient_id, admin_id) VALUES ($1, $2)`, id(1), admin)
	exec(t, tx, `DELETE FROM patients WHERE id = $1`, id(1))
	if n := queryOne[int](t, tx, `SELECT count(*) FROM admin_patient_views WHERE patient_id = $1`, id(1)); n != 0 {
		t.Errorf("%d log rows left after deleting the patient", n)
	}
}

// ---- Owner views (AC-128) ----

// ownerViews are the only AI relations that queries for an owner may read, with all their columns.
var ownerViews = map[string]string{
	"ai_owner_balances":          "owner_user_id clinic_id balance_rials",
	"ai_owner_budgets":           "owner_user_id budget_rials",
	"ai_owner_trial_credits":     "owner_user_id remaining_rials",
	"ai_owner_month_charges":     "owner_user_id period_start clinic_id user_id request_group charge_rials clinic_name user_name",
	"ai_owner_month_adjustments": "owner_user_id period_start kind from_period_start amount_rials",
	"ai_owner_statements": "id owner_user_id number owner_full_name jalali_year jalali_month period_start status " +
		"charges_rials trial_credit_rials total_due_rials carried_to_next_rials finalized_at paid_at",
	"ai_owner_statement_lines": "statement_id owner_user_id line_no kind group_id group_key label from_period_start charge_rials",
}

func TestOwnerViewsHaveNoAdminColumns(t *testing.T) {
	db := openTestDB(t)
	views := queryAll[string](t, db, `SELECT viewname::text FROM pg_views WHERE schemaname = 'public' AND viewname LIKE 'ai\_%' ORDER BY 1`)
	if want := slices.Sorted(maps.Keys(ownerViews)); !slices.Equal(views, want) {
		t.Errorf("views %v, want %v", views, want)
	}
	for view, want := range ownerViews {
		got := strings.Join(queryAll[string](t, db, `
			SELECT attname::text FROM pg_attribute WHERE attrelid = $1::regclass AND attnum > 0 ORDER BY attnum`, view), " ")
		if got != want {
			t.Errorf("%s: columns %q, want %q", view, got, want)
		}
		for _, word := range []string{"cost", "provider", "model", "rate", "markup", "multiplier", "pricing", "usd", "reason", "calls", "_by"} {
			if strings.Contains(got, word) {
				t.Errorf("%s: a column name contains %q", view, word)
			}
		}
	}
}
