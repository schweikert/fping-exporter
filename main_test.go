package main

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestValidateHost(t *testing.T) {
	tests := []struct {
		name    string
		input   string
		wantErr bool
	}{
		{name: "ipv4", input: "127.0.0.1"},
		{name: "ipv6 loopback", input: "::1"},
		{name: "ipv6 full", input: "2001:db8::1"},
		{name: "hostname", input: "fping.org"},
		{name: "max length 253", input: strings.Repeat("a", 253)},
		{name: "empty", input: "", wantErr: true},
		{name: "too long 254", input: strings.Repeat("a", 254), wantErr: true},
		{name: "leading dash short flag", input: "-v", wantErr: true},
		{name: "leading dash long flag", input: "--help", wantErr: true},
		{name: "flag injection file read", input: "-f/etc/passwd", wantErr: true},
		{name: "space in host", input: "127.0.0.1 -v", wantErr: true},
		{name: "tab in host", input: "host\tname", wantErr: true},
		{name: "newline in host", input: "host\nname", wantErr: true},
		{name: "control char", input: "host\x00name", wantErr: true},
		{name: "bracketed ipv6", input: "[::1]", wantErr: true},
		{name: "invalid utf8", input: "\xff\xfe", wantErr: true},
		{name: "non-ascii host", input: "caf\u00e9.example", wantErr: true},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			err := validateHost(tc.input)
			if tc.wantErr {
				if err == nil {
					t.Fatalf("validateHost(%q) = nil, want error", tc.input)
				}
				return
			}
			if err != nil {
				t.Fatalf("validateHost(%q) unexpected error: %v", tc.input, err)
			}
		})
	}
}

func TestHTTPHandlers(t *testing.T) {
	mux := newServeMux()

	t.Run("landing page", func(t *testing.T) {
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/", nil))
		if rec.Code != http.StatusOK {
			t.Fatalf("GET / status = %d, want 200", rec.Code)
		}
		body := rec.Body.String()
		if !strings.Contains(body, `href="metrics"`) || !strings.Contains(body, `href="probe?target=127.0.0.1"`) {
			t.Errorf("landing page missing relative links: %s", body)
		}
	})

	t.Run("unknown path returns 404", func(t *testing.T) {
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/nonexistent", nil))
		if rec.Code != http.StatusNotFound {
			t.Fatalf("GET /nonexistent status = %d, want 404", rec.Code)
		}
	})

	t.Run("metrics endpoint", func(t *testing.T) {
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/metrics", nil))
		if rec.Code != http.StatusOK {
			t.Fatalf("GET /metrics status = %d, want 200", rec.Code)
		}
	})

	t.Run("method not allowed", func(t *testing.T) {
		for _, target := range []string{"/probe?target=127.0.0.1", "/metrics"} {
			rec := httptest.NewRecorder()
			mux.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, target, nil))
			if rec.Code != http.StatusMethodNotAllowed {
				t.Fatalf("POST %s status = %d, want 405", target, rec.Code)
			}
		}
	})

	for _, path := range []string{
		"/probe",
		"/probe?target=",
		"/probe?target=-v",
		"/probe?target=-f/etc/passwd",
		"/probe?target=127.0.0.1%20-v",
		"/probe?target=[::1]",
		"/probe?target=127.0.0.1&target=8.8.8.8",
		"/probe?target=127.0.0.1&bad=%ZZ",
	} {
		t.Run("invalid probe "+path, func(t *testing.T) {
			rec := httptest.NewRecorder()
			mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
			if rec.Code != http.StatusBadRequest {
				t.Fatalf("GET %s status = %d, want 400", path, rec.Code)
			}
		})
	}
}
