package logging

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"log"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"strings"
	"sync"
	"testing"

	"dental-server/internal/secure"
)

// A made-up key without the "aa-" form, so that only Protect can catch it, and one with it.
const (
	canary = `canary+"key"/0123456789`
	token  = "aa-canary_0123456789"
)

// lockedBuffer is written to by the server's goroutines while the test reads it.
type lockedBuffer struct {
	mu   sync.Mutex
	text bytes.Buffer
}

func (b *lockedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.text.Write(p)
}

func (b *lockedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.text.String()
}

// capture sends the log to a buffer for the length of a test.
func capture(t *testing.T) *lockedBuffer {
	t.Helper()
	before, flags := slog.Default(), log.Flags()
	t.Cleanup(func() {
		slog.SetDefault(before)
		log.SetFlags(flags)
		log.SetOutput(os.Stderr)
		Protect(secure.Secret{})
	})
	out := new(lockedBuffer)
	Setup(out)
	Protect(secure.NewSecret(canary))
	return out
}

func wantClean(t *testing.T, out string) {
	t.Helper()
	if out == "" {
		t.Error("nothing was logged")
	}
	for _, form := range append(forms(canary), token) {
		if strings.Contains(out, form) {
			t.Errorf("the log contains %q:\n%s", form, out)
		}
	}
}

type secretError struct{ Header http.Header }

func (e *secretError) Error() string { return "request failed: " + e.Header.Get("Authorization") }

type valuer string

func (v valuer) LogValue() slog.Value { return slog.GroupValue(slog.String("inner", string(v))) }

type stringer struct{ text string }

func (s stringer) String() string { return s.text }

func TestKeyIsRedactedInEveryKindOfValue(t *testing.T) {
	for _, key := range []string{canary, token} {
		header := http.Header{"Authorization": {"Bearer " + key}}
		err := &secretError{Header: header}
		values := map[string]any{
			"text":          key,
			"error":         err,
			"wrapped error": fmt.Errorf("outer: %w", err),
			"joined errors": errors.Join(errors.New("first"), err),
			"url error":     &url.Error{Op: "Get", URL: "https://example.com/?key=" + url.QueryEscape(key), Err: err},
			"bytes":         []byte(key),
			"header":        header,
			"struct":        struct{ Key string }{key},
			"struct bytes":  struct{ Key []byte }{[]byte(key)},
			"pointer":       &struct{ Key string }{key},
			"map":           map[string]string{"key": key},
			"stringer":      stringer{key},
			"log valuer":    valuer(key),
			"group":         slog.GroupValue(slog.Any("deep", slog.GroupValue(slog.Any("err", err)))),
			"quoted":        fmt.Sprintf("%q", key),
		}
		if key == canary {
			values["go syntax"] = fmt.Sprintf("%#v", []byte(key))
			values["hex"] = fmt.Sprintf("%x %X", key, key)
			for before := range 4 {
				text := []byte(strings.Repeat("x", before) + key + "yz")
				values[fmt.Sprintf("base64 after %d", before)] = base64.StdEncoding.EncodeToString(text) + " " + base64.URLEncoding.EncodeToString(text)
			}
		}
		for name, value := range values {
			t.Run(name, func(t *testing.T) {
				out := capture(t)
				slog.Info("attribute", "value", value)
				slog.With("value", value).WithGroup("g").Warn("with", "value", value)
				slog.Error(fmt.Sprintf("message %v", value))
				log.Printf("standard log: %v", value)
				wantClean(t, out.String())
				if got := strings.Count(out.String(), "\n"); got < 4 {
					t.Errorf("%d lines, want 4:\n%s", got, out)
				}
			})
		}
	}
}

func TestLineFormat(t *testing.T) {
	out := capture(t)
	slog.With("a", 1).WithGroup("g").Warn("rpc failed", "b", "two words", "error", errors.New("x=1"), "empty", "")
	line := out.String()[len("2006/01/02 15:04:05 "):]
	if want := `WARN rpc failed a=1 g.b="two words" g.error="x=1" g.empty=""` + "\n"; line != want {
		t.Errorf("line = %q, want %q", line, want)
	}
	slog.Debug("hidden")
	if strings.Contains(out.String(), "hidden") {
		t.Error("debug lines are logged")
	}
}

// net/http recovers a panic of a handler and writes it, with the stack, to ErrorLog or the
// standard log package.
func TestHandlerPanicIsRedacted(t *testing.T) {
	for _, http2 := range []bool{false, true} {
		out := capture(t)
		server := httptest.NewUnstartedServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
			panic(fmt.Errorf("bad request: %w", &secretError{Header: http.Header{"Authorization": {"Bearer " + canary + " " + token}}}))
		}))
		server.EnableHTTP2 = http2
		server.StartTLS()
		if res, err := server.Client().Get(server.URL); err == nil {
			res.Body.Close()
			t.Error("the panic was answered")
		}
		server.Close()
		wantClean(t, out.String())
		if !strings.Contains(out.String(), "panic serving") {
			t.Errorf("http2 %v: the panic is not in the log:\n%s", http2, out)
		}
	}
}

func TestWorkerPanicIsRedacted(t *testing.T) {
	out := capture(t)
	done := make(chan struct{})
	go func() {
		defer close(done)
		defer LogPanic("worker")
		panic(&secretError{Header: http.Header{"Authorization": {canary + " " + token}}})
	}()
	<-done
	wantClean(t, out.String())
	if !strings.Contains(out.String(), "task=worker") || !strings.Contains(out.String(), "logging_test.go") {
		t.Errorf("no task name or stack:\n%s", out)
	}
}

// ExitOnPanic ends the process, so it runs in a copy of this test program.
func TestExitOnPanic(t *testing.T) {
	if os.Getenv("LOGGING_TEST_PANIC") == "1" {
		Setup(os.Stderr)
		Protect(secure.NewSecret(canary))
		defer ExitOnPanic("main")
		panic(canary + " " + token)
	}
	cmd := exec.CommandContext(context.Background(), os.Args[0], "-test.run=^TestExitOnPanic$")
	cmd.Env = append(os.Environ(), "LOGGING_TEST_PANIC=1")
	out, err := cmd.CombinedOutput()
	if exit, ok := errors.AsType[*exec.ExitError](err); !ok || exit.ExitCode() != 2 {
		t.Errorf("exit = %v, want code 2", err)
	}
	wantClean(t, string(out))
}

// Every key given to Protect stays out of the log, and so does a FreeModel key that is not ours.
func TestSeveralKeys(t *testing.T) {
	defer Protect(secure.Secret{})
	Protect(secure.NewSecret(canary), secure.Secret{}, secure.NewSecret("second-secret-value"))
	out := Redact(canary + " second-secret-value fm_0123456789abcdefghijklmn end")
	if strings.Contains(out, canary) || strings.Contains(out, "second-secret-value") || strings.Contains(out, "fm_") || !strings.HasSuffix(out, " end") {
		t.Errorf("redacted: %s", out)
	}
}
