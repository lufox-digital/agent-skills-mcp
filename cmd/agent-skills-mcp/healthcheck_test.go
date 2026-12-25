package main

import (
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestCheckHealth(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name    string
		status  int
		wantErr bool
	}{
		{name: "healthy", status: http.StatusOK},
		{name: "unhealthy", status: http.StatusServiceUnavailable, wantErr: true},
		{name: "other service on the port", status: http.StatusNotFound, wantErr: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != "/healthz" {
					t.Errorf("path = %q, want /healthz", r.URL.Path)
				}

				w.WriteHeader(tt.status)
			}))
			defer srv.Close()

			err := checkHealth(t.Context(), srv.Listener.Addr().String())
			if (err != nil) != tt.wantErr {
				t.Fatalf("checkHealth() error = %v, want error: %v", err, tt.wantErr)
			}
		})
	}
}

func TestCheckHealthReportsStoppedServer(t *testing.T) {
	t.Parallel()

	srv := httptest.NewServer(http.NotFoundHandler())
	addr := srv.Listener.Addr().String()
	srv.Close()

	if err := checkHealth(t.Context(), addr); err == nil {
		t.Fatal("checkHealth() = nil for a stopped server")
	}
}

func TestHealthURL(t *testing.T) {
	t.Parallel()

	tests := map[string]string{
		":8080":          "http://127.0.0.1:8080/healthz",
		"0.0.0.0:9000":   "http://127.0.0.1:9000/healthz",
		"[::]:8080":      "http://127.0.0.1:8080/healthz",
		"127.0.0.2:8080": "http://127.0.0.2:8080/healthz",
		"[::1]:8080":     "http://[::1]:8080/healthz",
		":http":          "http://127.0.0.1:80/healthz",
		"8080":           "",
		":no-such-port":  "",
	}

	for addr, want := range tests {
		got, err := healthURL(t.Context(), addr)
		if got != want || (err != nil) != (want == "") {
			t.Errorf("healthURL(%q) = %q, %v; want %q", addr, got, err, want)
		}
	}
}
