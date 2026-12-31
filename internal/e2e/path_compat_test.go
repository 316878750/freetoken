package e2e

import (
	"net/http"
	"net/http/cookiejar"
	"testing"
	"time"
)

// TestPublicPathCompatibility pins the Base URL conventions of the public data
// plane: `/v1/...` is canonical, and the common misconfigurations — a client
// that appends its own `/v1` (`/v1/v1/...`) or a Base URL without the `/v1`
// suffix (`/models`, `/chat/completions`) — are tolerated instead of 404ing.
func TestPublicPathCompatibility(t *testing.T) {
	e := setup(t)

	userJar, _ := cookiejar.New(nil)
	user := &env{t: t, client: &http.Client{Jar: userJar, Timeout: 30 * time.Second}}
	status, body := user.do(http.MethodPost, e.console.URL+"/api/auth/register", map[string]any{
		"email": "paths@example.com", "password": "paths-long-passphrase-1",
	}, nil)
	if status != http.StatusCreated {
		t.Fatalf("register: %d %s", status, body)
	}
	status, body = user.do(http.MethodPost, e.console.URL+"/api/tokens", map[string]any{"name": "paths"}, csrfHeader)
	if status != http.StatusCreated {
		t.Fatalf("token: %d %s", status, body)
	}
	auth := map[string]string{"Authorization": "Bearer " + decodeMap(t, body)["token"].(string)}

	cases := []struct {
		name string
		path string
		want int
	}{
		{"canonical", "/v1/models", http.StatusOK},
		{"no v1 suffix", "/models", http.StatusOK},
		{"client appends v1 again", "/v1/v1/models", http.StatusOK},
		{"unknown route still 404s", "/v1/unknown", http.StatusNotFound},
		{"unknown root route still 404s", "/v1/v1/unknown", http.StatusNotFound},
	}
	for _, tc := range cases {
		status, body = user.do(http.MethodGet, e.public.URL+tc.path, nil, auth)
		if status != tc.want {
			t.Fatalf("%s: GET %s = %d, want %d: %s", tc.name, tc.path, status, tc.want, body)
		}
	}
}
