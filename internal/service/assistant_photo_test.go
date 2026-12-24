package service

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"image"
	"image/jpeg"
	"image/png"
	"log/slog"
	"strings"
	"testing"

	"connectrpc.com/connect"

	dentalv1 "dental-server/gen/dental/v1"
	"dental-server/internal/ai/provider"
)

// jpegOf is a grey photo with mark behind it, where a decoder stops.
func jpegOf(t testing.TB, width, height int, mark string) []byte {
	t.Helper()
	var b bytes.Buffer
	if err := jpeg.Encode(&b, image.NewGray(image.Rect(0, 0, width, height)), nil); err != nil {
		t.Fatal(err)
	}
	return append(b.Bytes(), mark...)
}

func photoRequest(turn byte, text string, photos ...[]byte) *dentalv1.StartTurnRequest {
	req := startRequest(turn, text)
	for _, data := range photos {
		req.Attachments = append(req.Attachments, &dentalv1.AssistantAttachment{MimeType: "image/jpeg", Data: data})
	}
	return req
}

// newPhotoEnv has an owner who accepted a text that covers photos, and one model that sees them.
func newPhotoEnv(t *testing.T, answer func(n int, req provider.ChatRequest) (provider.ChatReply, error)) *assistantEnv {
	t.Helper()
	e := newAssistantEnv(t, answer)
	yes := true
	e.store.standing.photoOptIn = true
	e.store.vision = []*aiModel{aiTestModel(8, "vision-test", func(m *aiModel) {
		m.Vision, m.FunctionCalling = &yes, &yes
		m.Price = provider.Price{InputPer1M: "0.3", OutputPer1M: "0.6"}
	})}
	return e
}

// AC-58, AC-75: photos go to the model with every request of their turn, and are gone after it.
func TestTurnWithPhotos(t *testing.T) {
	e := newPhotoEnv(t, searchThenAnswer)
	one, two := jpegOf(t, 1600, 1200, "MARKER-ONE"), jpegOf(t, 20, 10, "MARKER-TWO")
	req := photoRequest(1, "Give this one an appointment", one, two)
	req.Context = []*dentalv1.AssistantContextMessage{{Role: dentalv1.AssistantContextRole_ASSISTANT_CONTEXT_ROLE_USER, Text: "Hello"}}
	first := e.start(req)
	if first.GetStatus() != toolsRequired {
		t.Fatalf("first reply: %v", first)
	}
	if kept := e.store.turns[0].sealed; bytes.Contains(kept, []byte("MARKER")) || bytes.Contains(kept, []byte(base64.StdEncoding.EncodeToString([]byte("MARKER-ONE"))[:8])) {
		t.Error("the photos are kept in the clear")
	}
	if again := e.start(req); again.GetStep() != 1 || len(e.ai.Requests()) != 1 {
		t.Errorf("repeated: %v", again)
	}
	_, err := e.client.StartTurn(context.Background(), photoRequest(1, "Give this one an appointment", one))
	wantReason(t, "the same id with other photos", err, reasonAiTurnIDConflict)

	if second := e.submit(results(first, oneMatch)); second.GetStatus() != completed {
		t.Fatalf("second reply: %v", second)
	}
	for i, sent := range e.ai.Requests() {
		if sent.Model != "vision-test" || len(sent.Tools) != 5 || sent.Images() != 2 || !strings.Contains(sent.Messages[0].Content, photoRule) {
			t.Fatalf("request %d: %s with %d photos", i, sent.Model, sent.Images())
		}
		m := sent.Messages[2] // after the rules and "Hello"
		if m.Role != "user" || m.Content != req.GetText() || m.Images[0].MimeType != "image/jpeg" || !bytes.Equal(m.Images[0].Data, one) || !bytes.Equal(m.Images[1].Data, two) {
			t.Errorf("request %d: the photos are not with their message", i)
		}
	}
	if kept := e.store.turns[0].sealed; len(kept) > 200 {
		t.Errorf("%d bytes kept after the end", len(kept))
	}

	// 1,000 tokens in and 100 out, as the provider counted them. Before, 50,000 for each photo.
	if r := e.store.results[0]; r.costRials.FloatString(6) != "360.000000" {
		t.Errorf("cost %s", r.costRials.FloatString(6))
	}
	if call := e.store.calls[0]; call.images != 2 || call.maxInput < 100_000 || call.reservedCost.Cmp(rat("30000")) < 0 {
		t.Errorf("reserved %s for %d photos", call.reservedCost.FloatString(6), call.images)
	}

	// The next message is text only, for the usual model and without the rule about photos.
	e.start(startRequest(2, "Hello"))
	last := e.ai.Requests()[2]
	if last.Model != assistantModel || last.Images() != 0 || strings.Contains(last.Messages[0].Content, photoRule) {
		t.Errorf("the next message: %s with %d photos", last.Model, last.Images())
	}
}

