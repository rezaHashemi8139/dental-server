package service

import (
	"context"
	"testing"
	"time"

	dentalv1 "dental-server/gen/dental/v1"
	"dental-server/internal/ai/disclosure"
	"dental-server/internal/ai/provider"
)

// The text of this build for a clinic whose owner accepted version 1: everything is off until he accepts
// it, then text and photos work, and voice too if the text includes it, or else after a yes of its own.
func TestNewTextInAClinicThatAcceptedTheFirst(t *testing.T) {
	e := newAssistantDB(t, answerDone)
	ctx := context.Background()
	e.ai.Hear = func(provider.TranscriptionRequest) (provider.TranscriptionReply, error) {
		seconds := int32(1000)
		return provider.TranscriptionReply{RequestID: "voice-1", Text: "Heard", AudioMilliseconds: &seconds}, nil
	}
	for _, sql := range []string{
		`UPDATE ai_models SET supports_vision = true`,
		`INSERT INTO ai_models (provider_key, model_key, mode, enabled, accepted_audio_formats) VALUES ('avalai', 'v', 'transcription', true, ARRAY['audio/wav'])`,
		`INSERT INTO ai_model_prices (model_id, valid_from, input_per_1m, output_per_1m, audio_per_minute) SELECT id, now() - interval '1 hour', 0, 0, 0.006 FROM ai_models WHERE model_key = 'v'`,
	} {
		e.exec(sql)
	}
	photo := jpegOf(t, 40, 30, "x")
	if e.start(startRequest(1, "Hello")).GetStatus() != completed {
		t.Fatal("version 1 does not work before the new text")
	}
	calls := len(e.ai.Requests())

	text := disclosure.Current()
	e.deps.AIDisclosure = text
	for what, req := range map[string]*dentalv1.StartTurnRequest{
		"typed text": startRequest(2, "Hello"), "a photo": photoRequest(3, "x", photo), "a recording": voiceRequest(4, time.Second),
	} {
		_, err := e.assistant.StartTurn(ctx, req)
		wantReason(t, what+" before the new text", err, reasonAiClinicNotEnabled)
	}
	if len(e.ai.Requests()) != calls {
		t.Error("something was sent before the new text was accepted")
	}
	// The owner reads why, with the new words in his language; colleagues only that it is off.
	for _, language := range []string{"fa", "en", "de"} {
		if a := e.access(e.assistant, language); a.GetAvailable() || a.GetClinicEnabled() || a.GetVoiceEnabled() || a.GetMaxImages() != 0 ||
			a.GetReason() != reasonAiDisclosureOutdated || a.GetDisclosureVersion() != text.Version ||
			a.GetDisclosureText() != text.Texts[language] || a.GetDisclosureLanguage() != language {
			t.Errorf("the owner's access in %s: %v", language, a)
		}
	}
	e.signUp("nurse")
	e.exec(`INSERT INTO clinic_members (clinic_id, user_id) VALUES ($1, $2)`, e.clinicID, optionalUUID(e.userID("nurse")))
	if a := e.access(e.session("nurse", e.clinicID, false), "fa"); a.GetAvailable() || a.GetReason() != reasonAiClinicNotEnabled || a.GetDisclosureText() != "" {
		t.Errorf("a colleague's access: %v", a)
	}

	if err := switchOn(e.assistant, text.Version, "fa"); err != nil {
		t.Fatal(err)
	}
	if a := e.access(e.assistant, "fa"); !a.GetAvailable() || !a.GetClinicEnabled() || a.GetVoiceEnabled() != text.VoiceIncluded || a.GetMaxImages() == 0 || a.GetMaxAudioFiles() != 1 {
		t.Errorf("access after the yes: %v", a)
	}
	if n := e.count(`ai_disclosures WHERE version = $2 AND language = 'fa' AND body = $1`, text.Texts["fa"], int64(text.Version)); n != 1 {
		t.Error("the accepted words are not stored")
	}
	if e.start(startRequest(5, "Hello")).GetStatus() != completed || e.start(photoRequest(6, "x", photo)).GetStatus() != completed {
		t.Error("typed text or a photo after the yes")
	}
	if !text.VoiceIncluded {
		_, err := e.assistant.StartTurn(ctx, voiceRequest(7, time.Second))
		wantReason(t, "a recording without its own yes", err, reasonAiVoiceNotEnabled)
		yes := true
		if _, err := e.assistant.SetClinicAiEnabled(ctx, &dentalv1.SetClinicAiEnabledRequest{Enabled: true, DisclosureVersion: text.Version, DisclosureLanguage: "fa", VoiceEnabled: &yes}); err != nil {
			t.Fatal(err)
		}
	}
	if turn := e.start(voiceRequest(8, time.Second)); turn.GetStatus() != completed || turn.GetTranscript() != "Heard" {
		t.Errorf("a recording after the yes: %v", turn)
	}
}
