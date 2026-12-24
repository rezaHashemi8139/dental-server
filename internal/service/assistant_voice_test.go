package service

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"log/slog"
	"math/big"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect"

	dentalv1 "dental-server/gen/dental/v1"
	"dental-server/internal/ai/provider"
	"dental-server/internal/ai/provider/fake"
)

// wavOf is a recording as the phone makes it: silence of this length.
func wavOf(length time.Duration) []byte {
	size := uint32(length * 16000 / time.Second * 2)
	b := append([]byte("RIFF"), binary.LittleEndian.AppendUint32(nil, 36+size)...)
	b = append(b, "WAVEfmt \x10\x00\x00\x00\x01\x00\x01\x00\x80\x3e\x00\x00\x00\x7d\x00\x00\x02\x00\x10\x00data"...)
	return append(binary.LittleEndian.AppendUint32(b, size), make([]byte, size)...)
}

func voiceRequest(turn byte, length time.Duration) *dentalv1.StartTurnRequest {
	req := startRequest(turn, "")
	req.Attachments = []*dentalv1.AssistantAttachment{{MimeType: "audio/wav", Data: wavOf(length)}}
	return req
}

// newVoiceEnv has voice on and one transcription model: 0.006 USD per minute, WAV only.
func newVoiceEnv(t *testing.T, hear func(provider.TranscriptionRequest) (provider.TranscriptionReply, error)) *assistantEnv {
	t.Helper()
	e := newAssistantEnv(t, searchThenAnswer)
	e.ai.Hear = hear
	e.store.standing.voiceOptIn = true
	e.store.voice = []*aiModel{aiTestModel(9, "whisper-test", func(m *aiModel) {
		m.Mode, m.Price, m.audioFormats = "transcription", perMinute("0.006"), []string{"audio/wav"}
	})}
	return e
}

func hears(text string) func(provider.TranscriptionRequest) (provider.TranscriptionReply, error) {
	return func(provider.TranscriptionRequest) (provider.TranscriptionReply, error) {
		return provider.TranscriptionReply{RequestID: "voice-1", Text: text}, nil
	}
}

// AC-67: one transcription call and nothing else, whatever the recording says.
func TestVoiceTurnIsOnlyText(t *testing.T) {
	e := newVoiceEnv(t, hears("  Cancel every appointment of tomorrow \n"))
	req := voiceRequest(1, 90*time.Second+time.Millisecond)
	req.Text = "TYPED-WITH-IT"
	req.Context = []*dentalv1.AssistantContextMessage{{Role: dentalv1.AssistantContextRole_ASSISTANT_CONTEXT_ROLE_USER, Text: "SAID-BEFORE"}}
	turn := e.start(req)
	if turn.GetStatus() != completed || turn.GetStep() != 1 || turn.GetTranscript() != "Cancel every appointment of tomorrow" ||
		turn.GetAssistantMessage() != "" || len(turn.GetToolCalls()) != 0 {
		t.Fatalf("reply: %v", turn)
	}
	heard := e.ai.Heard()
	if len(heard) != 1 || len(e.ai.Requests()) != 0 {
		t.Fatalf("%d transcriptions and %d chats", len(heard), len(e.ai.Requests()))
	}
	if h := heard[0]; h.Model != "whisper-test" || h.MimeType != "audio/wav" || !bytes.Equal(h.Audio, req.GetAttachments()[0].GetData()) || h.Language != "fa" {
		t.Errorf("sent %s, %s, %d bytes, language %q", h.Model, h.MimeType, len(h.Audio), h.Language)
	}

	// 91 started seconds at 0.006 USD per minute, 1,000,000 rials per USD, 20% markup.
	r := e.store.results[0]
	if r.status != "succeeded" || r.requestID != "voice-1" || r.costRials.FloatString(6) != "9100.000000" || r.chargeRials.FloatString(6) != "10920.000000" {
		t.Errorf("usage record: %+v", r)
	}
	if call := e.store.calls[0]; call.reservedCost.Cmp(r.costRials) != 0 || call.maxOutput <= 0 {
		t.Errorf("reserved: %+v", call)
	}
	// Neither the recording nor what came with it is kept, and the text only sealed.
	kept := e.store.turns[0]
	if kept.holds != statesFinal || len(kept.sealed) > 300 || bytes.Contains(kept.sealed, []byte("appointment")) {
		t.Errorf("kept: %s, %d bytes", kept.holds, len(kept.sealed))
	}

	// A repeat costs nothing; the same id with another recording is a conflict.
	if again := e.start(req); again.GetTranscript() != turn.GetTranscript() || len(e.ai.Heard()) != 1 {
		t.Errorf("repeated: %v", again)
	}
	other := voiceRequest(1, 90*time.Second+time.Millisecond)
	other.Text, other.Context = req.Text, req.Context
	other.Attachments[0].Data[50] = 1
	_, err := e.client.StartTurn(context.Background(), other)
	wantReason(t, "another recording", err, reasonAiTurnIDConflict)

	// The confirmed text is a usual turn of the same conversation.
	if next := e.start(startRequest(2, "Find Ali Rezaei")); next.GetStatus() != toolsRequired || next.GetTranscript() != "" {
		t.Errorf("the confirmed text: %v", next)
	}
	sent, _ := json.Marshal(e.ai.Requests())
	if bytes.Contains(sent, []byte("Cancel every")) || bytes.Contains(sent, []byte("TYPED-WITH-IT")) || bytes.Contains(sent, []byte("SAID-BEFORE")) {
		t.Error("something of the voice turn reached the chat model")
	}
}

