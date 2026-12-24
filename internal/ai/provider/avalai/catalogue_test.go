package avalai

import (
	"fmt"
	"reflect"
	"strings"
	"testing"

	"dental-server/internal/ai/provider"
)

func p[T any](value T) *T { return &value }

func TestParseCatalogue(t *testing.T) {
	catalogue, err := parseCatalogue([]byte(`{"object": "list", "data": [
		{"id": "vendor/chat-1", "owned_by": "Vendor Inc.", "min_tier": 0, "mode": "chat", "max_tokens": 1000000,
		 "max_input_tokens": 991000, "max_output_tokens": 128000, "supports_function_calling": true,
		 "supports_prompt_caching": false, "supports_tool_choice": true, "unknown": {"a": 1},
		 "pricing": {"input": 1.40, "cached_input": 2.6e-1, "output": 4}},
		{"id": "chat-2", "owned_by": "v", "mode": "chat", "max_tokens": 5, "pricing": {"input": 9, "output": 1},
		 "extra": {"metadata": {"mode": "chat", "max_tokens": 128000, "supports_vision": true,
		 "supports_parallel_function_calling": false, "supports_response_schema": true},
		 "pricing": {"input": 0.0000001, "audio_input": 3, "image_input": 0}, "rate_limits": {}}},
		{"id": "whisper", "owned_by": "v", "mode": "audio_transcription", "pricing": null},
		{"id": "new-kind", "mode": "something_new"}
	]}`))
	if err != nil {
		t.Fatal(err)
	}
	want := provider.Catalogue{Models: []provider.Model{
		{Key: "vendor/chat-1", OwnedBy: "Vendor Inc.", Mode: "chat", MinTier: p[int32](0), ContextTokens: p[int32](991000),
			MaxOutputTokens: p[int32](128000), FunctionCalling: p(true), PromptCaching: p(false),
			Price: provider.Price{InputPer1M: "1.4", CachedInputPer1M: "0.26", OutputPer1M: "4"}},
		{Key: "chat-2", OwnedBy: "v", Mode: "chat", ContextTokens: p[int32](128000), Vision: p(true), ParallelTools: p(false),
			ResponseSchema: p(true),
			Price:          provider.Price{InputPer1M: "0.0000001", OutputPer1M: "1", AudioInputPer1M: "3", ImageInputPer1M: "0"}},
		{Key: "whisper", OwnedBy: "v", Mode: "transcription", Transcription: p(true)},
		{Key: "new-kind", Mode: "other"},
	}}
	if !reflect.DeepEqual(catalogue, want) {
		t.Errorf("catalogue = %+v\nwant %+v", catalogue, want)
	}
}

// Values of AvalAI's public list, read on 2026-12-24. The names of the token prices are those of its chat models.
func TestTranscriptionPrices(t *testing.T) {
	for in, want := range map[string]provider.Price{
		`"pricing": {"input": 0.0, "output": 0.0, "input_cost_per_second": 0.000075}`: {InputPer1M: "0", OutputPer1M: "0", AudioPerMinute: "0.0045"},
		`"pricing": {"input": 0.0, "output": 0.0, "input_cost_per_second": 6.2e-05}`:  {InputPer1M: "0", OutputPer1M: "0", AudioPerMinute: "0.00372"},
		`"pricing": {"output": 0.006, "input_cost_per_second": 0.0001}`:               {OutputPer1M: "0.006", AudioPerMinute: "0.006"},
		`"pricing": {"input_cost_per_second": 0.00005}`:                               {AudioPerMinute: "0.003"},
		`"extra": {"pricing": {"input": 0.0, "input_cost_per_second": 0.000075}}`:     {InputPer1M: "0", AudioPerMinute: "0.0045"},
		`"pricing": {"input_cost_per_second": 0.00000000001}`:                         {AudioPerMinute: "0.0000000006"},
		`"pricing": {"input_cost_per_second": 0}`:                                     {AudioPerMinute: "0"},
		`"pricing": {"input_cost_per_second": null, "input": null}`:                   {},
		`"pricing": {"input": 0.0}`:                                                   {InputPer1M: "0"},
	} {
		catalogue, err := parseCatalogue([]byte(`{"data": [{"id": "t", "mode": "audio_transcription", ` + in + `}]}`))
		if err != nil || len(catalogue.Models) != 1 || catalogue.Models[0].Price != want {
			t.Errorf("%s: %+v, %v, want %+v", in, catalogue, err, want)
		}
	}
	// Of another kind of model it is not a price per minute of a recording.
	catalogue, err := parseCatalogue([]byte(`{"data": [{"id": "c", "mode": "chat", "pricing": {"input_cost_per_second": 0.1}}]}`))
	if err != nil || len(catalogue.Models) != 1 || catalogue.Models[0].Price != (provider.Price{}) {
		t.Errorf("chat: %+v, %v", catalogue, err)
	}
}