func TestPhotoAlone(t *testing.T) {
	e := newPhotoEnv(t, func(int, provider.ChatRequest) (provider.ChatReply, error) { return says("ok"), nil })
	req := photoRequest(1, "", jpegOf(t, 10, 10, ""))
	req.AllowedTools = nil
	if turn := e.start(req); turn.GetStatus() != completed || e.ai.Requests()[0].Images() != 1 {
		t.Errorf("reply: %v", turn)
	}
}

func TestPhotoLimits(t *testing.T) {
	small := jpegOf(t, 10, 10, "")
	var drawn bytes.Buffer
	if err := png.Encode(&drawn, image.NewGray(image.Rect(0, 0, 10, 10))); err != nil {
		t.Fatal(err)
	}
	e := newPhotoEnv(t, searchThenAnswer)
	for _, test := range []struct {
		name, reason string
		req          *dentalv1.StartTurnRequest
	}{
		{"4 photos, 3 allowed", reasonAiTooManyAttachments, photoRequest(1, "x", small, small, small, small)},
		{"over 2 MiB", reasonAiAttachmentTooLarge, photoRequest(1, "x", append(bytes.Clone(small), make([]byte, maxImageBytes)...))},
		{"too many pixels", reasonAiAttachmentTooLarge, photoRequest(1, "x", jpegOf(t, 4097, 1, ""))},
		{"another type than stated", reasonAiUnsupportedMedia, photoRequest(1, "x", drawn.Bytes())},
		{"not a photo", reasonAiUnsupportedMedia, photoRequest(1, "x", []byte("%PDF-1.7 and much more of a document"))},
		{"empty", reasonInvalidArgument, photoRequest(1, "x", nil)},
	} {
		_, err := e.client.StartTurn(context.Background(), test.req)
		wantReason(t, test.name, err, test.reason)
		if connect.CodeOf(err) != connect.CodeInvalidArgument {
			t.Errorf("%s: code %v", test.name, connect.CodeOf(err))
		}
	}
	// A recording goes alone.
	e.store.standing.voiceOptIn = true
	mixed := photoRequest(1, "", small)
	mixed.Attachments = append(mixed.Attachments, &dentalv1.AssistantAttachment{MimeType: "audio/wav", Data: wavOf(1e9)})
	_, err := e.client.StartTurn(context.Background(), mixed)
	wantReason(t, "a photo and a recording", err, reasonAiTooManyAttachments)

	// An administrator can allow 4, or none.
	e.store.standing.limits.TurnMaxImages = 0
	_, err = e.client.StartTurn(context.Background(), photoRequest(1, "x", small))
	wantReason(t, "no photos allowed", err, reasonAiTooManyAttachments)
	if len(e.store.turns) != 0 || len(e.ai.Requests()) != 0 {
		t.Error("a refused photo left something behind")
	}
	e.store.standing.limits.TurnMaxImages = 4
	if turn := e.start(photoRequest(1, "x", small, small, small, small)); turn.GetStatus() != toolsRequired {
		t.Errorf("4 photos: %v", turn)
	}
}

