package provider

import (
	"context"
	"time"
)

// AccountReporter is a provider that can say what happened to the account itself, whoever used
// the key. Its three calls are free, and each may wait up to a minute for its turn.
type AccountReporter interface {
	Provider
	Balance(ctx context.Context) (Balance, error)
	// Transactions lists the calls of the last hours, page by page (from 1).
	Transactions(ctx context.Context, hours, page int) (TransactionPage, error)
	// TransactionCosts is CostReporter.ExactCosts that waits for its turn.
	TransactionCosts(ctx context.Context, ids []string) ([]ExactCost, error)
}

// Balance is what is left in the account: decimals as in ExactCost.
type Balance struct {
	IRT string // toman
	USD string // "": not stated
	// Toman for one dollar at the account's present rate. "": not stated, or not a number.
	TomanPerUSD string
}

// Transaction is a call that the provider counted.
type Transaction struct {
	ID string // the RequestID of its reply
	At time.Time
	// ChatRequest.RequestID, if the caller sent one. Whoever has the key can copy it.
	SafetyIdentifier string
}

type TransactionPage struct {
	Transactions []Transaction
	More         bool // there is another page
}
