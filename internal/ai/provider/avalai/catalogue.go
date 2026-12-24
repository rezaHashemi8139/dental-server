package avalai

import (
	"encoding/json"
	"errors"
	"math/big"
	"regexp"
	"strings"

	"dental-server/internal/ai/provider"
)

// metadata and pricing are the fields of a model that are used. AvalAI puts them on the
// model itself in the list and under "extra" in the details of one model; both are read.
type metadata struct {
	Mode                            string `json:"mode"`
	MinTier                         *int32 `json:"min_tier"`
	MaxTokens                       *int32 `json:"max_tokens"`
	MaxInputTokens                  *int32 `json:"max_input_tokens"`
	MaxOutputTokens                 *int32 `json:"max_output_tokens"`
	SupportsVision                  *bool  `json:"supports_vision"`
	SupportsFunctionCalling         *bool  `json:"supports_function_calling"`
	SupportsParallelFunctionCalling *bool  `json:"supports_parallel_function_calling"`
	SupportsResponseSchema          *bool  `json:"supports_response_schema"`
	SupportsPromptCaching           *bool  `json:"supports_prompt_caching"`
}

// USD per 1 million tokens; for a transcription model also USD per second of a recording.
type pricing struct {
	Input       *json.Number `json:"input"`
	CachedInput *json.Number `json:"cached_input"`
	Output      *json.Number `json:"output"`
	AudioInput  *json.Number `json:"audio_input"`
	ImageInput  *json.Number `json:"image_input"`
	AudioSecond *json.Number `json:"input_cost_per_second"`
}

type listedModel struct {
	ID      string `json:"id"`
	OwnedBy string `json:"owned_by"`
	metadata
	Pricing pricing `json:"pricing"`
	Extra   struct {
		Metadata json.RawMessage `json:"metadata"`
		Pricing  json.RawMessage `json:"pricing"`
	} `json:"extra"`
}

var (
	modelIDPattern = regexp.MustCompile(`^[A-Za-z0-9._:/-]{1,128}$`)
	ownedByPattern = regexp.MustCompile(`^[A-Za-z0-9._ -]{0,64}$`)
	// A price as JSON writes a number. The short exponent keeps the exact arithmetic small.
	pricePattern = regexp.MustCompile(`^[0-9]{1,20}(\.[0-9]{1,30})?([eE][+-]?[0-9]{1,2})?$`)

	errInvalidModel = errors.New("invalid model")
)

// modes translates AvalAI's modes to those of ai_models; the rest is "other", which is never routed.
var modes = map[string]string{
	"chat":                "chat",
	"audio_transcription": "transcription",
	"transcription":       "transcription",
	"decision":            "decision",
	"embedding":           "embedding",
	"image_generation":    "image",
	"image":               "image",
	"audio_speech":        "audio",
	"audio":               "audio",
}

// parseCatalogue reads the answer of GET /v1/models. An entry with an invalid value, or
// with an id that was there before, is left out and counted.
func parseCatalogue(body []byte) (provider.Catalogue, error) {
	var list struct {
		Data []json.RawMessage `json:"data"`
	}
	if err := json.Unmarshal(body, &list); err != nil {
		return provider.Catalogue{}, err
	}
	var catalogue provider.Catalogue
	seen := map[string]bool{}
	for _, entry := range list.Data {
		model, err := parseModel(entry)
		if err != nil || seen[model.Key] {
			catalogue.Skipped++
			continue
		}
		seen[model.Key] = true
		catalogue.Models = append(catalogue.Models, model)
	}
	return catalogue, nil
}

func parseModel(entry json.RawMessage) (provider.Model, error) {
	var in listedModel
	if err := json.Unmarshal(entry, &in); err != nil {
		return provider.Model{}, err
	}
	// Decoded onto the same values: what "extra" states wins, the rest stays.
	if len(in.Extra.Metadata) > 0 {
		if err := json.Unmarshal(in.Extra.Metadata, &in.metadata); err != nil {
			return provider.Model{}, err
		}
	}
	if len(in.Extra.Pricing) > 0 {
		if err := json.Unmarshal(in.Extra.Pricing, &in.Pricing); err != nil {
			return provider.Model{}, err
		}
	}

	model := provider.Model{
		Key: in.ID, OwnedBy: in.OwnedBy, Mode: modes[in.Mode],
		MinTier: in.MinTier, ContextTokens: in.MaxInputTokens, MaxOutputTokens: in.MaxOutputTokens,
		Vision: in.SupportsVision, FunctionCalling: in.SupportsFunctionCalling,
		ParallelTools: in.SupportsParallelFunctionCalling, ResponseSchema: in.SupportsResponseSchema,
		PromptCaching: in.SupportsPromptCaching,
	}
	if model.Mode == "" {
		model.Mode = "other"
	}
	if model.Mode == "transcription" {
		yes := true
		model.Transcription = &yes
	}
	if model.ContextTokens == nil {
		model.ContextTokens = in.MaxTokens
	}
	if !modelIDPattern.MatchString(model.Key) || !ownedByPattern.MatchString(model.OwnedBy) ||
		outside(model.MinTier, 0, 10) || outside(model.ContextTokens, 1, 100_000_000) || outside(model.MaxOutputTokens, 1, 100_000_000) {
		return provider.Model{}, errInvalidModel
	}
	if model.Mode != "transcription" {
		// What a second of another kind of model is, is not known.
		in.Pricing.AudioSecond = nil
	}
	for _, p := range []struct {
		in    *json.Number
		times int64
		out   *string
	}{
		{in.Pricing.Input, 1, &model.Price.InputPer1M},
		{in.Pricing.CachedInput, 1, &model.Price.CachedInputPer1M},
		{in.Pricing.Output, 1, &model.Price.OutputPer1M},
		{in.Pricing.AudioInput, 1, &model.Price.AudioInputPer1M},
		{in.Pricing.ImageInput, 1, &model.Price.ImageInputPer1M},
		{in.Pricing.AudioSecond, 60, &model.Price.AudioPerMinute},
	} {
		if p.in == nil {
			continue
		}
		var err error
		if *p.out, err = decimal(p.in.String(), p.times); err != nil {
			return provider.Model{}, err
		}
	}
	return model, nil
}

func outside(value *int32, low, high int32) bool {
	return value != nil && (*value < low || *value > high)
}

var priceLimit = new(big.Rat).SetInt64(10_000_000_000)

// decimal writes a JSON number, multiplied by times, as a plain decimal that fits
// numeric(20,10), rounded to its 10 decimal places. Prices never go through a float.
func decimal(number string, times int64) (string, error) {
	value, ok := new(big.Rat), pricePattern.MatchString(number)
	if ok {
		_, ok = value.SetString(number)
	}
	if !ok {
		return "", errInvalidModel
	}
	value.Mul(value, new(big.Rat).SetInt64(times))
	text := strings.TrimSuffix(strings.TrimRight(value.FloatString(10), "0"), ".")
	if rounded, _ := new(big.Rat).SetString(text); rounded == nil || rounded.Cmp(priceLimit) >= 0 {
		return "", errInvalidModel
	}
	return text, nil
}
