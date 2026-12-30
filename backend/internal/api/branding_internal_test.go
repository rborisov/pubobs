package api

import (
	"net/http/httptest"
	"os"
	"strings"
	"testing"
)

func TestAuthPagesBrandedAndThemed(t *testing.T) {
	denied := httptest.NewRecorder()
	serveAuthError(denied, "no")
	signedIn := httptest.NewRecorder()
	serveAuthSuccess(signedIn, "obsidian://x")
	for name, body := range map[string]string{"denied": denied.Body.String(), "signed in": signedIn.Body.String()} {
		for _, want := range []string{"Pentaflake —", "prefers-color-scheme:dark", "#12203A"} {
			if !strings.Contains(body, want) {
				t.Errorf("%s page lacks %q", name, want)
			}
		}
		if strings.Contains(body, "PubObs") {
			t.Errorf("%s page still says PubObs", name)
		}
	}
}

// Version messages are read on the repo page and in git logs.
func TestVersionMessagesUseNewName(t *testing.T) {
	for _, path := range []string{"sync.go", "../gitcache/git.go", "../gitcache/cache.go"} {
		src, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(string(src), `"pubobs: `) {
			t.Errorf("%s still writes pubobs: messages", path)
		}
	}
}
