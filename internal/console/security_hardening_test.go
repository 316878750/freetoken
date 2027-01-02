package console

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/csv"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/fstest"
)

func TestWriteCSVNeutralizesFormulas(t *testing.T) {
	rec := httptest.NewRecorder()
	writeCSV(rec, "out.csv", []string{"col"}, [][]string{
		{`=HYPERLINK("http://evil")`},
		{"+cmd|'/C calc'!A0"},
		{"@SUM(1,1)"},
		{"  =1+1"},
		{"\t=1+1"},
		{"-2+3"},
		{"-0.500000"},
		{"12.5"},
		{"alice@example.com"},
	})
	cells, err := csv.NewReader(rec.Body).ReadAll()
	if err != nil {
		t.Fatalf("parse csv: %v", err)
	}
	for i := 1; i <= 6; i++ {
		if !strings.HasPrefix(cells[i][0], "'") {
			t.Fatalf("row %d not neutralized: %q", i, cells[i][0])
		}
	}
	for i, want := range map[int]string{7: "-0.500000", 8: "12.5", 9: "alice@example.com"} {
		if cells[i][0] != want {
			t.Fatalf("row %d = %q, want unchanged %q", i, cells[i][0], want)
		}
	}
}

func TestBuildCSPScriptHashAndSecurityHeaders(t *testing.T) {
	body := "console.log('hello');"
	sum := sha256.Sum256([]byte(body))
	wantHash := "'sha256-" + base64.StdEncoding.EncodeToString(sum[:]) + "'"
	m := fstest.MapFS{
		"index.html": {Data: []byte(`<!doctype html><script>` + body + `</script><script src="https://evil.example/x.js"></script>`)},
	}
	csp := buildCSP(m)
	if !strings.Contains(csp, wantHash) {
		t.Fatalf("csp missing script hash %s: %s", wantHash, csp)
	}
	parts := strings.Split(csp, ";")
	for _, p := range parts {
		if strings.Contains(p, "script-src") && strings.Contains(p, "unsafe-inline") {
			t.Fatalf("script-src must not allow unsafe-inline: %s", p)
		}
	}

	s := &Server{csp: csp, prod: false}
	h := s.securityHeaders(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusOK) }))
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/", nil))
	if rec.Header().Get("Content-Security-Policy") != csp {
		t.Fatalf("missing csp header: %v", rec.Header())
	}
	if rec.Header().Get("Strict-Transport-Security") != "" {
		t.Fatalf("HSTS should not be sent on plain HTTP outside production")
	}
	s.prod = true
	rec2 := httptest.NewRecorder()
	h.ServeHTTP(rec2, httptest.NewRequest(http.MethodGet, "/", nil))
	if !strings.HasPrefix(rec2.Header().Get("Strict-Transport-Security"), "max-age=") {
		t.Fatalf("production must send HSTS")
	}
}
