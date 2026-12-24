package service

import (
	"context"
	"testing"
	"time"

	dentalv1 "dental-server/gen/dental/v1"
	"dental-server/internal/ai/provider"
)

// The owner's own yes to voice, and what is stored of a transcription.
func TestVoiceSwitchAndTranscription(t *testing.T) {
	e := newAssistantDB(t, answerDone)
	ctx := context.Background()
	e.ai.Hear = func(provider.TranscriptionRequest) (provider.TranscriptionReply, error) {
		seconds := int32(2000)
		return provider.TranscriptionReply{RequestID: "voice-1", Text: "MARKER-HEARD", AudioMilliseconds: &seconds}, nil
	}
	for _, sql := range []string{
		`INSERT INTO ai_models (provider_key, model_key, mode, enabled, accepted_audio_formats) VALUES ('avalai', 'v', 'transcription', true, ARRAY['audio/wav'])`,
		`INSERT INTO ai_model_prices (model_id, valid_from, input_per_1m, output_per_1m, audio_per_minute) SELECT id, now() - interval '1 hour', 0, 0, 0.006 FROM ai_models WHERE model_key = 'v'`,
	} {
		e.exec(sql)
	}
	voice := func(on bool, version uint32) (bool, error) {
		res, err := e.assistant.SetClinicAiEnabled(ctx, &dentalv1.SetClinicAiEnabledRequest{Enabled: true, DisclosureVersion: version, DisclosureLanguage: "en", VoiceEnabled: &on})
		return res.GetVoiceEnabled(), err
	}

	// The accepted text says nothing about voice.
	_, err := voice(true, 1)
	wantReason(t, "voice with a text about typed text", err, reasonAiVoiceNotEnabled)
	if a := e.access(e.assistant, "en"); a.GetVoiceEnabled() || a.GetMaxAudioFiles() != 0 {
		t.Errorf("voice is offered: %v", a)
	}

	// A text that does: AI has to be accepted again, and that is no yes to voice.
	e.deps.AIDisclosure = testDisclosure(2)
	e.deps.AIDisclosure.Voice = true
	if err := switchOn(e.assistant, 2, "en"); err != nil {
		t.Fatal(err)
	}
	if a := e.access(e.assistant, "en"); !a.GetAvailable() || a.GetVoiceEnabled() || a.GetMaxAudioFiles() != 1 || a.GetMaxAudioSeconds() != 180 {
		t.Errorf("access after the new text: %v", a)
	}
	_, err = e.assistant.StartTurn(ctx, voiceRequest(1, time.Second))
	wantReason(t, "a recording without the yes to voice", err, reasonAiVoiceNotEnabled)

	for _, on := range []bool{true, true, false, true} { // the second changes nothing
		if got, err := voice(on, 2); err != nil || got != on {
			t.Fatalf("voice %v: %v, %v", on, got, err)
		}
	}
	if n := e.count(`ai_audit WHERE action = 'enable' AND old_value ->> 'voice_enabled' <> new_value ->> 'voice_enabled'`); n != 3 {
		t.Errorf("%d audit records about voice, want 3", n)
	}
	if n := e.count(`ai_clinic_settings WHERE ai_enabled AND voice_enabled AND voice_disclosure_version = 2 AND voice_disclosure_language = 'en' AND voice_changed_by = changed_by`); n != 1 {
		t.Error("the yes to voice is not stored")
	}
	if a := e.access(e.assistant, "en"); !a.GetVoiceEnabled() {
		t.Errorf("access with voice: %v", a)
	}

	turn := e.start(voiceRequest(2, 1500*time.Millisecond))
	if turn.GetStatus() != completed || turn.GetTranscript() != "MARKER-HEARD" {
		t.Fatalf("transcription: %v", turn)
	}
	if n := e.count(`ai_turns WHERE NOT has_text AND audio_count = 1 AND image_count = 0 AND status = 'completed'`); n != 1 {
		t.Error("the turn is not stored as one recording")
	}
	// 2 started seconds at 0.006 USD per minute, 1,000,000 rials per USD, 20% markup.
	if n := e.count(`ai_provider_calls WHERE operation = 'transcription' AND task_type = 'transcription' AND input_audio_ms = 1500 AND audio_ms = 2000
		AND status = 'succeeded' AND cost_status = 'pending' AND cost_rials = 200 AND charge_rials = 240 AND reserved_cost_rials = 200`); n != 1 {
		t.Error("the call is not stored with its length and cost")
	}
	if n := e.count(`ai_ledger WHERE entry_type = 'charge' AND task_type = 'transcription' AND charge_rials = 240`); n != 1 {
		t.Error("the charge is not in the ledger")
	}

	// AI off is voice off, and AI on again is no yes to voice.
	if _, err := e.assistant.SetClinicAiEnabled(ctx, &dentalv1.SetClinicAiEnabledRequest{}); err != nil {
		t.Fatal(err)
	}
	if err := switchOn(e.assistant, 2, "en"); err != nil || e.access(e.assistant, "en").GetVoiceEnabled() {
		t.Errorf("voice came back with AI: %v", err)
	}

	// A text that includes voice: one yes for both, recorded for both. Turning off ends both.
	e.deps.AIDisclosure = testDisclosure(3)
	e.deps.AIDisclosure.Voice, e.deps.AIDisclosure.VoiceIncluded = true, true
	if a := e.access(e.assistant, "en"); a.GetVoiceEnabled() || a.GetClinicEnabled() {
		t.Errorf("access before the yes to the third text: %v", a)
	}
	for range 2 { // the second changes nothing
		if err := switchOn(e.assistant, 3, "en"); err != nil || !e.access(e.assistant, "en").GetVoiceEnabled() {
			t.Fatalf("one yes for both: %v", err)
		}
	}
	if n := e.count(`ai_clinic_settings WHERE ai_enabled AND voice_enabled AND disclosure_version = 3 AND voice_disclosure_version = 3 AND voice_changed_by = changed_by AND voice_changed_at = changed_at`); n != 1 {
		t.Error("the one yes is not stored for voice")
	}
	if n := e.count(`ai_audit WHERE action = 'enable' AND new_value ->> 'disclosure_version' = '3' AND new_value ->> 'voice_enabled' = 'true'`); n != 1 {
		t.Errorf("%d audit records of the one yes, want 1", n)
	}
	e.ai.Hear = func(provider.TranscriptionRequest) (provider.TranscriptionReply, error) {
		return provider.TranscriptionReply{RequestID: "voice-2", Text: "Heard"}, nil
	}
	if got := e.start(voiceRequest(3, time.Second)); got.GetStatus() != completed {
		t.Errorf("a recording after the one yes: %v", got)
	}
	if _, err := e.assistant.SetClinicAiEnabled(ctx, &dentalv1.SetClinicAiEnabledRequest{}); err != nil || e.access(e.assistant, "en").GetVoiceEnabled() {
		t.Errorf("voice after turning off: %v", err)
	}
}
