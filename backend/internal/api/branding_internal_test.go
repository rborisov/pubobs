package api

import (
	"net/http/httptest"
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
