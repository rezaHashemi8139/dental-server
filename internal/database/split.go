package database

import (
	"context"
	"fmt"

	"github.com/jackc/pgx/v5"
)

// insertOnlyTables are the tables whose rows AppRole may add but never change or
// delete. The same list as in grants.sql (grants_test.go compares them).
var insertOnlyTables = []string{
	"admin_appointment_views", "admin_patient_views", "admin_treatment_views", "ai_audit", "ai_disclosures",
	"ai_exchange_rates", "ai_ledger", "ai_model_prices", "ai_payment_block_lifts", "ai_pricing_versions",
	"ai_provider_costs", "ai_spend_checks", "ai_statement_items", "ai_trial_credit_uses", "ai_trial_credits",
	"employment_events", "patient_history_views",
}

// SplitActive reports whether the login of q really has no more rights than the role
// split allows, so that nobody can change billing records or logs through the server.
// Asked before an AI statement is finalized (AC-130). It asks PostgreSQL about every
// protected table: false for the owner, for an administrator, after a single right too
// many, and when a table is missing.
//
// ai_statements is the exception among them: some of its columns may change, and its
// trigger decides which (ai_statements_guard).
func SplitActive(ctx context.Context, q interface {
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
}) (bool, error) {
	var active bool
	err := q.QueryRow(ctx, `
		SELECT bool_and(c.oid IS NOT NULL
			AND NOT pg_has_role(current_user, c.relowner, 'MEMBER')
			AND NOT has_table_privilege(current_user, c.oid, 'DELETE')
			AND NOT has_table_privilege(current_user, c.oid, 'TRUNCATE')
			AND NOT has_table_privilege(current_user, c.oid, 'TRIGGER')
			AND (p.name = 'ai_statements' OR NOT has_any_column_privilege(current_user, c.oid, 'UPDATE'))) IS TRUE
		FROM unnest($1::text[] || 'ai_statements'::text) AS p (name)
		LEFT JOIN pg_class c ON c.oid = to_regclass('public.' || p.name)`, insertOnlyTables).Scan(&active)
	if err != nil {
		return false, fmt.Errorf("check database role: %w", err)
	}
	return active, nil
}
