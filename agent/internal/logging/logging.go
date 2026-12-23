// Package logging builds the agent's slog logger: JSON to stdout, with a
// handler wrapper that redacts secrets before anything is written.
package logging

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"strings"

	"github.com/ashis05/modulo/agent/internal/logsink"
)

var sensitiveKeys = []string{"token", "secret", "key", "password", "authorization"}

// SensitiveKey reports whether an attribute key looks like it holds a secret.
func SensitiveKey(k string) bool {
	k = strings.ToLower(k)
	for _, s := range sensitiveKeys {
		if strings.Contains(k, s) {
			return true
		}
	}
	return false
}

// New returns a JSON logger at the given level that writes to w.
func New(w io.Writer, level slog.Level) *slog.Logger {
	return slog.New(NewRedacting(slog.NewJSONHandler(w, &slog.HandlerOptions{Level: level})))
}

// Redacting wraps a slog.Handler. It blanks attributes whose key looks
// sensitive and scrubs token patterns out of the message and string values.
type Redacting struct{ inner slog.Handler }

// NewRedacting wraps h.
func NewRedacting(h slog.Handler) *Redacting { return &Redacting{inner: h} }

func (r *Redacting) Enabled(ctx context.Context, l slog.Level) bool { return r.inner.Enabled(ctx, l) }

func (r *Redacting) Handle(ctx context.Context, rec slog.Record) error {
	out := slog.NewRecord(rec.Time, rec.Level, logsink.RedactTokens(rec.Message), rec.PC)
	rec.Attrs(func(a slog.Attr) bool {
		out.AddAttrs(redactAttr(a))
		return true
	})
	return r.inner.Handle(ctx, out)
}

func (r *Redacting) WithAttrs(attrs []slog.Attr) slog.Handler {
	red := make([]slog.Attr, len(attrs))
	for i, a := range attrs {
		red[i] = redactAttr(a)
	}
	return &Redacting{inner: r.inner.WithAttrs(red)}
}

func (r *Redacting) WithGroup(name string) slog.Handler {
	return &Redacting{inner: r.inner.WithGroup(name)}
}

func redactAttr(a slog.Attr) slog.Attr {
	if SensitiveKey(a.Key) {
		return slog.String(a.Key, logsink.Replacement)
	}
	v := a.Value.Resolve()
	switch v.Kind() {
	case slog.KindString:
		return slog.String(a.Key, logsink.RedactTokens(v.String()))
	case slog.KindGroup:
		g := v.Group()
		out := make([]any, len(g))
		for i, ga := range g {
			out[i] = redactAttr(ga)
		}
		return slog.Group(a.Key, out...)
	case slog.KindAny:
		switch x := v.Any().(type) {
		case error:
			return slog.String(a.Key, logsink.RedactTokens(x.Error()))
		case fmt.Stringer:
			return slog.String(a.Key, logsink.RedactTokens(x.String()))
		}
		return slog.String(a.Key, logsink.RedactTokens(fmt.Sprint(v.Any())))
	}
	return slog.Attr{Key: a.Key, Value: v}
}
