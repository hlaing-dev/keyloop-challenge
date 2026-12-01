package httpapi

import (
	"os"
	"strings"
	"testing"
)

// Every error code has a section in docs/errors.md, so every "type" link in a
// problem response leads somewhere.
func TestEveryErrorCodeIsDocumented(t *testing.T) {
	doc, err := os.ReadFile("../../docs/errors.md")
	if err != nil {
		t.Fatal(err)
	}
	for code := range titles {
		if !strings.Contains(string(doc), "\n## `"+code+"`\n") {
			t.Errorf("docs/errors.md has no section for %q", code)
		}
	}
	for _, m := range domainErrors {
		if titles[m.code] == "" {
			t.Errorf("code %q has no title", m.code)
		}
	}
}
