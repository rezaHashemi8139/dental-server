// Package provider is what the AI gateway needs from an AI company, whichever it is.
// Adapters are in the folders below: avalai, and fake for tests.
package provider

import (
	"context"
	"errors"
	"fmt"
)

// Provider is one AI company.
type Provider interface {
	// Key is its id in ai_providers, e.g. "avalai".
	Key() string
	// Name is what the admin panel shows.
	Name() string
	// Configured reports whether its credentials were loaded. Nothing else is ever told about them.
	Configured() bool
	// Catalogue fetches the models on offer. It costs nothing.
	Catalogue(ctx context.Context) (Catalogue, error)
}

// Catalogue is a provider's list of models. An adapter returns only valid entries.
type Catalogue struct {
	Models []Model
	// Entries left out because a value was invalid, or repeated.
	Skipped int
}

// Model is a catalogue entry. nil and "" mean that the provider did not state the value.
type Model struct {
	Key             string
	OwnedBy         string
	Mode            string // as in ai_models.mode
	MinTier         *int32
	ContextTokens   *int32
	MaxOutputTokens *int32

	Vision          *bool
	FunctionCalling *bool
	ParallelTools   *bool
	ResponseSchema  *bool
	PromptCaching   *bool
	Transcription   *bool

	Price Price
}

// Price is in USD: plain decimals with at most 10 digits on each side and no trailing zeros.
type Price struct {
	InputPer1M       string
	CachedInputPer1M string
	OutputPer1M      string
	AudioInputPer1M  string
	AudioPerMinute   string
	ImageInputPer1M  string
	PerImage         string
}

var (
	// ErrDisabled means that the kill switch is off: nothing was sent.
	ErrDisabled = errors.New("AI is switched off")
	// ErrNotConfigured means that there are no credentials: nothing was sent.
	ErrNotConfigured = errors.New("AI provider not configured")
)

// Category says why a call failed. The values are those of ai_provider_calls.error_category.
type Category string

const (
	Timeout         Category = "timeout"
	Unavailable     Category = "unavailable"
	RateLimited     Category = "rate_limited"
	BadRequest      Category = "bad_request"
	Auth            Category = "auth"
	InvalidResponse Category = "invalid_response"
	Cancelled       Category = "cancelled"
)

// Error is a failed call. It carries nothing of the request, the URL or the answer, and it
// wraps no other error, because those can contain the key or a user's text.
type Error struct {
	Category Category
	// HTTP status of the answer, 0 without one.
	Status int
	// Where a call without an answer failed: "dns", "connect", "tls" or "".
	Stage string
}

func (e *Error) Error() string {
	text := "AI provider call failed: " + string(e.Category)
	if e.Status != 0 {
		text += fmt.Sprintf(" (HTTP %d)", e.Status)
	}
	if e.Stage != "" {
		text += " (" + e.Stage + ")"
	}
	return text
}
