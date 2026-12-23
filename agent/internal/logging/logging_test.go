package logging

import (
	"bytes"
	"encoding/json"
	"errors"
	"log/slog"
	"strings"
	"testing"

	"github.com/ashis05/modulo/agent/internal/config"
	"github.com/ashis05/modulo/agent/internal/github"
	"github.com/ashis05/modulo/agent/internal/logsink"
)

func TestSensitiveKey(t *testing.T) {
	for k, want := range map[string]bool{
		"token": true, "Installation_Token": true, "client_secret": true, "api_key": true,
		"password": true, "Authorization": true, "job_id": false, "repo": false, "err": false,
	} {
		if SensitiveKey(k) != want {
			t.Errorf("SensitiveKey(%q) = %v", k, !want)
		}
	}
}

func TestRedactTokens(t *testing.T) {
	tests := []struct{ name, in, notWant string }{
		{"ghp", "cloning with ghp_abcdefghijklmnopqrstuvwxyz0123456789", "ghp_abcdefghijklmnopqrstuvwxyz0123456789"},
		{"ghs", "ghs_abcdefghijklmnopqrstuvwxyz0123456789 next", "ghs_abc"},
		{"gho", "gho_abcdefghijklmnopqrstuvwxyz0123456789", "gho_abc"},
		{"ghu", "ghu_abcdefghijklmnopqrstuvwxyz0123456789", "ghu_abc"},
		{"ghr", "ghr_abcdefghijklmnopqrstuvwxyz0123456789", "ghr_abc"},
		{"fine-grained", "github_pat_11ABCDEFG0abcdefghijkl_mnopqrstuvwxyz0123456789", "github_pat_11"},
		{"bearer", "Authorization: Bearer abcdefghijklmnopqrstuv.wxyz", "abcdefghijklmnopqrstuv"},
		{"url credentials", "git clone https://x-access-token:abc123SECRET@github.com/o/r", "abc123SECRET"},
		{"jwt", "jwt eyJhbGciOiJSUzI1NiJ9.eyJpc3MiOiIxMjM0NTYifQ.c2lnbmF0dXJl", "eyJhbGci"},
		{"pem", "-----BEGIN RSA PRIVATE KEY-----\nMIIEowIBAAKCAQEA\n-----END RSA PRIVATE KEY-----", "MIIEow"},
		{"cut pem", "-----BEGIN PRIVATE KEY-----\nMIIEowIBAAKCAQEA", "MIIEow"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := logsink.RedactTokens(tt.in)
			if strings.Contains(got, tt.notWant) {
				t.Fatalf("not redacted: %q", got)
			}
			if !strings.Contains(got, logsink.Replacement) {
				t.Fatalf("no marker in %q", got)
			}
		})
	}
	if got := logsink.RedactTokens("build 42 for alice/modulo finished"); got != "build 42 for alice/modulo finished" {
		t.Fatalf("clean text changed: %q", got)
	}
}

func logLine(t *testing.T, fn func(*slog.Logger)) (string, map[string]any) {
	t.Helper()
	var buf bytes.Buffer
	fn(New(&buf, slog.LevelDebug))
	var m map[string]any
	if err := json.Unmarshal(buf.Bytes(), &m); err != nil {
		t.Fatalf("not JSON: %q", buf.String())
	}
	return buf.String(), m
}

func TestHandlerRedacts(t *testing.T) {
	const tok = "ghs_abcdefghijklmnopqrstuvwxyz0123456789"
	raw, m := logLine(t, func(l *slog.Logger) {
		l.With("installation_token", "plain-value").Info("minted "+tok,
			"password", "hunter2",
			"Authorization", "x",
			"repo", "alice/modulo",
			"url", "https://u:pw123@host/x",
			"err", errors.New("failed with "+tok),
			"cfg", config.NewSecret("shh-secret"),
			"tok", github.NewToken(tok),
			slog.Group("g", "client_secret", "abc", "note", tok),
		)
	})
	for _, bad := range []string{tok, "plain-value", "hunter2", "pw123", "shh-secret"} {
		if strings.Contains(raw, bad) {
			t.Fatalf("log leaks %q: %s", bad, raw)
		}
	}
	if m["repo"] != "alice/modulo" {
		t.Fatalf("harmless attr changed: %v", m["repo"])
	}
	if m["password"] != logsink.Replacement || m["installation_token"] != logsink.Replacement {
		t.Fatalf("sensitive keys not blanked: %s", raw)
	}
}
