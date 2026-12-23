package provider

import "context"

// CostReporter is a provider that can say afterwards what a call really cost.
type CostReporter interface {
	Provider
	// ExactCosts looks up calls by the RequestID of their reply, at most MaxCostLookup of them.
	// It is free. A call it says nothing about is not known yet, or its figures were not usable.
	ExactCosts(ctx context.Context, requestIDs []string) ([]ExactCost, error)
}

// MaxCostLookup is the most calls one lookup may ask for.
const MaxCostLookup = 1000

// ExactCost is what the provider charged for a call. Amounts are decimals as a JSON number
// writes them, an exponent included.
type ExactCost struct {
	RequestID string
	Unit      string // the whole cost in USD
	PaidUnit  string // "": not stated
	// In toman: paid from the balance or a package, and from a grant.
	PaidIRT, PaidGrantIRT string
	Currency              string // "UNIT" or "USD", both of them USD
	Source                string // what it was paid from
}
