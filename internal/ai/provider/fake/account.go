package fake

import (
	"context"

	"dental-server/internal/ai/provider"
)

// Account is a Chat that also reports about its account.
type Account struct {
	Chat
	Credit func() (provider.Balance, error)
	// List gives one page of the transactions of the last hours.
	List func(hours, page int) (provider.TransactionPage, error)
}

var _ provider.AccountReporter = (*Account)(nil)

func (p *Account) Balance(context.Context) (provider.Balance, error) { return p.Credit() }

func (p *Account) Transactions(_ context.Context, hours, page int) (provider.TransactionPage, error) {
	return p.List(hours, page)
}

func (p *Account) TransactionCosts(ctx context.Context, ids []string) ([]provider.ExactCost, error) {
	return p.ExactCosts(ctx, ids)
}
