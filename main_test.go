package main

import (
	"bytes"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

// captureOutput captures both stdout and stderr for testing.
//
// Error messages such as "Unknown command" are written to os.Stderr, so
// redirecting only os.Stdout (as this helper used to do) meant those
// assertions could never see the text they looked for.
func captureOutput(f func()) string {
	oldStdout, oldStderr := os.Stdout, os.Stderr
	r, w, _ := os.Pipe()
	os.Stdout = w
	os.Stderr = w

	f()

	w.Close()
	os.Stdout = oldStdout
	os.Stderr = oldStderr

	var buf bytes.Buffer
	io.Copy(&buf, r)
	return buf.String()
}

func TestRunWithoutArguments(t *testing.T) {
	output := captureOutput(func() {
		run(nil)
	})

	if !strings.Contains(output, "Your Temporary Email Accounts Manager") {
		t.Error("Expected help message when no arguments provided")
	}
}

func TestRunWithHelpCommand(t *testing.T) {
	output := captureOutput(func() {
		run([]string{"help"})
	})

	if !strings.Contains(output, "Your Temporary Email Accounts Manager") {
		t.Error("Expected help message when 'help' command provided")
	}
}

func TestRunWithInvalidCommand(t *testing.T) {
	var code int
	output := captureOutput(func() {
		code = run([]string{"invalidcommand"})
	})

	if !strings.Contains(output, "Unknown command") {
		t.Error("Expected 'Unknown command' message when invalid command provided")
	}

	if !strings.Contains(output, "Your Temporary Email Accounts Manager") {
		t.Error("Expected help message when invalid command provided")
	}

	if code != 2 {
		t.Errorf("Expected exit code 2 for an invalid command, got %d", code)
	}
}

func TestSplitArgs(t *testing.T) {
	tests := []struct {
		name       string
		args       []string
		positional []string
		accountID  string
		// wantPage "" means the default, page 1.
		wantPage string
		wantErr  bool
	}{
		{
			name:      "no arguments",
			args:      nil,
			accountID: "",
		},
		{
			name:       "positional only",
			args:       []string{"3"},
			positional: []string{"3"},
		},
		{
			name:       "flag before positional",
			args:       []string{"--id", "abcdefghij", "3"},
			positional: []string{"3"},
			accountID:  "abcdefghij",
		},
		{
			name:       "flag after positional",
			args:       []string{"3", "--id", "abcdefghij"},
			positional: []string{"3"},
			accountID:  "abcdefghij",
		},
		{
			name:       "equals form after positional",
			args:       []string{"./out", "--id=abcdefghij"},
			positional: []string{"./out"},
			accountID:  "abcdefghij",
		},
		{
			name:       "short flag after positional",
			args:       []string{"./out", "-id", "abcdefghij"},
			positional: []string{"./out"},
			accountID:  "abcdefghij",
		},
		{
			name:       "several positionals keep their order",
			args:       []string{"3", "extra", "--id", "abcdefghij"},
			positional: []string{"3", "extra"},
			accountID:  "abcdefghij",
		},
		{
			name:       "page flag before positional",
			args:       []string{"--page", "3", "2"},
			positional: []string{"2"},
			wantPage:   "3",
		},
		{
			name:       "page flag after positional",
			args:       []string{"2", "--page", "3"},
			positional: []string{"2"},
			wantPage:   "3",
		},
		{
			name:       "page equals form",
			args:       []string{"2", "--page=4"},
			positional: []string{"2"},
			wantPage:   "4",
		},
		{
			name:       "short page forms",
			args:       []string{"2", "-page", "5"},
			positional: []string{"2"},
			wantPage:   "5",
		},
		{
			name:       "short page equals form",
			args:       []string{"2", "-page=6"},
			positional: []string{"2"},
			wantPage:   "6",
		},
		{
			name:       "id and page combine",
			args:       []string{"2", "--id", "abcdefghij", "--page", "7"},
			positional: []string{"2"},
			accountID:  "abcdefghij",
			wantPage:   "7",
		},
		{
			name:    "duplicate id is refused, not last-wins",
			args:    []string{"2", "--id", "abcdefghij", "--id", "zyxwvutsrq"},
			wantErr: true,
		},
		{
			name:    "duplicate id across forms",
			args:    []string{"--id=abcdefghij", "-id", "zyxwvutsrq"},
			wantErr: true,
		},
		{
			name:    "duplicate page",
			args:    []string{"2", "--page", "3", "--page", "4"},
			wantErr: true,
		},
		{
			name:    "duplicate page across forms",
			args:    []string{"2", "-page=3", "--page=4"},
			wantErr: true,
		},
		{
			name:    "missing flag value",
			args:    []string{"3", "--id"},
			wantErr: true,
		},
		{
			name:    "unknown flag",
			args:    []string{"3", "--bogus"},
			wantErr: true,
		},
		{
			name:    "empty equals value",
			args:    []string{"--id="},
			wantErr: true,
		},
		{
			name:    "empty separate value",
			args:    []string{"--id", ""},
			wantErr: true,
		},
		{
			name:    "empty short equals value",
			args:    []string{"-id="},
			wantErr: true,
		},
		{
			name:    "page missing value",
			args:    []string{"3", "--page"},
			wantErr: true,
		},
		{
			name:    "page zero",
			args:    []string{"3", "--page", "0"},
			wantErr: true,
		},
		{
			name:    "page negative",
			args:    []string{"3", "--page=-1"},
			wantErr: true,
		},
		{
			name:    "page not a number",
			args:    []string{"3", "--page", "two"},
			wantErr: true,
		},
		{
			name:       "double dash stops flag parsing",
			args:       []string{"--", "3"},
			positional: []string{"3"},
		},
		{
			name:       "double dash keeps later flags positional",
			args:       []string{"--", "--id"},
			positional: []string{"--id"},
		},
		{
			name:       "double dash keeps later pages positional",
			args:       []string{"--", "--page", "3"},
			positional: []string{"--page", "3"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			positional, accountID, page, err := splitArgs(tt.args)

			if tt.wantErr {
				if err == nil {
					t.Fatalf("expected an error for args %v, got none", tt.args)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if accountID != tt.accountID {
				t.Errorf("accountID = %q, want %q", accountID, tt.accountID)
			}
			wantPage := 1
			if tt.wantPage != "" {
				if wantPage, err = strconv.Atoi(tt.wantPage); err != nil {
					t.Fatalf("bad test case: %v", err)
				}
			}
			if page != wantPage {
				t.Errorf("page = %d, want %d", page, wantPage)
			}
			if len(positional) != len(tt.positional) {
				t.Fatalf("positional = %v, want %v", positional, tt.positional)
			}
			for i := range positional {
				if positional[i] != tt.positional[i] {
					t.Errorf("positional[%d] = %q, want %q", i, positional[i], tt.positional[i])
				}
			}
		})
	}
}

func TestRunWithMalformedAccountID(t *testing.T) {
	// "zz" is rejected by validateAccountID before any file or network access,
	// so every case stays a pure in-process check.
	cases := map[string][]string{
		"del":    {"del", "--id", "zz"},
		"open":   {"open", "1", "--id", "zz"},
		"export": {"export", "some-folder", "--id", "zz"},
		"show":   {"show", "--id", "zz"},
		"msg":    {"msg", "--id", "zz"},
	}

	for name, args := range cases {
		t.Run(name, func(t *testing.T) {
			var code int
			output := captureOutput(func() {
				code = run(args)
			})

			if !strings.Contains(output, "Invalid account ID") {
				t.Errorf("Expected 'Invalid account ID' message, got %q", output)
			}

			if code != 2 {
				t.Errorf("Expected exit code 2 for a malformed account ID, got %d", code)
			}
		})
	}
}

func TestRunHelpResolvesTopicFromPositional(t *testing.T) {
	// The help topic must be read from the parsed positional arguments rather
	// than the raw argv, otherwise "help -- open" resolves the topic to "--".
	for _, args := range [][]string{{"help", "open"}, {"help", "--", "open"}} {
		t.Run(strings.Join(args, " "), func(t *testing.T) {
			var code int
			output := captureOutput(func() {
				code = run(args)
			})

			if code != 0 {
				t.Errorf("Expected exit code 0, got %d", code)
			}

			if strings.Contains(output, "Unknown command") {
				t.Errorf("Expected the open topic, got %q", output)
			}
		})
	}
}

func TestRunExportRejectsMissingParentDirectory(t *testing.T) {
	// An unusable export path is a usage error, so it has to report 2 like the
	// empty-folder case and the account ID check, not 1, which is for failures
	// that come from attempting the work. The check runs before the accounts
	// file is touched, which keeps this a pure in-process test.
	missing := filepath.Join(t.TempDir(), "absent", "out")

	var code int
	output := captureOutput(func() {
		code = run([]string{"export", missing})
	})

	if !strings.Contains(output, "Invalid export path") {
		t.Errorf("Expected 'Invalid export path' message, got %q", output)
	}
	if code != 2 {
		t.Errorf("Expected exit code 2 for an unusable export path, got %d", code)
	}
}

func TestRunExportByIDRejectsMissingParentDirectory(t *testing.T) {
	// The --id branch used to skip validateExportPath entirely and fail later
	// inside the export, as a runtime error with exit 1, for a path the no-id
	// branch would have rejected up front. Both branches now share one rule.
	missing := filepath.Join(t.TempDir(), "absent", "out")

	var code int
	output := captureOutput(func() {
		code = run([]string{"export", missing, "--id", "abcdefghij"})
	})

	if !strings.Contains(output, "Invalid export path") {
		t.Errorf("Expected 'Invalid export path' message, got %q", output)
	}
	if code != 2 {
		t.Errorf("Expected exit code 2 for an unusable export path with --id, got %d", code)
	}
}

func TestRunExportRejectsMissingParentRelativePath(t *testing.T) {
	// The parent rule used to fire only for absolute paths, so a mistyped
	// ./out/deep/dir slipped through and MkdirAll silently created the whole
	// typo tree. Relative paths now answer the same question.
	var code int
	output := captureOutput(func() {
		code = run([]string{"export", "definitely-missing-parent-subdir/out"})
	})

	if !strings.Contains(output, "Invalid export path") {
		t.Errorf("Expected 'Invalid export path' message for a relative path, got %q", output)
	}
	if code != 2 {
		t.Errorf("Expected exit code 2 for an unusable relative export path, got %d", code)
	}
}

func TestRunOpenRejectsTrailingJunkNumber(t *testing.T) {
	// fmt.Sscanf("%d") parsed 3 out of "3abc" and discarded the rest; the CLI
	// now rejects anything that is not a whole integer, like --page already
	// did. The parse happens before any file or network access.
	var code int
	output := captureOutput(func() {
		code = run([]string{"open", "3abc"})
	})

	if !strings.Contains(output, "not an integer") {
		t.Errorf("Expected 'not an integer' message, got %q", output)
	}
	if code != 2 {
		t.Errorf("Expected exit code 2 for a junk email number, got %d", code)
	}
}

func TestResolveDataPath(t *testing.T) {
	homeDir, err := os.UserHomeDir()
	if err != nil {
		t.Skipf("no home directory on this platform: %v", err)
	}
	wantDefault := filepath.Join(homeDir, ".gotmail.json")

	tests := []struct {
		name   string
		env    string
		setEnv bool
		want   string
	}{
		{name: "override wins", env: `D:\elsewhere\store.json`, setEnv: true, want: `D:\elsewhere\store.json`},
		{name: "empty means no preference", env: "", setEnv: true, want: wantDefault},
		{name: "unset falls back to home", setEnv: false, want: wantDefault},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if tt.setEnv {
				t.Setenv("GOTMAIL_DATA", tt.env)
			}
			got, err := resolveDataPath()
			if err != nil {
				t.Fatalf("resolveDataPath: %v", err)
			}
			if got != tt.want {
				t.Errorf("resolveDataPath() = %q, want %q", got, tt.want)
			}
		})
	}
}

// fakeMailTM serves the handful of mail.tm endpoints the CLI touches, so the
// success paths of run() can finally be tested end to end. Before
// GOTMAIL_DATA and GOTMAIL_API_URL existed there was no seam: the data path
// was pinned to the real home and every request went to the live API.
func fakeMailTM(t *testing.T) *httptest.Server {
	t.Helper()

	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		wrote := false
		switch {
		case r.URL.Path == "/domains":
			if r.URL.Query().Get("page") != "1" {
				t.Errorf("expected ?page=1, got %q", r.URL.RawQuery)
			}
			writeJSON(w, 200, `{"hydra:member":[{"id":"dom1","domain":"example.test"}],"hydra:totalItems":1}`)
			wrote = true
		case r.URL.Path == "/accounts" && r.Method == http.MethodPost:
			writeJSON(w, 201, `{"id":"abcd1234abcd1234abcd"}`)
			wrote = true
		case r.URL.Path == "/token" && r.Method == http.MethodPost:
			writeJSON(w, 200, `{"token":"fresh-token"}`)
			wrote = true
		case r.URL.Path == "/messages":
			if r.Header.Get("Authorization") != "Bearer fresh-token" {
				t.Errorf("expected the stored token on the wire, got %q", r.Header.Get("Authorization"))
			}
			writeJSON(w, 200, `{"hydra:member":[{"id":"m1","from":{"address":"who@example.org"}}],"hydra:totalItems":40}`)
			wrote = true
		}
		if !wrote {
			t.Errorf("unexpected request %s %s", r.Method, r.URL)
			writeJSON(w, 404, `{"detail":"nope"}`)
		}
	}))
}

