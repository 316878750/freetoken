package web

import (
	"io/fs"
	"strings"
	"testing"
)

func TestDistServesConsole(t *testing.T) {
	dist := Dist()
	if dist == nil {
		t.Fatal("Dist() returned nil; web/dist/index.html must be present in the build")
	}
	raw, err := fs.ReadFile(dist, "index.html")
	if err != nil {
		t.Fatalf("read index.html: %v", err)
	}
	html := string(raw)
	for _, marker := range []string{"freetoken console", "/api/summary", "/api/credentials", "/api/tokens", "X-Requested-With"} {
		if !strings.Contains(html, marker) {
			t.Fatalf("console page is missing marker %q", marker)
		}
	}
}
