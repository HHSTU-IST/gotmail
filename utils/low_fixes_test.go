package utils

import (
	"net/http"
	"strings"
	"testing"
)

// low_fixes_test.go covers the LOW quick-win round's injection seams: the
// GOTMAIL_API_URL base override (resolveAPIBase), the defensive apiBase
// fallback that keeps zero-value test fixtures pointed at the default, and the
// fact that a manager built with an injected base actually puts that base on
// the wire. Together with GOTMAIL_DATA these are what let the run() success
// paths move off the live mail.tm API and onto a fake.

func TestResolveAPIBaseDefaultAndOverride(t *testing.T) {
	// Unset means the hardcoded default deployment.
	t.Setenv(apiURLEnv, "")
	if got := resolveAPIBase(); got != apiBaseURL {
		t.Errorf("unset GOTMAIL_API_URL: got %q, want default %q", got, apiBaseURL)
	}

	tests := []struct {
		name string
		env  string
		want string
	}{
		{"plain override", "https://mail.example.test", "https://mail.example.test"},
		{"trailing slash trimmed", "https://mail.example.test/", "https://mail.example.test"},
		{"several trailing slashes trimmed", "https://mail.example.test///", "https://mail.example.test"},
		{"surrounding spaces ignored", "  https://mail.example.test  ", "https://mail.example.test"},
		{"empty means no preference", "", apiBaseURL},
		{"whitespace only means no preference", "   ", apiBaseURL},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Setenv(apiURLEnv, tt.env)
			if got := resolveAPIBase(); got != tt.want {
				t.Errorf("resolveAPIBase() = %q, want %q", got, tt.want)
			}
		})
	}
}

// TestZeroValueManagerKeepsDefaultBase guards the apiBase fallback: existing
// fixtures construct MailManager literals without a baseURL and must keep
// hitting the default constant rather than an empty scheme.
func TestZeroValueManagerKeepsDefaultBase(t *testing.T) {
	if got := (&MailManager{}).apiBase(); got != apiBaseURL {
		t.Errorf("zero-value apiBase() = %q, want %q", got, apiBaseURL)
	}

	m := &MailManager{baseURL: "https://mail.example.test"}
	if got := m.apiBase(); got != "https://mail.example.test" {
		t.Errorf("injected apiBase() = %q, want the injected value", got)
	}
}

// TestNewMailManagerPicksUpEnvOverride proves the seam run() relies on: a
// process-level GOTMAIL_API_URL is captured once at construction.
func TestNewMailManagerPicksUpEnvOverride(t *testing.T) {
	t.Setenv(apiURLEnv, "https://mail.example.test/")
	m := NewMailManager("nonexistent-path-for-test.json")
	if got := m.apiBase(); got != "https://mail.example.test" {
		t.Errorf("NewMailManager base = %q, want the trimmed override", got)
	}
}

// TestInjectedBaseReachesTheWire drives fetchMessagesAPI through a transport
// that only inspects the request URL, confirming m.apiBase() is prepended to
// the endpoint and the page query is carried alongside it.
func TestInjectedBaseReachesTheWire(t *testing.T) {
	var gotURL string
	rt := roundTripFunc(func(req *http.Request) (*http.Response, error) {
		gotURL = req.URL.String()
		return jsonResponse(http.StatusOK, messagesPage([]string{"m1"}, 1)), nil
	})

	m := &MailManager{
		client:  &http.Client{Transport: rt},
		color:   &Color{},
		baseURL: "https://mail.example.test",
	}
	account := &Account{
		Address:  "x@example.test",
		Password: "hunter2",
		Token:    TokenData{Token: "good-token"},
	}
	if _, _, err := m.fetchMessagesAPI(account, 2); err != nil {
		t.Fatalf("fetchMessagesAPI: %v", err)
	}

	if !strings.HasPrefix(gotURL, "https://mail.example.test/messages") {
		t.Errorf("request URL = %q, want it to start with the injected base", gotURL)
	}
	if !strings.Contains(gotURL, "page=2") {
		t.Errorf("request URL = %q, want the page query preserved", gotURL)
	}
}
