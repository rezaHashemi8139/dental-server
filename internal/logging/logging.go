// Package logging sets up the server's log. No secret may reach it: every line, whoever
// writes it, goes through Redact twice, once per value and once as a finished line.
package logging

import (
	"bytes"
	"context"
	"io"
	"log/slog"
	"os"
	"runtime/debug"
	"strconv"
	"strings"
	"sync"
	"unicode"
)

// Setup makes w the destination of slog and of the standard log package. Called first thing
// in main; Protect follows as soon as the key is known.
func Setup(w io.Writer) {
	slog.SetDefault(slog.New(newHandler(w)))
}

// handler writes "2006/01/02 15:04:05 LEVEL message key=value ...". It turns every value
// into text itself, so that nothing is printed that Redact has not seen as text.
type handler struct {
	mu  *sync.Mutex
	out io.Writer
	// The attributes added with With, already redacted text.
	attrs string
	// The open groups, as "group.".
	prefix string
}

func newHandler(w io.Writer) *handler {
	return &handler{mu: new(sync.Mutex), out: w}
}

func (h *handler) Enabled(_ context.Context, level slog.Level) bool { return level >= slog.LevelInfo }

func (h *handler) Handle(_ context.Context, r slog.Record) error {
	var line bytes.Buffer
	line.WriteString(r.Time.Format("2006/01/02 15:04:05 "))
	line.WriteString(r.Level.String())
	line.WriteByte(' ')
	line.WriteString(Redact(r.Message))
	line.WriteString(h.attrs)
	r.Attrs(func(a slog.Attr) bool {
		appendAttr(&line, h.prefix, a)
		return true
	})
	text := Redact(line.String()) + "\n"

	h.mu.Lock()
	defer h.mu.Unlock()
	_, err := io.WriteString(h.out, text)
	return err
}

func (h *handler) WithAttrs(attrs []slog.Attr) slog.Handler {
	var text bytes.Buffer
	for _, a := range attrs {
		appendAttr(&text, h.prefix, a)
	}
	next := *h
	next.attrs += text.String()
	return &next
}

func (h *handler) WithGroup(name string) slog.Handler {
	if name == "" {
		return h
	}
	next := *h
	next.prefix += name + "."
	return &next
}

func appendAttr(line *bytes.Buffer, prefix string, a slog.Attr) {
	value := a.Value.Resolve()
	if value.Kind() == slog.KindGroup {
		if a.Key != "" {
			prefix += a.Key + "."
		}
		for _, member := range value.Group() {
			appendAttr(line, prefix, member)
		}
		return
	}
	if a.Key == "" && value.Any() == nil {
		return
	}
	text := value.String()
	if raw, ok := value.Any().([]byte); ok {
		text = string(raw)
	}
	text = Redact(text)
	if text == "" || strings.ContainsFunc(text, func(r rune) bool {
		return r == '"' || r == '=' || unicode.IsSpace(r) || !unicode.IsPrint(r)
	}) {
		text = strconv.Quote(text)
	}
	line.WriteString(" " + prefix + a.Key + "=" + text)
}

// LogPanic, deferred at the top of a background task, ends the task with a log line instead
// of the whole server: a panic that nobody recovers is printed by the Go runtime, past Redact.
func LogPanic(task string) {
	if reason := recover(); reason != nil {
		logPanic(task, reason)
	}
}

// ExitOnPanic is LogPanic for what the server cannot do without (main, the listener): after
// the log line the process ends, as after any panic.
func ExitOnPanic(task string) {
	if reason := recover(); reason != nil {
		logPanic(task, reason)
		os.Exit(2)
	}
}

func logPanic(task string, reason any) {
	slog.Error("panic", "task", task, "panic", reason, "stack", string(debug.Stack()))
}
