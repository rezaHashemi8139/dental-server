package service

import (
	"context"
	"testing"
)

// The owner's yes to photos comes with the text that covers them, and what is stored of a photo.
func TestPhotosInTheDatabase(t *testing.T) {
	e := newAssistantDB(t, searchThenAnswer)
	ctx := context.Background()
	e.exec(`UPDATE ai_models SET supports_vision = true`)
	photo := jpegOf(t, 40, 30, "MARKER-PHOTO")

	// Version 1 says nothing about photos: none is offered and none is taken, with a model that could.
	if a := e.access(e.assistant, "en"); !a.GetAvailable() || a.GetMaxImages() != 0 || a.GetMaxImageBytes() != 0 {
		t.Errorf("access under version 1: %v", a)
	}
	_, err := e.assistant.StartTurn(ctx, photoRequest(1, "x", photo))
	wantReason(t, "a photo under version 1", err, reasonAiTooManyAttachments)
	if n := e.count(`ai_turns`) + e.count(`ai_turn_states`) + e.count(`ai_provider_calls`); n != 0 || len(e.ai.Requests()) != 0 {
		t.Error("the refused photo left something behind")
	}

	// The build has a text with photos; the clinic accepted only version 1.
	e.deps.AIDisclosure = testDisclosure(2)
	e.deps.AIDisclosure.Photos = true
	if a := e.access(e.assistant, "en"); a.GetAvailable() || a.GetMaxImages() != 0 {
		t.Errorf("access before the new text was accepted: %v", a)
	}
	if _, err = e.assistant.StartTurn(ctx, photoRequest(1, "x", photo)); err == nil || len(e.ai.Requests()) != 0 {
		t.Error("a photo was taken before the new text was accepted")
	}

	if err := switchOn(e.assistant, 2, "en"); err != nil {
		t.Fatal(err)
	}
	if a := e.access(e.assistant, "en"); !a.GetAvailable() || a.GetMaxImages() != 3 || a.GetMaxImageBytes() != maxImageBytes {
		t.Errorf("access after the new text: %v", a)
	}
	first := e.start(photoRequest(1, "x", photo, photo))
	if first.GetStatus() != toolsRequired || e.ai.Requests()[0].Images() != 2 {
		t.Fatalf("first reply: %v", first)
	}
	if n := e.count(`ai_turn_states WHERE position('MARKER'::bytea IN sealed) > 0 OR position(convert_to(encode('MARKER-PHO'::bytea, 'base64'), 'UTF8') IN sealed) > 0`); n != 0 {
		t.Error("the photo is stored in the clear")
	}
	if n := e.count(`ai_turns WHERE has_text AND image_count = 2 AND audio_count = 0`); n != 1 {
		t.Error("the turn is not stored with 2 photos")
	}
	if n := e.count(`ai_provider_calls WHERE task_type = 'vision' AND operation = 'chat' AND image_count = 2 AND status = 'succeeded'`); n != 1 {
		t.Error("the call is not stored with its photos")
	}
	if turn := e.submit(results(first, oneMatch)); turn.GetStatus() != completed {
		t.Fatalf("second reply: %v", turn)
	}
	if n := e.count(`ai_turn_states WHERE octet_length(sealed) > 500`); n != 0 {
		t.Error("the photos are kept after the turn")
	}
	if n := e.count(`ai_ledger WHERE entry_type = 'charge' AND task_type = 'vision'`); n != 2 {
		t.Errorf("%d charges for photos, want 2", n)
	}
	// A message without a photo counts none.
	e.start(startRequest(2, "Hello"))
	if n := e.count(`ai_provider_calls WHERE task_type = 'assistant_tools' AND image_count IS NULL`); n != 1 {
		t.Error("a call without photos")
	}
}
