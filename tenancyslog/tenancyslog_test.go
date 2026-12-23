package tenancyslog_test

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"strings"
	"testing"

	"github.com/Roostly-Family/go-tenancy"
	"github.com/Roostly-Family/go-tenancy/tenancyslog"
)

func TestHandlerEmitsTenantOnlyWhenPresent(t *testing.T) {
	var buf bytes.Buffer
	log := slog.New(tenancyslog.NewHandler(slog.NewJSONHandler(&buf, nil)))

	log.InfoContext(context.Background(), "no tenant")
	var row map[string]any
	if err := json.Unmarshal(buf.Bytes(), &row); err != nil {
		t.Fatal(err)
	}
	if _, ok := row["tenant"]; ok {
		t.Fatalf("expected no tenant attribute without tenant in context, got %v", row)
	}

	buf.Reset()
	log.InfoContext(tenancy.WithTenant(context.Background(), "acme"), "with tenant")
	row = nil
	if err := json.Unmarshal(buf.Bytes(), &row); err != nil {
		t.Fatal(err)
	}
	if row["tenant"] != "acme" {
		t.Fatalf("tenant = %v, want acme", row["tenant"])
	}
}

func TestHandlerTruncatesAndSanitizes(t *testing.T) {
	var buf bytes.Buffer
	log := slog.New(tenancyslog.NewHandler(slog.NewJSONHandler(&buf, nil), tenancyslog.WithAttrKey("org"), tenancyslog.WithMaxLen(16)))

	huge := tenancy.TenantID("ab\ncd\x00" + strings.Repeat("x", 10_000))
	log.InfoContext(tenancy.WithTenant(context.Background(), huge), "msg")
	var row map[string]any
	if err := json.Unmarshal(buf.Bytes(), &row); err != nil {
		t.Fatal(err)
	}
	got, _ := row["org"].(string)
	if len(got) != 16 {
		t.Fatalf("len(org) = %d (%q), want 16", len(got), got)
	}
	if !strings.HasPrefix(got, "ab?cd?") {
		t.Fatalf("org = %q, want control chars replaced with '?'", got)
	}
}

func BenchmarkSlogHandler(b *testing.B) {
	log := slog.New(tenancyslog.NewHandler(slog.DiscardHandler))
	ctx := tenancy.WithTenant(context.Background(), "acme")
	for b.Loop() {
		log.InfoContext(ctx, "request handled")
	}
}
