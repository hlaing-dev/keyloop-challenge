package httpapi

import (
	"bytes"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strconv"
	"strings"
	"testing"
)

// Every route the server registers is documented in api/openapi.yaml, under
// its path and method.
func TestEveryRouteIsInTheContract(t *testing.T) {
	spec, err := os.ReadFile("../../api/openapi.yaml")
	if err != nil {
		t.Fatal(err)
	}
	paths := map[string]string{} // path -> its block in the spec
	blocks := strings.Split(string(spec), "\n  /")
	for _, b := range blocks[1:] {
		end := strings.Index(b, ":\n")
		paths["/"+b[:end]] = b
	}
	for _, rt := range testServer().routes() {
		method, path, _ := strings.Cut(rt.pattern, " ")
		block, ok := paths[path]
		if !ok {
			t.Errorf("%s is not in api/openapi.yaml", rt.pattern)
			continue
		}
		if !strings.Contains(block, "\n    "+strings.ToLower(method)+":") {
			t.Errorf("%s: api/openapi.yaml documents the path but not the method", rt.pattern)
		}
	}
}

func TestDocsPage(t *testing.T) {
	h := New(nil, nil, testServer().log, NewMetrics())
	get := func(path string) *http.Response {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest("GET", path, nil))
		return rec.Result()
	}

	page := get("/docs")
	body, _ := io.ReadAll(page.Body)
	csp := page.Header.Get("Content-Security-Policy")
	if page.StatusCode != 200 || !strings.Contains(csp, "default-src 'none'") || strings.Contains(csp, "script-src 'self' 'unsafe-inline'") {
		t.Errorf("docs: %d, CSP %q", page.StatusCode, csp)
	}
	if strings.Count(string(body), `integrity="sha384-`) != 2 || !strings.Contains(string(body), "swagger-ui-dist@5.17.14/") {
		t.Error("docs must load a pinned Swagger UI with integrity hashes")
	}
	if strings.Contains(string(body), "<script>") {
		t.Error("docs must not contain inline script (the CSP forbids it)")
	}

	spec := get("/openapi.yaml")
	served, _ := io.ReadAll(spec.Body)
	onDisk, _ := os.ReadFile("../../api/openapi.yaml")
	if spec.Header.Get("Content-Type") != "application/yaml" || !bytes.Equal(served, onDisk) {
		t.Error("/openapi.yaml must serve api/openapi.yaml exactly")
	}
}

// /docs points the first server at its own origin; the text it replaces must
// appear exactly once in the contract, or "Try it out" would call elsewhere.
func TestDocsServerRewriteMatchesTheContract(t *testing.T) {
	spec, err := os.ReadFile("../../api/openapi.yaml")
	if err != nil {
		t.Fatal(err)
	}
	if n := strings.Count(string(spec), docsServerEntry); n != 1 {
		t.Errorf("%q appears %d times in api/openapi.yaml, want exactly 1", docsServerEntry, n)
	}
	if !strings.Contains(docsInit, strconv.Quote(docsServerEntry)) || !strings.Contains(docsInit, "location.origin") {
		t.Error("the docs script must replace the server URL with location.origin")
	}
}
