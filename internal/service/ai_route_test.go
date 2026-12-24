package service

import (
	"testing"

	"github.com/jackc/pgx/v5/pgtype"

	dentalv1 "dental-server/gen/dental/v1"
	"dental-server/internal/ai/provider"
)

func aiTestID(n byte) pgtype.UUID { return pgtype.UUID{Bytes: [16]byte{15: n}, Valid: true} }

func aiTestModel(n byte, key string, change func(*aiModel)) *aiModel {
	m := &aiModel{id: aiTestID(n), providerKey: "avalai", enabled: true, listed: true,
		Model: provider.Model{Key: key, Mode: "chat", Price: provider.Price{InputPer1M: "1", OutputPer1M: "1"}}}
	if change != nil {
		change(m)
	}
	return m
}

// perMinute is the price of a model that is paid by the length of a recording alone.
func perMinute(price string) provider.Price {
	return provider.Price{InputPer1M: "0", OutputPer1M: "0", AudioPerMinute: price}
}

func TestAiModelCan(t *testing.T) {
	yes, no := true, false
	const (
		text       = dentalv1.AiTaskType_AI_TASK_TYPE_ASSISTANT_TEXT
		tools      = dentalv1.AiTaskType_AI_TASK_TYPE_ASSISTANT_TOOLS
		vision     = dentalv1.AiTaskType_AI_TASK_TYPE_VISION
		transcribe = dentalv1.AiTaskType_AI_TASK_TYPE_TRANSCRIPTION
		structured = dentalv1.AiTaskType_AI_TASK_TYPE_STRUCTURED_OUTPUT
		decision   = dentalv1.AiTaskType_AI_TASK_TYPE_DECISION
	)
	audio := func(m *aiModel) {
		m.Mode, m.Price, m.audioFormats = "transcription", perMinute("0.0045"), []string{"audio/webm"}
	}
	audioPrice := func(change func(*provider.Price)) func(*aiModel) {
		return func(m *aiModel) { audio(m); change(&m.Price) }
	}
	for name, test := range map[string]struct {
		change func(*aiModel)
		tasks  []dentalv1.AiTaskType
	}{
		"nothing stated":             {nil, []dentalv1.AiTaskType{text}},
		"everything denied":          {func(m *aiModel) { m.Vision, m.FunctionCalling, m.ResponseSchema = &no, &no, &no }, []dentalv1.AiTaskType{text}},
		"everything":                 {func(m *aiModel) { m.Vision, m.FunctionCalling, m.ResponseSchema = &yes, &yes, &yes }, []dentalv1.AiTaskType{text, tools, vision, structured}},
		"photos: price of their own": {func(m *aiModel) { m.Vision, m.Price.ImageInputPer1M = &yes, "1000" }, []dentalv1.AiTaskType{text}},
		"photos: price each":         {func(m *aiModel) { m.Vision, m.Price.PerImage = &yes, "0.001" }, []dentalv1.AiTaskType{text}},
		"photos: price of text":      {func(m *aiModel) { m.Vision, m.Price.ImageInputPer1M = &yes, m.Price.InputPer1M }, []dentalv1.AiTaskType{text, vision}},
		"free":                       {func(m *aiModel) { m.Price = provider.Price{InputPer1M: "0", OutputPer1M: "0"} }, nil},
		"no output price":            {func(m *aiModel) { m.Price.OutputPer1M = "" }, nil},
		"no price":                   {func(m *aiModel) { m.Price = provider.Price{} }, nil},
		"embedding":                  {func(m *aiModel) { m.Mode = "embedding" }, nil},
		"decision":                   {func(m *aiModel) { m.Mode = "decision" }, []dentalv1.AiTaskType{decision}},
		"transcription":              {audio, []dentalv1.AiTaskType{transcribe}},
		"no format accepted":         {func(m *aiModel) { audio(m); m.audioFormats = nil }, nil},
		"audio price by token":       {audioPrice(func(p *provider.Price) { *p = provider.Price{AudioInputPer1M: "1"} }), nil},
		// What is billed is certain only when nothing but the length has a price.
		"audio: input price":           {audioPrice(func(p *provider.Price) { p.InputPer1M = "2.5" }), nil},
		"audio: output price":          {audioPrice(func(p *provider.Price) { p.OutputPer1M = "0.006" }), nil},
		"audio: cached input price":    {audioPrice(func(p *provider.Price) { p.CachedInputPer1M = "1" }), nil},
		"audio: audio input price":     {audioPrice(func(p *provider.Price) { p.AudioInputPer1M = "3" }), nil},
		"audio: free audio input":      {audioPrice(func(p *provider.Price) { p.AudioInputPer1M = "0" }), []dentalv1.AiTaskType{transcribe}},
		"audio: input price unknown":   {audioPrice(func(p *provider.Price) { p.InputPer1M = "" }), nil},
		"audio: output price unknown":  {audioPrice(func(p *provider.Price) { p.OutputPer1M = "" }), nil},
		"audio: price per time free":   {audioPrice(func(p *provider.Price) { p.AudioPerMinute = "0" }), nil},
		"audio: price per time absent": {audioPrice(func(p *provider.Price) { p.AudioPerMinute = "" }), nil},
	} {
		m := aiTestModel(1, "m", test.change)
		for _, task := range append([]dentalv1.AiTaskType{0, 99}, text, tools, vision, transcribe, structured, decision) {
			want := false
			for _, can := range test.tasks {
				want = want || can == task
			}
			if got := aiModelCan(m, task); got != want {
				t.Errorf("%s: %v = %v, want %v", name, task, got, want)
			}
		}
	}
}