// Whoever accepted only a text without photos, as version 1, sends none; typed text still works.
func TestNoPhotoWithoutATextAboutPhotos(t *testing.T) {
	e := newPhotoEnv(t, searchThenAnswer)
	e.store.standing.photoOptIn = false
	_, err := e.client.StartTurn(context.Background(), photoRequest(1, "x", jpegOf(t, 10, 10, "")))
	wantReason(t, "a photo under version 1", err, reasonAiTooManyAttachments)
	if len(e.store.turns) != 0 || len(e.ai.Requests()) != 0 {
		t.Error("the refused photo left something behind")
	}
	if turn := e.start(startRequest(2, "Hello")); turn.GetStatus() != toolsRequired {
		t.Errorf("text without photos: %v", turn)
	}

	// Also when the yes ends in the middle of a turn: the next call does not go out.
	e = newPhotoEnv(t, searchThenAnswer)
	first := e.start(photoRequest(3, "x", jpegOf(t, 10, 10, "")))
	e.store.standing.photoOptIn = false
	sent := len(e.ai.Requests())
	if turn := e.submit(results(first, oneMatch)); turn.GetStatus() != failedTurn || turn.GetFailureReason() != reasonAiTooManyAttachments || len(e.ai.Requests()) != sent {
		t.Errorf("after the yes ended: %v", turn)
	}
}

func TestPhotoModels(t *testing.T) {
	no := false
	photo := jpegOf(t, 10, 10, "")
	for _, test := range []struct {
		name, reason string
		change       func(*assistantEnv)
	}{
		{"no model that sees", reasonAiNoModel, func(e *assistantEnv) { e.store.vision = nil }},
		{"it knows no tools", reasonAiNoModel, func(e *assistantEnv) { e.store.vision[0].FunctionCalling = &no }},
		{"daily cap", reasonAiDailyCapReached, func(e *assistantEnv) { e.store.day = rat("990000") }}, // enough for a text
		{"budget", reasonAiBudgetReached, func(e *assistantEnv) { e.store.month = rat("990000") }},
	} {
		e := newPhotoEnv(t, searchThenAnswer)
		test.change(e)
		if turn := e.start(photoRequest(1, "x", photo)); turn.GetStatus() != failedTurn || turn.GetFailureReason() != test.reason || len(e.ai.Requests()) != 0 {
			t.Errorf("%s: %v", test.name, turn)
		}
	}
	// Without tools it needs none.
	e := newPhotoEnv(t, func(int, provider.ChatRequest) (provider.ChatReply, error) { return says("ok"), nil })
	e.store.vision[0].FunctionCalling = &no
	req := photoRequest(1, "x", photo)
	req.AllowedTools = nil
	if turn := e.start(req); turn.GetStatus() != completed {
		t.Errorf("without tools: %v", turn)
	}
}

// AC-75: nothing of a photo is in a log line, whatever happens to it.
func TestPhotosAreNotLogged(t *testing.T) {
	var log bytes.Buffer
	before := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&log, &slog.HandlerOptions{Level: slog.LevelDebug})))
	defer slog.SetDefault(before)
	const marker = "MARKER-7319"
	for _, failure := range []error{nil, &provider.Error{Category: provider.Timeout}, errors.New("not asked")} {
		e := newPhotoEnv(t, func(int, provider.ChatRequest) (provider.ChatReply, error) { return says(marker), failure })
		e.start(photoRequest(1, "x", jpegOf(t, 10, 10, marker)))
	}
	if text := log.String(); log.Len() == 0 || strings.Contains(text, "MARKER") || strings.Contains(text, base64.StdEncoding.EncodeToString([]byte(marker))[:8]) {
		t.Errorf("log: %s", text)
	}
}