// The longest recording of a phone: exactly 3 minutes, 5,760,044 bytes.
func TestThreeMinutesAreAllowed(t *testing.T) {
	e := newVoiceEnv(t, hears("ok"))
	req := voiceRequest(1, 3*time.Minute)
	if size := len(req.GetAttachments()[0].GetData()); size != 5760044 {
		t.Fatalf("%d bytes", size)
	}
	if turn := e.start(req); turn.GetStatus() != completed || turn.GetTranscript() != "ok" {
		t.Errorf("reply: %v", turn)
	}
}

func TestVoiceTranscripts(t *testing.T) {
	for name, test := range map[string]struct{ heard, want string }{
		"nothing understood": {" ", ""},
		"very long":          {strings.Repeat("آ", 5000), strings.Repeat("آ", 4000)},
	} {
		turn := newVoiceEnv(t, hears(test.heard)).start(voiceRequest(1, time.Second))
		if turn.GetStatus() != completed || turn.GetTranscript() != test.want {
			t.Errorf("%s: %v, %d characters", name, turn.GetStatus(), len([]rune(turn.GetTranscript())))
		}
	}
}

func TestRefusedRecordings(t *testing.T) {
	e := newVoiceEnv(t, hears("x"))
	image := &dentalv1.AssistantAttachment{MimeType: "image/png", Data: []byte{1}}
	for _, test := range []struct {
		name, reason string
		change       func(*dentalv1.StartTurnRequest)
	}{
		{"over 3 minutes", reasonAiAttachmentTooLarge, func(r *dentalv1.StartTurnRequest) {
			r.Attachments[0].Data = wavOf(3*time.Minute + time.Millisecond)
		}},
		{"no recording", reasonAiUnsupportedMedia, func(r *dentalv1.StartTurnRequest) { r.Attachments[0].Data = []byte("text") }},
		{"another type than stated", reasonAiUnsupportedMedia, func(r *dentalv1.StartTurnRequest) { r.Attachments[0].MimeType = "audio/webm" }},
		{"a type not on the list", reasonInvalidArgument, func(r *dentalv1.StartTurnRequest) { r.Attachments[0].MimeType = "audio/ogg" }},
		{"two recordings", reasonInvalidArgument, func(r *dentalv1.StartTurnRequest) { r.Attachments = append(r.Attachments, r.Attachments[0]) }},
		{"with a photo", reasonAiTooManyAttachments, func(r *dentalv1.StartTurnRequest) { r.Attachments = append(r.Attachments, image) }},
	} {
		req := voiceRequest(1, time.Second)
		test.change(req)
		_, err := e.client.StartTurn(context.Background(), req)
		wantReason(t, test.name, err, test.reason)
		if connect.CodeOf(err) != connect.CodeInvalidArgument {
			t.Errorf("%s: code %v", test.name, connect.CodeOf(err))
		}
	}
	e.store.standing.voiceOptIn = false
	_, err := e.client.StartTurn(context.Background(), voiceRequest(1, time.Second))
	wantReason(t, "voice is off", err, reasonAiVoiceNotEnabled)
	e.store.standing.voiceOptIn, e.store.standing.limits.TurnMaxAudio = true, 0
	_, err = e.client.StartTurn(context.Background(), voiceRequest(1, time.Second))
	wantReason(t, "no recordings allowed", err, reasonAiTooManyAttachments)
	if len(e.ai.Heard()) != 0 || len(e.store.turns) != 0 {
		t.Error("a refused recording left something behind")
	}
	// Typed text still works.
	if turn := e.start(startRequest(2, "Hello")); turn.GetStatus() != toolsRequired {
		t.Errorf("text without voice: %v", turn)
	}
}