func TestAutomaticRouteIsTheCheapest(t *testing.T) {
	price := func(in, out string) func(*aiModel) {
		return func(m *aiModel) { m.Price.InputPer1M, m.Price.OutputPer1M = in, out }
	}
	models := []*aiModel{
		aiTestModel(1, "z-tie", price("0.1", "0.4")),
		aiTestModel(2, "dear", price("5", "30")),
		aiTestModel(3, "cheap-in-dear-out", price("0.01", "10")),
		aiTestModel(4, "a-tie", price("0.1", "0.4")),
		aiTestModel(5, "a-tie", func(m *aiModel) { price("0.10", "0.40")(m); m.providerKey = "other" }),
	}
	want := []pgtype.UUID{aiTestID(4), aiTestID(1), aiTestID(5), aiTestID(3), aiTestID(2)}
	for range models {
		got := eligibleAiModels(models, dentalv1.AiTaskType_AI_TASK_TYPE_ASSISTANT_TEXT)
		for i, m := range got {
			if m.id != want[i] {
				t.Fatalf("place %d is %s of %s", i, m.Key, m.providerKey)
			}
		}
		models = append(models[1:], models[0]) // the order they are read in does not matter
	}
}

func TestEffectiveAiModel(t *testing.T) {
	cheap, fixed, fallback := aiTestModel(1, "cheap", nil), aiTestModel(2, "fixed", nil), aiTestModel(3, "fallback", nil)
	all := []*aiModel{cheap, fixed, fallback}
	without := []*aiModel{cheap, fallback}
	for name, test := range map[string]struct {
		route    aiRoute
		eligible []*aiModel
		listed   bool
		want     *aiModel
		warning  string
	}{
		"automatic":                   {aiRoute{}, all, false, cheap, ""},
		"automatic, no model":         {aiRoute{}, nil, false, nil, ""},
		"fixed":                       {aiRoute{fixed: fixed.id, fallback: fallback.id}, all, true, fixed, ""},
		"fixed dropped by provider":   {aiRoute{fixed: fixed.id, fallback: fallback.id}, without, false, cheap, "ai_model_not_listed"},
		"fixed dropped, none left":    {aiRoute{fixed: fixed.id}, nil, false, nil, "ai_model_not_listed"},
		"fixed disabled":              {aiRoute{fixed: fixed.id, fallback: fallback.id}, without, true, fallback, "ai_model_not_eligible"},
		"fixed disabled, no fallback": {aiRoute{fixed: fixed.id}, without, true, nil, "ai_model_not_eligible"},
		"both disabled":               {aiRoute{fixed: fixed.id, fallback: fallback.id}, []*aiModel{cheap}, true, nil, "ai_model_not_eligible"},
	} {
		if got, warning := effectiveAiModel(test.route, test.eligible, test.listed); got != test.want || warning != test.warning {
			t.Errorf("%s: %+v, %q", name, got, warning)
		}
	}
}

