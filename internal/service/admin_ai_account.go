package service

import (
	"context"
	"errors"

	"github.com/jackc/pgx/v5"
	"google.golang.org/protobuf/types/known/timestamppb"

	dentalv1 "dental-server/gen/dental/v1"
)

// The AI provider's account for administrators. How it is read: ai_account.go.

func (s *AdminService) GetAiProviderAccount(ctx context.Context, _ *dentalv1.GetAiProviderAccountRequest) (*dentalv1.GetAiProviderAccountResponse, error) {
	r, problem, err := s.d.readAccount(ctx)
	if err != nil {
		return nil, internal(err)
	}
	if r.at.IsZero() { // not since the server started
		err := s.d.DB.QueryRow(ctx, `
			SELECT checked_at, trim_scale(balance_rials)::text, coalesce(trim_scale(balance_usd)::text, '') FROM ai_spend_checks
			WHERE balance_rials IS NOT NULL ORDER BY checked_at DESC, id DESC LIMIT 1`).Scan(&r.at, &r.balanceRials, &r.balanceUSD)
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return nil, internal(err)
		}
	}
	res := &dentalv1.GetAiProviderAccountResponse{BalanceRialsDec: r.balanceRials, BalanceUsdDec: r.balanceUSD, ErrorCategory: problem, RefusedUsdToRialDec: r.refusedRate}
	if !r.at.IsZero() {
		res.ReadAt = timestamppb.New(r.at)
	}
	rate, err := scanAiRate(s.d.DB.QueryRow(ctx, `SELECT `+aiRateFields+` FROM ai_exchange_rates WHERE valid_from <= $1 ORDER BY valid_from DESC LIMIT 1`, s.d.Now()))
	if err == nil {
		res.RateInForce = rate
	} else if !errors.Is(err, pgx.ErrNoRows) {
		return nil, internal(err)
	}
	return res, nil
}
