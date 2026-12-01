package utils

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

// TestBrowserLaunchWindowsReservesTitleSlot guards the fixed Windows bug:
// `cmd /c start` consumes its first *quoted* argument as a window title, and
// Go quotes any argument containing spaces, so a rendered email under a
// profile path like C:\Users\ms ain\... never reached the browser. The empty
// title placeholder must stay, whatever the path looks like.
func TestBrowserLaunchWindowsReservesTitleSlot(t *testing.T) {
	path := `C:\Users\ms ain\AppData\Local\gotmail\email\email-1234.html`

	cmd, args := browserLaunch("windows", path)

	if cmd != "cmd" {
		t.Errorf("Expected cmd on windows, got %q", cmd)
	}
	want := []string{"/c", "start", "", path}
	if !reflect.DeepEqual(args, want) {
		t.Errorf("args = %q, want %q", args, want)
	}
}

func TestBrowserLaunchOtherPlatforms(t *testing.T) {
	path := "/home/ms ain/.cache/gotmail/email/email-1.html"

	if cmd, args := browserLaunch("darwin", path); cmd != "open" || !reflect.DeepEqual(args, []string{path}) {
		t.Errorf("darwin launch = %q %q", cmd, args)
	}
	if cmd, args := browserLaunch("linux", path); cmd != "xdg-open" || !reflect.DeepEqual(args, []string{path}) {
		t.Errorf("linux launch = %q %q", cmd, args)
	}
	if cmd, args := browserLaunch("plan9", path); cmd != "xdg-open" || !reflect.DeepEqual(args, []string{path}) {
		t.Errorf("default branch launch = %q %q", cmd, args)
	}
}

// captureStdout redirects os.Stdout into a pipe for the duration of f and
// returns everything f wrote. Besides keeping test output readable, it makes
// stdout definitively non-terminal, so the TTY-gated code paths take the
// non-interactive branch deterministically regardless of how go test was
// invoked.
func captureStdout(t *testing.T, f func()) string {
	t.Helper()

	old := os.Stdout
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatalf("creating pipe: %v", err)
	}
	os.Stdout = w

	var buf bytes.Buffer
	readDone := make(chan struct{})
	go func() {
		defer close(readDone)
		if _, copyErr := buf.ReadFrom(r); copyErr != nil {
			t.Errorf("reading captured stdout: %v", copyErr)
		}
	}()

	f()

	w.Close()
	os.Stdout = old
	<-readDone

	return buf.String()
}

// TestSpinnerSilentOnNonTerminalStdout covers the output-hygiene fix: with
// stdout redirected to a file or pipe the braille frames used to be written
// straight into the captured data (see .scratch/qa/ab/old-msg.out), and the
// line-erase escape did the same. Neither may appear when stdout is not a
// terminal, while ordinary lines still must.
func TestSpinnerSilentOnNonTerminalStdout(t *testing.T) {
	output := captureStdout(t, func() {
		if stdoutIsTerminal() {
			t.Fatalf("os.Stdout is a pipe; stdoutIsTerminal must report false")
		}

		spinner := NewSpinner("testing...")
		spinner.Start()
		eraseSpinnerLine()
		fmt.Print("plain line\n")
		spinner.Stop()
	})

	if strings.Contains(output, "⠋") || strings.Contains(output, "testing...") {
		t.Errorf("Spinner frames must not reach non-terminal stdout, got %q", output)
	}
	if strings.Contains(output, "\033[K") {
		t.Errorf("Line-erase escape must not reach non-terminal stdout, got %q", output)
	}
	if !strings.Contains(output, "plain line") {
		t.Errorf("Ordinary output must survive the gating, got %q", output)
	}
}

// newLocalManager builds a manager whose client refuses every request. The
// behaviour under test is decided before any API call, and the guard turns a
// regression into a clear failure instead of a live request to mail.tm from
// the test suite.
func newLocalManager(t *testing.T) *MailManager {
	t.Helper()

	return &MailManager{
		db: NewDatabase(filepath.Join(t.TempDir(), "accounts.json")),
		client: &http.Client{
			Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
				t.Errorf("unexpected network call to %s during test", req.URL)
				return nil, fmt.Errorf("test guard: no network allowed")
			}),
		},
		color: &Color{},
	}
}

// TestCreateAccountFailsAtLimit covers the exit-code contract fix: hitting the
// account cap used to print "Maximum 10 accounts allowed" and return nil, so
// main printed "Account created successfully!" on top of the refusal and the
// process exited 0. A rejected operation must be an error.
func TestCreateAccountFailsAtLimit(t *testing.T) {
	// The store has to exist on disk: CreateAccount re-reads it before
	// deciding, and a missing file reads as empty.
	dataPath := filepath.Join(t.TempDir(), "accounts.json")
	stored := make(map[string]*Account)
	for i := 0; i < maxAccounts; i++ {
		id := fmt.Sprintf("acct%012d", i)
		stored[id] = &Account{ID: id, Address: id + "@example.com", Token: TokenData{Token: "t"}}
	}
	seed, err := json.MarshalIndent(stored, "", "  ")
	if err != nil {
		t.Fatalf("seeding store: %v", err)
	}
	if err := os.WriteFile(dataPath, seed, 0o600); err != nil {
		t.Fatalf("writing seed store: %v", err)
	}

	manager := &MailManager{
		db: NewDatabase(dataPath),
		client: &http.Client{
			Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
				t.Errorf("unexpected network call to %s during test", req.URL)
				return nil, fmt.Errorf("test guard: no network allowed")
			}),
		},
		color: &Color{},
	}

	var errCreate error
	output := captureStdout(t, func() {
		errCreate = manager.CreateAccount()
	})

	if errCreate == nil {
		t.Fatal("CreateAccount at the limit must return an error, not report success")
	}
	if !strings.Contains(errCreate.Error(), "maximum 10 accounts allowed") {
		t.Errorf("unexpected error: %v", errCreate)
	}
	if strings.Contains(output, "Account created") {
		t.Errorf("the refusal path must not print a success line, got %q", output)
	}
}

// TestDeleteAccountWithoutAccountsFails: deleting from an empty store is an
// operation that cannot be performed, so it must fail loudly rather than
// exit 0 with a red note.
func TestDeleteAccountWithoutAccountsFails(t *testing.T) {
	manager := newLocalManager(t)

	var err error
	captureStdout(t, func() {
		err = manager.DeleteAccount()
	})

	if err == nil {
		t.Fatal("DeleteAccount with no accounts must return an error")
	}
	if !strings.Contains(err.Error(), "no accounts found") {
		t.Errorf("unexpected error: %v", err)
	}
}

// TestFetchMessagesWithoutAccountsIsQuiet documents the deliberate opposite
// choice: msg is a query, and "nothing here" is a successful answer.
func TestFetchMessagesWithoutAccountsIsQuiet(t *testing.T) {
	manager := newLocalManager(t)

	var messages []Message
	var err error
	output := captureStdout(t, func() {
		messages, err = manager.FetchMessages(1)
	})

	if err != nil {
		t.Fatalf("FetchMessages with no accounts must succeed quietly, got %v", err)
	}
	if messages != nil {
		t.Errorf("expected no messages, got %v", messages)
	}
	if !strings.Contains(output, "No accounts found") {
		t.Errorf("the user still needs the human-readable note, got %q", output)
	}
}