// One bad entry is left out and counted; the others stay (AC-15).
func TestInvalidEntriesAreSkipped(t *testing.T) {
	bad := []string{
		`{"id": ""}`, `{"mode": "chat"}`, `{"id": 5}`, `"text"`, `null`, `[]`,
		`{"id": "` + strings.Repeat("a", 129) + `"}`, `{"id": "a b"}`, `{"id": "<script>"}`, `{"id": "a\n"}`,
		`{"id": "x", "owned_by": "` + strings.Repeat("a", 65) + `"}`, `{"id": "x", "owned_by": "=cmd()"}`,
		`{"id": "x", "min_tier": -1}`, `{"id": "x", "min_tier": 11}`, `{"id": "x", "max_tokens": 0}`,
		`{"id": "x", "max_input_tokens": 100000001}`, `{"id": "x", "max_output_tokens": -5}`, `{"id": "x", "max_tokens": 99999999999}`,
		`{"id": "x", "max_tokens": 1.5}`, `{"id": "x", "supports_vision": "yes"}`,
		`{"id": "x", "pricing": {"input": -1}}`, `{"id": "x", "pricing": {"input": "free"}}`, `{"id": "x", "pricing": {"output": 1e999999999}}`,
		`{"id": "x", "pricing": {"output": 10000000000}}`, `{"id": "x", "pricing": {"output": 9999999999.99999999999}}`,
		`{"id": "x", "mode": "audio_transcription", "pricing": {"input_cost_per_second": -0.0001}}`,
		`{"id": "x", "mode": "audio_transcription", "pricing": {"input_cost_per_second": 200000000}}`,
		`{"id": "x", "pricing": {"output": true}}`, `{"id": "x", "extra": {"pricing": {"input": -1}}}`, `{"id": "x", "extra": {"metadata": []}}`,
		`{"id": "good"}`,
	}
	body := `{"data": [{"id": "good", "owned_by": "first"}, ` + strings.Join(bad, ", ") + `]}`
	catalogue, err := parseCatalogue([]byte(body))
	if err != nil {
		t.Fatal(err)
	}
	if len(catalogue.Models) != 1 || catalogue.Models[0].OwnedBy != "first" || catalogue.Skipped != len(bad) {
		t.Errorf("models = %+v, %d skipped, want 1 and %d", catalogue.Models, catalogue.Skipped, len(bad))
	}
}

func TestDecimal(t *testing.T) {
	for in, want := range map[string]string{
		"0": "0", "0.0": "0", "10": "10", "100.500": "100.5", "1.4": "1.4", "1e-7": "0.0000001", "2.5E+3": "2500",
		"0.12345678904": "0.123456789", "0.00000000001": "0", "9999999999.9999999999": "9999999999.9999999999",
	} {
		if got, err := decimal(in, 1); err != nil || got != want {
			t.Errorf("decimal(%s) = %q, %v, want %q", in, got, err, want)
		}
	}
	for _, in := range []string{"", "-1", "NaN", "Infinity", "1/3", "0x10", "1e100", "1_000", " 1", fmt.Sprint(1e10)} {
		if got, err := decimal(in, 1); err == nil {
			t.Errorf("decimal(%q) = %q, want an error", in, got)
		}
	}
}
