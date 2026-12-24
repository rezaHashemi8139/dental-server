package service

import (
	"context"
	"io"
	"log/slog"
	"net/http"
	"sync"
	"time"

	"connectrpc.com/connect"
	"github.com/jackc/pgx/v5/pgtype"

	"dental-server/gen/dental/v1/dentalv1connect"
	"dental-server/internal/releases"
)

const (
	// 4 photos of 2 MiB, or a recording of 10 MiB, and the rest of a request.
	maxStartBytes  = 11 << 20
	maxResultBytes = 512 << 10
	maxOtherBytes  = 64 << 10
	// How many requests with a large body may be read at the same time.
	uploadPlaces                = 16
	uploadPlacesPerInstallation = 2
	startReadTime               = 90 * time.Second
	otherReadTime               = 15 * time.Second
)

func assistantBodyLimit(procedure string) int {
	switch procedure {
	case dentalv1connect.AssistantServiceStartTurnProcedure:
		return maxStartBytes
	case dentalv1connect.AssistantServiceSubmitToolResultsProcedure:
		return maxResultBytes
	default:
		return maxOtherBytes
	}
}

// AssistantReadLimits limits a request of AssistantService after it was decompressed.
func AssistantReadLimits() connect.HandlerOption {
	return connect.WithConditionalHandlerOptions(func(spec connect.Spec) []connect.HandlerOption {
		return []connect.HandlerOption{connect.WithReadMaxBytes(assistantBodyLimit(spec.Procedure))}
	})
}

// GuardUploads checks the caller before the first byte of a request's body is read: connect
// reads the whole body before any interceptor runs, so that otherwise anyone could fill the
// server's memory. The interceptors still run afterwards.
func GuardUploads(d *Deps, store *releases.Store, notReady func() error, next http.Handler) http.Handler {
	return guardUploads(next, func(ctx context.Context, header http.Header, procedure string) (Session, error) {
		if err := checkAppVersion(store, header); err != nil {
			return Session{}, err
		}
		if notReady() != nil {
			return Session{}, fail(connect.CodeUnavailable, reasonUnavailable)
		}
		return loadSession(ctx, d, header, procedure)
	})
}

func guardUploads(next http.Handler, check func(context.Context, http.Header, string) (Session, error)) http.Handler {
	refusals := connect.NewErrorWriter()
	places := &uploads{open: map[pgtype.UUID]int{}}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		refuseWith := func(err error) {
			slog.Warn("assistant request refused before its body", "procedure", r.URL.Path, "error", err)
			_ = refusals.Write(w, r, err)
		}
		if !refusals.IsSupported(r) { // no call at all, so nothing reads its body
			next.ServeHTTP(w, r)
			return
		}
		session, err := check(r.Context(), r.Header, r.URL.Path)
		if err != nil {
			refuseWith(err)
			return
		}
		readTime, release := otherReadTime, func() {}
		if r.URL.Path == dentalv1connect.AssistantServiceStartTurnProcedure {
			if !places.take(session.InstallationID) {
				refuseWith(refuse(reasonAiRateLimited))
				return
			}
			readTime, release = startReadTime, func() { places.free(session.InstallationID) }
		}
		control := http.NewResponseController(w)
		_ = control.SetReadDeadline(time.Now().Add(readTime)) // not supported only in tests
		body := &uploadBody{ReadCloser: http.MaxBytesReader(w, r.Body, int64(assistantBodyLimit(r.URL.Path))+maxOtherBytes)}
		body.done = sync.OnceFunc(func() {
			// Only reading has a limit here. Left in place, it would end the answer too.
			_ = control.SetReadDeadline(time.Time{})
			release()
		})
		defer body.done()
		r.Body = body
		next.ServeHTTP(w, r)
	})
}

// uploads counts the large bodies being read, in all and for each installation.
type uploads struct {
	mu    sync.Mutex
	total int
	open  map[pgtype.UUID]int
}

func (u *uploads) take(installation pgtype.UUID) bool {
	u.mu.Lock()
	defer u.mu.Unlock()
	if u.total >= uploadPlaces || u.open[installation] >= uploadPlacesPerInstallation {
		return false
	}
	u.total++
	u.open[installation]++
	return true
}

func (u *uploads) free(installation pgtype.UUID) {
	u.mu.Lock()
	defer u.mu.Unlock()
	u.total--
	if u.open[installation]--; u.open[installation] == 0 {
		delete(u.open, installation)
	}
}

// uploadBody calls done once the body has been read, long before the answer is ready.
type uploadBody struct {
	io.ReadCloser
	done func()
}

func (b *uploadBody) Read(p []byte) (int, error) {
	n, err := b.ReadCloser.Read(p)
	if err != nil {
		b.done()
	}
	return n, err
}