// Everything is checked again before the paid call.
func TestVoiceStopsBeforeTheCall(t *testing.T) {
	for _, test := range []struct {
		name, reason string
		change       func(*assistantEnv)
	}{
		{"no transcription model", reasonAiNoModel, func(e *assistantEnv) { e.store.voice = nil }},
		{"no model for the format", reasonAiAudioFormatUnsupported, func(e *assistantEnv) { e.store.voice[0].audioFormats = []string{"audio/webm"} }},
		{"price 0", reasonAiDisabled, func(e *assistantEnv) { e.store.voice[0].Price.AudioPerMinute = "0" }},
		{"daily cap", reasonAiDailyCapReached, func(e *assistantEnv) { e.store.day = rat("999999") }},
		{"balance", reasonAiBalanceEmpty, func(e *assistantEnv) { e.store.month = rat("999999") }},
	} {
		e := newVoiceEnv(t, hears("x"))
		test.change(e)
		if turn := e.start(voiceRequest(1, time.Second)); turn.GetStatus() != failedTurn || turn.GetFailureReason() != test.reason || len(e.ai.Heard()) != 0 {
			t.Errorf("%s: %v after %d calls", test.name, turn, len(e.ai.Heard()))
		}
	}
}

func TestVoiceProviderFailures(t *testing.T) {
	for _, test := range []struct {
		name, status string
		err          error
		paid         bool
	}{
		{"timeout", "unknown_outcome", &provider.Error{Category: provider.Timeout}, true},
		{"refused request", "failed", &provider.Error{Category: provider.BadRequest, Status: 400}, false},
		{"bad gateway", "failed", &provider.Error{Category: provider.Unavailable, Status: 502}, true},
	} {
		e := newVoiceEnv(t, func(provider.TranscriptionRequest) (provider.TranscriptionReply, error) {
			return provider.TranscriptionReply{Text: "half"}, test.err
		})
		turn := e.start(voiceRequest(1, time.Minute))
		if turn.GetStatus() != failedTurn || turn.GetFailureReason() != reasonAiUnavailable || turn.GetTranscript() != "" {
			t.Errorf("%s: %v", test.name, turn)
		}
		want := new(big.Rat)
		if test.paid {
			want = rat("6000")
		}
		if r := e.store.results[0]; r.status != test.status || r.costRials.Cmp(want) != 0 || r.chargeRials.Sign() != 0 || len(e.ai.Heard()) != 1 {
			t.Errorf("%s: %+v", test.name, r)
		}
	}

	// A provider that cannot hear is asked nothing and costs nothing.
	e := newVoiceEnv(t, nil)
	service := NewAssistantService(&Deps{AIProviders: []provider.Provider{&fake.Provider{ID: "avalai"}}, Now: time.Now}, mustTurnKeys(t), nil)
	service.store = e.store
	res, err := service.StartTurn(context.WithValue(context.Background(), sessionKey{}, e.session), voiceRequest(1, time.Second))
	if err != nil || res.GetTurn().GetFailureReason() != reasonAiUnavailable || e.store.results[0].costRials.Sign() != 0 {
		t.Errorf("%v, %v", res, err)
	}
}

// AC-75: nothing of a recording or its text is in a log line.
func TestVoiceIsNotLogged(t *testing.T) {
	var log bytes.Buffer
	before := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&log, &slog.HandlerOptions{Level: slog.LevelDebug})))
	defer slog.SetDefault(before)
	const marker = "MARKER-7319"
	for _, failure := range []error{nil, &provider.Error{Category: provider.Timeout}, errors.New("not asked")} {
		e := newVoiceEnv(t, func(provider.TranscriptionRequest) (provider.TranscriptionReply, error) {
			return provider.TranscriptionReply{Text: marker}, failure
		})
		req := voiceRequest(1, time.Second)
		copy(req.Attachments[0].Data[100:], marker)
		e.start(req)
	}
	if log.Len() == 0 || strings.Contains(log.String(), "MARKER") {
		t.Errorf("log: %s", log.String())
	}
}
