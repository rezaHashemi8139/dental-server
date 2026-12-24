package service

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/jackc/pgx/v5/pgtype"

	dentalv1 "dental-server/gen/dental/v1"
	"dental-server/gen/dental/v1/dentalv1connect"
)

// countedBody tells whether anything of it was read.
type countedBody struct {
	io.Reader
	read atomic.Int64
}

func (b *countedBody) Read(p []byte) (int, error) {
	n, err := b.Reader.Read(p)
	b.read.Add(int64(n))
	return n, err
}

func TestUploadsWithoutSessionAreNotRead(t *testing.T) {
	next := http.HandlerFunc(func(http.ResponseWriter, *http.Request) { t.Error("the request went on") })
	guard := guardUploads(next, func(context.Context, http.Header, string) (Session, error) {
		return Session{}, fail(connect.CodeUnauthenticated, reasonUnauthenticated)
	})
	body := &countedBody{Reader: bytes.NewReader(make([]byte, 1<<20))}
	req := httptest.NewRequest(http.MethodPost, dentalv1connect.AssistantServiceStartTurnProcedure, body)
	req.Header.Set("Content-Type", "application/proto")
	res := httptest.NewRecorder()
	guard.ServeHTTP(res, req)
	if res.Code != http.StatusUnauthorized || !bytes.Contains(res.Body.Bytes(), []byte(reasonUnauthenticated)) || body.read.Load() != 0 {
		t.Errorf("status %d, %s, %d bytes read", res.Code, res.Body, body.read.Load())
	}
}

func TestUploadPlaces(t *testing.T) {
	places := &uploads{open: map[pgtype.UUID]int{}}
	for i := range uploadPlaces {
		if !places.take(aiTestID(byte(i / uploadPlacesPerInstallation))) {
			t.Fatalf("no place %d", i)
		}
	}
	if places.take(aiTestID(99)) {
		t.Error("more places than there are")
	}
	places.free(aiTestID(0))
	if places.take(aiTestID(1)) {
		t.Error("a third place for one computer")
	}
	if !places.take(aiTestID(0)) || places.total != uploadPlaces {
		t.Error("a free place was not given again")
	}
}

// The place is free once the body has been read, long before the answer is ready.
func TestUploadPlaceIsFreeAfterReading(t *testing.T) {
	var guard http.Handler
	send := func(kind string) int {
		req := httptest.NewRequest(http.MethodPost, dentalv1connect.AssistantServiceStartTurnProcedure, bytes.NewReader([]byte("body")))
		req.Header.Set("Content-Type", "application/proto")
		req.Header.Set("Kind", kind)
		res := httptest.NewRecorder()
		guard.ServeHTTP(res, req)
		return res.Code
	}
	var unread, read int
	guard = guardUploads(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		switch r.Header.Get("Kind") {
		case "first":
			send("second")
		case "second": // two bodies are unread now
			unread = send("third")
			_, _ = io.Copy(io.Discard, r.Body)
			read = send("third")
		}
	}), func(context.Context, http.Header, string) (Session, error) { return Session{InstallationID: aiTestID(1)}, nil })
	if first := send("first"); first != http.StatusOK || unread != http.StatusTooManyRequests || read != http.StatusOK {
		t.Errorf("status %d, beside two unread bodies %d, beside one %d", first, unread, read)
	}
}

// The limits are per call, and count after decompression.
func TestAssistantReadLimits(t *testing.T) {
	e := newVoiceEnv(t, hears("x"))
	service := NewAssistantService(&Deps{Now: time.Now}, mustTurnKeys(t), nil)
	service.store = e.store
	mux := http.NewServeMux()
	path, handler := dentalv1connect.NewAssistantServiceHandler(service, AssistantReadLimits())
	mux.Handle(path, guardUploads(handler, func(context.Context, http.Header, string) (Session, error) { return e.session, nil }))
	server := httptest.NewServer(mux)
	defer server.Close()
	client := dentalv1connect.NewAssistantServiceClient(server.Client(), server.URL, connect.WithSendGzip())
	_, err := client.CancelTurn(context.Background(), &dentalv1.CancelTurnRequest{TurnId: make([]byte, 70<<10)})
	if connect.CodeOf(err) != connect.CodeResourceExhausted {
		t.Errorf("a large cancel: %v", err)
	}
	req := voiceRequest(1, time.Second)
	req.Attachments[0].Data = make([]byte, 12<<20)
	if _, err = client.StartTurn(context.Background(), req); connect.CodeOf(err) != connect.CodeResourceExhausted {
		t.Errorf("a start that unpacks to 12 MiB: %v", err)
	}
}
