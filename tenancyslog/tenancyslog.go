// Package tenancyslog provides a slog.Handler wrapper that attaches a
// bounded, printable tenant attribute read from tenancy.FromContext.
//
// Keep high-cardinality tenant IDs out of metric labels and pprof labels;
// structured logs and trace span attributes are the right place for them.
package tenancyslog

import (
	"context"
	"log/slog"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/Roostly-Family/go-tenancy"
)

const (
	// DefaultAttrKey is the default log attribute name.
	DefaultAttrKey = "tenant"
	// DefaultMaxLen is the default maximum byte length of the logged tenant ID.
	DefaultMaxLen = 64
)

// Option configures a Handler.
type Option func(*config)

type config struct {
	key    string
	maxLen int
}

// WithAttrKey sets the attribute key emitted for the tenant ID.
// Default: DefaultAttrKey ("tenant").
func WithAttrKey(key string) Option {
	return func(c *config) {
		if key != "" {
			c.key = key
		}
	}
}

// WithMaxLen caps the byte length of emitted tenant IDs. Non-positive values
// keep DefaultMaxLen (64).
func WithMaxLen(n int) Option {
	return func(c *config) {
		if n > 0 {
			c.maxLen = n
		}
	}
}

// Handler wraps a slog.Handler and attaches the context's tenant ID when
// present. Values are sanitized to printable runes and truncated to MaxLen
// bytes so untrusted tenant IDs cannot flood logs or inject control codes.
type Handler struct {
	next   slog.Handler
	key    string
	maxLen int
}

// NewHandler wraps next with tenant-attribute injection. It panics when next
// is nil.
func NewHandler(next slog.Handler, opts ...Option) slog.Handler {
	if next == nil {
		panic("tenancyslog: NewHandler called with a nil slog.Handler")
	}
	cfg := config{key: DefaultAttrKey, maxLen: DefaultMaxLen}
	for _, opt := range opts {
		if opt != nil {
			opt(&cfg)
		}
	}
	return &Handler{next: next, key: cfg.key, maxLen: cfg.maxLen}
}

func (h *Handler) Enabled(ctx context.Context, level slog.Level) bool {
	return h.next.Enabled(ctx, level)
}

func (h *Handler) Handle(ctx context.Context, r slog.Record) error {
	if id, err := tenancy.FromContext(ctx); err == nil {
		r.AddAttrs(slog.String(h.key, sanitize(string(id), h.maxLen)))
	}
	return h.next.Handle(ctx, r)
}

func (h *Handler) WithAttrs(attrs []slog.Attr) slog.Handler {
	return &Handler{next: h.next.WithAttrs(attrs), key: h.key, maxLen: h.maxLen}
}

func (h *Handler) WithGroup(name string) slog.Handler {
	return &Handler{next: h.next.WithGroup(name), key: h.key, maxLen: h.maxLen}
}

// sanitize replaces control and non-printable runes with '?' and truncates s
// to at most maxLen bytes on a valid UTF-8 boundary.
func sanitize(s string, maxLen int) string {
	needsWork := len(s) > maxLen
	if !needsWork {
		for _, r := range s {
			if unicode.IsControl(r) || !unicode.IsPrint(r) || r == utf8.RuneError {
				needsWork = true
				break
			}
		}
	}
	if !needsWork {
		return s
	}
	var b strings.Builder
	limit := min(len(s), maxLen)
	b.Grow(limit)
	for _, r := range s {
		out := r
		if unicode.IsControl(r) || !unicode.IsPrint(r) || r == utf8.RuneError {
			out = '?'
		}
		n := utf8.RuneLen(out)
		if b.Len()+n > maxLen {
			break
		}
		b.WriteRune(out)
	}
	return b.String()
}