func TestPlanAiRefresh(t *testing.T) {
	yes, no, tokens := true, false, int32(1000)
	same := func(m *aiModel) { m.Vision, m.ContextTokens = &yes, &tokens }
	stored := []*aiModel{
		aiTestModel(1, "same", same),
		aiTestModel(2, "dearer", nil),
		aiTestModel(3, "sees", func(m *aiModel) { m.Vision = &no }),
		aiTestModel(4, "gone", nil),
		aiTestModel(5, "gone before", func(m *aiModel) { m.listed = false }),
		aiTestModel(6, "back", func(m *aiModel) { m.listed = false }),
		aiTestModel(7, "no price now", nil),
	}
	otherYes, otherTokens := true, int32(1000)
	entry := func(key string, change func(*provider.Model)) provider.Model {
		m := aiTestModel(0, key, nil).Model
		if change != nil {
			change(&m)
		}
		return m
	}
	plan := planAiRefresh(stored, provider.Catalogue{Skipped: 3, Models: []provider.Model{
		entry("same", func(m *provider.Model) { m.Vision, m.ContextTokens = &otherYes, &otherTokens }),
		entry("dearer", func(m *provider.Model) { m.Price.InputPer1M = "2" }),
		entry("sees", func(m *provider.Model) { m.Vision = &yes }),
		entry("new", nil),
		entry("back", nil),
		entry("no price now", func(m *provider.Model) { m.Price = provider.Price{} }),
	}})

	if len(plan.added) != 1 || plan.added[0].Key != "new" || plan.skipped != 3 {
		t.Errorf("added = %+v, %d skipped", plan.added, plan.skipped)
	}
	if len(plan.gone) != 1 || plan.gone[0] != aiTestID(4) {
		t.Errorf("gone = %v", plan.gone)
	}
	changed := map[string][2]bool{}
	for _, c := range plan.changed {
		changed[c.new.Key] = [2]bool{c.price, c.metadata}
	}
	want := map[string][2]bool{"dearer": {true, false}, "sees": {false, true}, "back": {false, true}, "no price now": {true, false}}
	if len(changed) != len(want) {
		t.Errorf("changed = %v, want %v", changed, want)
	}
	for key, w := range want {
		if changed[key] != w {
			t.Errorf("%s: price, metadata = %v, want %v", key, changed[key], w)
		}
	}
}

func TestAiProviderStatus(t *testing.T) {
	for _, test := range []struct {
		configured, enabled bool
		last                string
		want                dentalv1.AiProviderStatus
	}{
		{false, true, "configured", dentalv1.AiProviderStatus_AI_PROVIDER_STATUS_MISSING_CREDENTIALS},
		{true, true, "missing_credentials", dentalv1.AiProviderStatus_AI_PROVIDER_STATUS_CONFIGURED}, // never checked since the key came
		{true, false, "configured", dentalv1.AiProviderStatus_AI_PROVIDER_STATUS_DISABLED},
		{true, false, "connection_error", dentalv1.AiProviderStatus_AI_PROVIDER_STATUS_CONNECTION_ERROR},
		{true, true, "connection_error", dentalv1.AiProviderStatus_AI_PROVIDER_STATUS_CONNECTION_ERROR},
	} {
		if got := aiProviderStatus(test.configured, test.enabled, test.last); got != test.want {
			t.Errorf("%+v: %v", test, got)
		}
	}
}