func writeJSON(w http.ResponseWriter, status int, body string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_, _ = w.Write([]byte(body))
}

// TestRunNewSuccess drives the whole `new` path — domain fetch, account
// creation, token exchange, store write — through the real HTTP client.
func TestRunNewSuccess(t *testing.T) {
	server := fakeMailTM(t)
	defer server.Close()

	storePath := filepath.Join(t.TempDir(), "store.json")
	t.Setenv("GOTMAIL_DATA", storePath)
	t.Setenv("GOTMAIL_API_URL", server.URL)

	var code int
	output := captureOutput(func() {
		code = run([]string{"new"})
	})

	if code != 0 {
		t.Fatalf("gotmail new must exit 0 on success, got %d, output %q", code, output)
	}
	if !strings.Contains(output, "Account created successfully!") {
		t.Errorf("expected the success line, got %q", output)
	}

	stored, err := os.ReadFile(storePath)
	if err != nil {
		t.Fatalf("the store must exist after new: %v", err)
	}
	for _, want := range []string{"abcd1234abcd1234abcd", "@example.test", "fresh-token"} {
		if !strings.Contains(string(stored), want) {
			t.Errorf("store missing %q, content: %s", want, stored)
		}
	}
}

// TestRunMsgSuccess drives `msg --id ... --page 3` end to end, pinning that
// the parsed page reaches the wire and the page-scoped listing prints.
func TestRunMsgSuccess(t *testing.T) {
	server := fakeMailTM(t)
	defer server.Close()

	storePath := filepath.Join(t.TempDir(), "store.json")
	seed := `{"abcd1234abcd1234abcd": {"id":"abcd1234abcd1234abcd","address":"me@example.test","password":"p","token":{"token":"fresh-token"},"createdAt":"2026-01-01T00:00:00Z"}}`
	if err := os.WriteFile(storePath, []byte(seed), 0o600); err != nil {
		t.Fatalf("seeding store: %v", err)
	}
	t.Setenv("GOTMAIL_DATA", storePath)
	t.Setenv("GOTMAIL_API_URL", server.URL)

	var code int
	output := captureOutput(func() {
		code = run([]string{"msg", "--id", "abcd1234abcd1234abcd", "--page", "3"})
	})

	if code != 0 {
		t.Fatalf("gotmail msg must exit 0 on success, got %d, output %q", code, output)
	}
	if !strings.Contains(output, "message(s) on page 3") {
		t.Errorf("expected the page-scoped listing, got %q", output)
	}
	if !strings.Contains(output, "shows 1 of 40") {
		t.Errorf("expected the overflow notice, got %q", output)
	}
}
