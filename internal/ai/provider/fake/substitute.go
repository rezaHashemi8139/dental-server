package fake

import "dental-server/internal/ai/provider"

// Script is Chat under a name that leaves the method Chat visible where it is embedded.
type Script = Chat

// Substitute is a Chat that answers for nothing, for the models in Free.
type Substitute struct {
	Script
	Free map[string]bool
}

var _ provider.Substitute = (*Substitute)(nil)

func (p *Substitute) Offers(model string) bool { return p.Free[model] }
