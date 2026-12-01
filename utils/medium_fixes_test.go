package utils

import (
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// medium_fixes_test.go covers the MEDIUM round: expired-token re-login with
// persistence, transient-failure backoff, paging, the store hardening in
// Database.Read, deterministic account selection, and the shared fetch/open
// cores that replaced the duplicated *ByAccountID twins.

// messagesPage builds a mail.tm page payload with the given message ids and
// the hydra:totalItems the API reports across all pages.
func messagesPage(ids []string, total int) string {
	members := make([]map[string]any, 0, len(ids))
	for _, id := range ids {
		members = append(members, map[string]any{
			"id":   id,
			"from": map[string]any{"address": "sender@example.com", "name": "Sender"},
		})
	}
	body, err := json.Marshal(map[string]any{
		"hydra:member":     members,
		"hydra:totalItems": total,
	})
	if err != nil {
		panic("messagesPage: " + err.Error())
	}
	return string(body)
}

// seedStore writes an accounts file with the given contents and returns its
// path. It has to exist on disk because the manager cores re-Read before
// acting, and a missing file reads as an empty store.
func seedStore(t *testing.T, raw string) string {
	t.Helper()

	path := filepath.Join(t.TempDir(), "accounts.json")
	if err := os.WriteFile(path, []byte(raw), 0o600); err != nil {
		t.Fatalf("seeding store: %v", err)
	}
	return path
}

// oneAccountStore seeds a store holding exactly the account with the given
// JWT and returns its path.
func oneAccountStore(t *testing.T, token string) string {
	t.Helper()

	return seedStore(t, fmt.Sprintf(`{
		"acct12345678": {
			"id": "acct12345678",
			"address": "x@example.com",
			"password": "hunter2",
			"token": {"token": %q},
			"createdAt": "2026-01-01T00:00:00Z"
		}
	}`, token))
}

func managerAtStore(dataPath string, rt roundTripFunc) *MailManager {
	return &MailManager{
		db:     NewDatabase(dataPath),
		client: &http.Client{Transport: rt},
		color:  &Color{},
	}
}

// TestExpiredTokenReLoginsAndPersistsFreshToken covers the 401 fix: a stored
// JWT that mail.tm no longer accepts must trigger a login with the stored
// password, retry the call once, and persist the fresh token so the next run
// does not repeat the dance.
func TestExpiredTokenReLoginsAndPersistsFreshToken(t *testing.T) {
	dataPath := oneAccountStore(t, "expired")

	var sawAuth []string
	var refreshed bool
	rt := roundTripFunc(func(req *http.Request) (*http.Response, error) {
		switch req.URL.Path {
		case "/messages":
			auth := req.Header.Get("Authorization")
			sawAuth = append(sawAuth, auth)
			if auth == "Bearer expired" {
				return jsonResponse(http.StatusUnauthorized, `{"hydra:description":"JWT Token expired"}`), nil
			}
			return jsonResponse(http.StatusOK, messagesPage([]string{"m1"}, 1)), nil
		case "/token":
			refreshed = true
			return jsonResponse(http.StatusOK, `{"token":"fresh"}`), nil
		default:
			t.Errorf("unexpected request to %s", req.URL)
			return jsonResponse(http.StatusInternalServerError, "{}"), nil
		}
	})

	manager := managerAtStore(dataPath, rt)

	var messages []Message
	var err error
	captureStdout(t, func() {
		messages, err = manager.FetchMessagesByAccountID("acct12345678", 1)
	})

	if err != nil {
		t.Fatalf("FetchMessagesByAccountID should survive an expired token: %v", err)
	}
	if len(messages) != 1 {
		t.Fatalf("expected one message, got %d", len(messages))
	}
	if !refreshed {
		t.Error("a re-login via POST /token was expected")
	}
	if len(sawAuth) != 2 || sawAuth[0] != "Bearer expired" || sawAuth[1] != "Bearer fresh" {
		t.Errorf("expected the call to be replayed with the fresh token, saw %q", sawAuth)
	}

	persisted, err := os.ReadFile(dataPath)
	if err != nil {
		t.Fatalf("reading the store back: %v", err)
	}
	if !strings.Contains(string(persisted), "fresh") {
		t.Errorf("the fresh token must be written to disk so the next run skips the refresh, store is %q", persisted)
	}
}

// TestTransientFailureRetriesWithBackoff pins the retry policy for the
// statuses the server says "not now" about: two extra attempts, doubling
// delays, counted through an injected sleep so the test does not wait.
func TestTransientFailureRetriesWithBackoff(t *testing.T) {
	var calls int
	var slept []time.Duration

	rt := roundTripFunc(func(req *http.Request) (*http.Response, error) {
		calls++
		switch calls {
		case 1:
			return jsonResponse(http.StatusTooManyRequests, `{"message":"rate limited"}`), nil
		case 2:
			return jsonResponse(http.StatusBadGateway, `<html>gateway blip</html>`), nil
		default:
			return jsonResponse(http.StatusOK, messagesPage([]string{"m1"}, 1)), nil
		}
	})

	manager := newTestManager(rt)
	manager.sleep = func(d time.Duration) { slept = append(slept, d) }

	account := &Account{Token: TokenData{Token: "t"}}
	messages, _, err := manager.fetchMessagesAPI(account, 1)
	if err != nil {
		t.Fatalf("a 429 then 502 then 200 must succeed, got %v", err)
	}
	if len(messages) != 1 {
		t.Fatalf("expected one message, got %d", len(messages))
	}
	if calls != 3 {
		t.Errorf("expected 3 attempts, got %d", calls)
	}
	want := []time.Duration{retryBaseDelay, 2 * retryBaseDelay}
	if len(slept) != len(want) || slept[0] != want[0] || slept[1] != want[1] {
		t.Errorf("backoff schedule = %v, want %v", slept, want)
	}
}

// TestTransportErrorIsNotRetried documents the other half of the policy: a
// broken connection may follow a request the server already processed, and a
// retried POST /accounts would then double-create. Only server-decided 429/5xx
// are safe to repeat.
func TestTransportErrorIsNotRetried(t *testing.T) {
	var calls int
	rt := roundTripFunc(func(req *http.Request) (*http.Response, error) {
		calls++
		return nil, fmt.Errorf("simulated broken pipe")
	})

	manager := newTestManager(rt)
	account := &Account{Token: TokenData{Token: "t"}}
	_, _, err := manager.fetchMessagesAPI(account, 1)
	if err == nil {
		t.Fatal("expected the transport error to surface")
	}
	if calls != 1 {
		t.Errorf("transport errors must not be retried, got %d attempts", calls)
	}
}

// TestFetchMessagesAPIHonoursPageAndClamps covers the third HIGH-adjacent gap:
// /messages used to be requested without ?page, which made message 31 and
// beyond unreachable on API defaults. Pages below 1 must clamp rather than
// send a query the API would reject or reinterpret.
func TestFetchMessagesAPIHonoursPageAndClamps(t *testing.T) {
	var pages []string
	rt := roundTripFunc(func(req *http.Request) (*http.Response, error) {
		if req.URL.Path != "/messages" {
			t.Errorf("unexpected path %s", req.URL.Path)
		}
		pages = append(pages, req.URL.Query().Get("page"))
		return jsonResponse(http.StatusOK, messagesPage([]string{"m1", "m2"}, 9)), nil
	})

	manager := newTestManager(rt)
	account := &Account{Token: TokenData{Token: "t"}}

	messages, total, err := manager.fetchMessagesAPI(account, 4)
	if err != nil {
		t.Fatalf("page 4: %v", err)
	}
	if len(messages) != 2 || total != 9 {
		t.Errorf("expected the page members and the cross-page total, got %d messages, total %d", len(messages), total)
	}

	if _, _, err := manager.fetchMessagesAPI(account, 0); err != nil {
		t.Fatalf("page 0: %v", err)
	}
	if len(pages) != 2 || pages[0] != "4" || pages[1] != "1" {
		t.Errorf("requested pages = %q, want [4 1]", pages)
	}
}

// TestReadDropsJunkEntries covers the store hardening: a null value decodes
// to a nil *Account and an empty key addresses nothing, and both used to flow
// through to the first dereference — SelectAccount handing back nil made
// account.Token panic mid-command.
func TestReadDropsJunkEntries(t *testing.T) {
	dataPath := seedStore(t, `{
		"": {"id": "", "address": "ghost@example.com"},
		"nully": null,
		"goodid": {"id": "goodid", "address": "g@example.com", "password": "p", "token": {"token": "t"}}
	}`)

	db := NewDatabase(dataPath)
	if err := db.Read(); err != nil {
		t.Fatalf("Read: %v", err)
	}

	accounts := db.GetData()
	if len(accounts) != 1 {
		t.Fatalf("expected the empty key and the null entry to be dropped, %d accounts survived: %v", len(accounts), accounts)
	}
	if _, ok := accounts["goodid"]; !ok {
		t.Errorf("the valid entry must survive, got %v", accounts)
	}
	if db.GetAccount("nully") != nil {
		t.Error("GetAccount must not return the dropped null entry")
	}
}

// TestReadRejectsLegacyRecordWithoutID: the backward-compatible
// single-account shape cannot be stored without an id — the map key space has
// nothing to file it under — and importing it silently produced a zero-value
// account whose empty id failed every later API call with a confusing 404.
func TestReadRejectsLegacyRecordWithoutID(t *testing.T) {
	dataPath := seedStore(t, `{"address": "solo@example.com", "password": "hunter2"}`)

	err := NewDatabase(dataPath).Read()
	if err == nil {
		t.Fatal("a legacy record without an id must be reported, not imported")
	}
	if !strings.Contains(err.Error(), "without an id") {
		t.Errorf("unexpected error: %v", err)
	}
}

// TestReadAcceptsLegacyRecordWithID keeps the compatibility path itself alive
// after the guard above was added.
func TestReadAcceptsLegacyRecordWithID(t *testing.T) {
	dataPath := seedStore(t, `{"id": "legacy123456", "address": "solo@example.com", "password": "hunter2"}`)

	db := NewDatabase(dataPath)
	if err := db.Read(); err != nil {
		t.Fatalf("Read: %v", err)
	}
	account := db.GetAccount("legacy123456")
	if account == nil {
		t.Fatalf("the legacy account must be filed under its id, store is %v", db.GetData())
	}
}

// TestSelectAccountSingleReturnsKey: the map key is what DeleteAccount and
// friends address the store by; returning it removes the pointer-identity
// scan the old DeleteAccount carried.
func TestSelectAccountSingleReturnsKey(t *testing.T) {
	account := &Account{ID: "onlyaccount1", Address: "o@example.com"}
	accounts := map[string]*Account{"onlyaccount1": account}

	key, got, err := SelectAccount(accounts)
	if err != nil {
		t.Fatalf("a single account must auto-select: %v", err)
	}
	if key != "onlyaccount1" || got != account {
		t.Errorf("selection = %q, got %v", key, got)
	}
}

// TestSelectAccountEmptyReturnsSentinel pins the branching contract: the
// sentinel is how msg stays quiet while del/export fail.
func TestSelectAccountEmptyReturnsSentinel(t *testing.T) {
	_, _, err := SelectAccount(map[string]*Account{})
	if err == nil {
		t.Fatal("expected the empty-store error")
	}
	if !strings.Contains(err.Error(), "no accounts found") {
		t.Errorf("unexpected error: %v", err)
	}
}

// TestSelectAccountWithoutInteractiveInput: the prompt used to ignore
// fmt.Scanln's error, so piped or closed stdin yielded an empty id that then
// failed with the misleading "account with ID not found". A non-interactive
// stdin must be named as such, with the --id workaround spelled out.
func TestSelectAccountWithoutInteractiveInput(t *testing.T) {
	devNull, err := os.Open(os.DevNull)
	if err != nil {
		t.Skipf("cannot open %s: %v", os.DevNull, err)
	}
	defer devNull.Close()

	oldStdin := os.Stdin
	os.Stdin = devNull
	defer func() { os.Stdin = oldStdin }()

	accounts := map[string]*Account{
		"firstaccount":  {ID: "firstaccount", Address: "a@example.com"},
		"secondaccount": {ID: "secondaccount", Address: "b@example.com"},
	}

	var selErr error
	captureStdout(t, func() {
		_, _, selErr = SelectAccount(accounts)
	})

	if selErr == nil {
		t.Fatal("expected an error when stdin is not interactive")
	}
	if !strings.Contains(selErr.Error(), "no account selected") || !strings.Contains(selErr.Error(), "--id") {
		t.Errorf("the error must name the problem and the workaround, got: %v", selErr)
	}
}

// TestFetchMessagesAnnouncesOverflowingPage: the listing used to claim "Found
// 20 message(s)" for a 57-message inbox. The core now says which slice of
// which total is on screen and how to reach the rest.
func TestFetchMessagesAnnouncesOverflowingPage(t *testing.T) {
	rt := roundTripFunc(func(req *http.Request) (*http.Response, error) {
		return jsonResponse(http.StatusOK, messagesPage([]string{"m1", "m2"}, 5)), nil
	})
	manager := managerAtStore(oneAccountStore(t, "t"), rt)

	var messages []Message
	var err error
	output := captureStdout(t, func() {
		messages, err = manager.FetchMessagesByAccountID("acct12345678", 1)
	})

	if err != nil {
		t.Fatalf("FetchMessagesByAccountID: %v", err)
	}
	if len(messages) != 2 {
		t.Fatalf("expected the two page members, got %d", len(messages))
	}
	if !strings.Contains(output, "shows 2 of 5 messages") || !strings.Contains(output, "--page 2") {
		t.Errorf("expected a paging notice, got %q", output)
	}
}

// TestFetchMessagesDistinguishesEmptyPageFromEmptyMailbox: "No Emails" for a
// page past the end of a non-empty inbox told the user something false.
func TestFetchMessagesDistinguishesEmptyPageFromEmptyMailbox(t *testing.T) {
	rt := roundTripFunc(func(req *http.Request) (*http.Response, error) {
		if req.URL.Query().Get("page") == "2" {
			return jsonResponse(http.StatusOK, messagesPage(nil, 5)), nil
		}
		return jsonResponse(http.StatusOK, messagesPage([]string{"m1"}, 5)), nil
	})
	manager := managerAtStore(oneAccountStore(t, "t"), rt)

	var messages []Message
	var err error
	output := captureStdout(t, func() {
		messages, err = manager.FetchMessagesByAccountID("acct12345678", 2)
	})

	if err != nil {
		t.Fatalf("an empty page is not a failed fetch: %v", err)
	}
	if messages != nil {
		t.Errorf("expected no messages, got %v", messages)
	}
	if !strings.Contains(output, "No messages on page 2 (5 in total)") {
		t.Errorf("expected the page-scoped emptiness notice, got %q", output)
	}
	if strings.Contains(output, "No Emails") {
		t.Errorf("the mailbox has 5 messages; 'No Emails' is a lie, got %q", output)
	}
}

// TestOpenEmailPointsAtLaterPage: email numbers count within one page, so a
// number past the page's end most likely means a message on the next one.
// The old bare "invalid email index" hid that entirely.
func TestOpenEmailPointsAtLaterPage(t *testing.T) {
	rt := roundTripFunc(func(req *http.Request) (*http.Response, error) {
		return jsonResponse(http.StatusOK, messagesPage([]string{"m1", "m2"}, 5)), nil
	})
	manager := managerAtStore(oneAccountStore(t, "t"), rt)

	var err error
	captureStdout(t, func() {
		err = manager.OpenEmailByAccountID("acct12345678", 3, 1)
	})

	if err == nil {
		t.Fatal("opening a message that is not on the page must fail")
	}
	// Two per page here: item 3 lands on page 2.
	if !strings.Contains(err.Error(), "try --page 2") {
		t.Errorf("expected the suggestion to name page 2, got: %v", err)
	}
}

// TestOpenEmailEmptyPageSuggestsFirstPage guards the division that used to be
// computed unconditionally: a page with no messages has no page size to
// divide by, and the account may simply have fewer pages than requested.
func TestOpenEmailEmptyPageSuggestsFirstPage(t *testing.T) {
	rt := roundTripFunc(func(req *http.Request) (*http.Response, error) {
		return jsonResponse(http.StatusOK, messagesPage(nil, 5)), nil
	})
	manager := managerAtStore(oneAccountStore(t, "t"), rt)

	var err error
	captureStdout(t, func() {
		err = manager.OpenEmailByAccountID("acct12345678", 1, 9)
	})

	if err == nil {
		t.Fatal("expected an error for opening from an empty page")
	}
	if !strings.Contains(err.Error(), "empty") || !strings.Contains(err.Error(), "--page 1") {
		t.Errorf("expected the empty-page explanation pointing at page 1, got: %v", err)
	}
	if strings.Contains(err.Error(), "invalid email index") {
		t.Errorf("the old opaque message must no longer be the answer: %v", err)
	}
}

// TestDeleteAccountUsesMapKey: the store is addressed by map key, and a
// hand-edited file can hold a record whose id field disagrees with the key it
// lives under. Deleting by account.ID would then orphan the entry.
func TestDeleteAccountUsesMapKey(t *testing.T) {
	dataPath := seedStore(t, `{
		"keyA": {"id": "differentID", "address": "x@example.com", "password": "p", "token": {"token": "t"}}
	}`)

	var deletedPath string
	rt := roundTripFunc(func(req *http.Request) (*http.Response, error) {
		deletedPath = req.URL.Path
		return jsonResponse(http.StatusNoContent, ""), nil
	})
	manager := managerAtStore(dataPath, rt)

	var err error
	captureStdout(t, func() {
		err = manager.DeleteAccountByID("keyA")
	})

	if err != nil {
		t.Fatalf("DeleteAccountByID: %v", err)
	}
	if want := "/accounts/differentID"; deletedPath != want {
		t.Errorf("the API delete addresses the record id: path = %q, want %q", deletedPath, want)
	}

	if err := manager.db.Read(); err != nil {
		t.Fatalf("re-reading the store: %v", err)
	}
	if manager.db.GetAccount("keyA") != nil {
		t.Error("the store entry must be removed under its map key")
	}
}

// TestExportAccountSerializesFromMemory pins the unified export contract:
// both export paths now emit the same marshalled shape, which round-trips
// through Read (the old whole-file byte copy could carry the null entries
// Read now rejects).
func TestExportAccountSerializesFromMemory(t *testing.T) {
	manager := managerAtStore(oneAccountStore(t, "t"), func(req *http.Request) (*http.Response, error) {
		t.Errorf("export must not touch the network: %s", req.URL)
		return nil, fmt.Errorf("no network in this test")
	})

	exportDir := t.TempDir()
	var err error
	captureStdout(t, func() {
		err = manager.ExportAccount(exportDir)
	})
	if err != nil {
		t.Fatalf("ExportAccount: %v", err)
	}

	raw, err := os.ReadFile(filepath.Join(exportDir, "accounts.json"))
	if err != nil {
		t.Fatalf("reading the export: %v", err)
	}

	reimport := NewDatabase(filepath.Join(t.TempDir(), "reimport.json"))
	if err := os.WriteFile(reimport.dataPath, raw, 0o600); err != nil {
		t.Fatalf("staging the export for reimport: %v", err)
	}
	if err := reimport.Read(); err != nil {
		t.Fatalf("the export must round-trip through Read: %v", err)
	}
	if reimport.GetAccount("acct12345678") == nil {
		t.Errorf("exported account missing, got %s", raw)
	}
}

// TestExportAccountByIDSharesTheCore: the single-account export writes the
// same shape, just one entry and a distinct file name.
func TestExportAccountByIDSharesTheCore(t *testing.T) {
	manager := managerAtStore(oneAccountStore(t, "t"), func(req *http.Request) (*http.Response, error) {
		t.Errorf("export must not touch the network: %s", req.URL)
		return nil, fmt.Errorf("no network in this test")
	})

	exportDir := t.TempDir()
	var err error
	captureStdout(t, func() {
		err = manager.ExportAccountByID("acct12345678", exportDir)
	})
	if err != nil {
		t.Fatalf("ExportAccountByID: %v", err)
	}

	raw, err := os.ReadFile(filepath.Join(exportDir, "account_acct12345678.json"))
	if err != nil {
		t.Fatalf("reading the export: %v", err)
	}

	var exported map[string]*Account
	if err := json.Unmarshal(raw, &exported); err != nil {
		t.Fatalf("the single export must decode as a map, raw is %s: %v", raw, err)
	}
	if len(exported) != 1 || exported["acct12345678"] == nil {
		t.Errorf("expected exactly the requested account, got %d entries: %v", len(exported), exported)
	}
}
