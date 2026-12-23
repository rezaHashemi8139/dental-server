// Package fake is an AI provider for tests: it answers from memory.
package fake

import (
	"context"

	"dental-server/internal/ai/provider"
)

// Provider returns what its fields say.
type Provider struct {
	ID            string
	NotConfigured bool
	Models        provider.Catalogue
	Err           error
	// Number of calls to Catalogue.
	Calls int
}

var _ provider.Provider = (*Provider)(nil)

func (p *Provider) Key() string      { return p.ID }
func (p *Provider) Name() string     { return "Fake " + p.ID }
func (p *Provider) Configured() bool { return !p.NotConfigured }

func (p *Provider) Catalogue(context.Context) (provider.Catalogue, error) {
	p.Calls++
	return p.Models, p.Err
}
