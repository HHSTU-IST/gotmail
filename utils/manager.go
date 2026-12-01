package utils

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"time"
)

// apiBaseURL names the default mail.tm deployment. GOTMAIL_API_URL overrides
// it per process (see resolveAPIBase), which serves the two cases hardcoding
// seven URL copies once could not: self-hosted deployments, and integration
// tests that must point the real client at an httptest server instead of the
// live API.
const apiBaseURL = "https://api.mail.tm"

// apiURLEnv names the API-base override variable.
const apiURLEnv = "GOTMAIL_API_URL"

// resolveAPIBase reads the override env var once per manager. A trailing
// slash is trimmed so URL joins never produce a //path segment the API would
// 404 on. Like GOTMAIL_DATA, an explicitly empty value counts as "no
// preference".
func resolveAPIBase() string {
	if u := strings.TrimSpace(os.Getenv(apiURLEnv)); u != "" {
		return strings.TrimRight(u, "/")
	}
	return apiBaseURL
}

const (
	// maxHTTPRetries is the number of *extra* attempts after the first when
	// the API answers 429 or 5xx. Those statuses are the server saying "not
	// now" about a request it did not process, so repeating one cannot
	// duplicate its effect. Transport errors are deliberately not retried:
	// the request may have landed before the connection broke, and a retried
	// POST /accounts could then double-create.
	maxHTTPRetries = 2
	retryBaseDelay = 250 * time.Millisecond
)

// MailManager mail manager
type MailManager struct {
	db     *Database
	client *http.Client
	color  *Color

	// baseURL is the API deployment this manager talks to; empty means the
	// default, enforced by apiBase.
	baseURL string

	// sleep backs off between transient retries. It is a field so tests can
	// watch the schedule without waiting through it; nil means time.Sleep.
	sleep func(time.Duration)
}

// NewMailManager creates new mail manager
func NewMailManager(dataPath string) *MailManager {
	return &MailManager{
		db: NewDatabase(dataPath),
		client: &http.Client{
			Timeout: 30 * time.Second,
		},
		color:   &Color{},
		baseURL: resolveAPIBase(),
	}
}

// apiBase resolves the base URL defensively: test fixtures build MailManager
// literals with a zero baseURL and must keep hitting the default constant.
func (m *MailManager) apiBase() string {
	if m.baseURL != "" {
		return m.baseURL
	}
	return apiBaseURL
}

func (m *MailManager) pause(d time.Duration) {
	if m.sleep != nil {
		m.sleep(d)
		return
	}
	time.Sleep(d)
}

func isTransientStatus(status int) bool {
	return status == http.StatusTooManyRequests || status >= http.StatusInternalServerError
}

// doWithTransientRetry runs newRequest, backing off between attempts on 429
// and 5xx responses. newRequest is called once per attempt so each request
// carries a fresh body reader — a retried request must not reuse the buffer a
// previous attempt consumed.
func (m *MailManager) doWithTransientRetry(newRequest func() (*http.Request, error)) (*http.Response, error) {
	for attempt := 0; ; attempt++ {
		req, err := newRequest()
		if err != nil {
			return nil, err
		}

		resp, err := m.client.Do(req)
		if err != nil {
			return nil, err
		}
		if !isTransientStatus(resp.StatusCode) || attempt >= maxHTTPRetries {
			return resp, nil
		}

		resp.Body.Close()
		m.pause(time.Duration(1<<attempt) * retryBaseDelay)
	}
}

// refreshToken logs the account in again with its stored password and persists
// the new JWT. The password has to be in the store for this to work, and it
// is: gotmail holds plaintext credentials by design for disposable accounts.
func (m *MailManager) refreshToken(account *Account) error {
	token, err := m.getToken(account.Address, account.Password)
	if err != nil {
		return err
	}
	account.Token.Token = token
	return m.db.Write()
}

// authorizedRequest performs an authenticated request for account.
//
// A 401 means the stored JWT expired. Since the password is on disk, the
// honest behaviour is to log in again and retry once, persisting the fresh
// token so the next run does not repeat the dance. If the refresh itself
// fails, the request is re-issued with the old token anyway — not to succeed,
// but so the caller still reports the API's own explanation of the 401 rather
// than only the refresh error.
func (m *MailManager) authorizedRequest(method, url string, account *Account) (*http.Response, error) {
	newRequest := func(token string) (*http.Request, error) {
		req, err := http.NewRequest(method, url, nil)
		if err != nil {
			return nil, err
		}
		req.Header.Set("Authorization", "Bearer "+token)
		return req, nil
	}

	resp, err := m.doWithTransientRetry(func() (*http.Request, error) { return newRequest(account.Token.Token) })
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusUnauthorized {
		return resp, nil
	}
	resp.Body.Close()

	refreshErr := m.refreshToken(account)
	if refreshErr != nil {
		resp, err = m.doWithTransientRetry(func() (*http.Request, error) { return newRequest(account.Token.Token) })
		if err != nil {
			return nil, fmt.Errorf("token refresh failed: %v; original request: %w", refreshErr, err)
		}
		return resp, nil
	}

	return m.doWithTransientRetry(func() (*http.Request, error) { return newRequest(account.Token.Token) })
}

// resolveAccount returns the key and record of the account a command should
// operate on: the named one when accountID is given, an interactively chosen
// one otherwise.
//
// Every account-addressing command used to carry its own copy of this logic
// plus its own fetch/open/delete body; three near-identical twins drifted
// apart, and a bug fixed in one twin (the random-map-iteration account pick)
// demonstrably stayed alive in the other for a release. Single implementations
// from here on.
func (m *MailManager) resolveAccount(accountID string) (string, *Account, error) {
	if err := m.db.Read(); err != nil {
		return "", nil, fmt.Errorf("failed to read database: %w", err)
	}

	if accountID != "" {
		if account := m.db.GetAccount(accountID); account != nil {
			return accountID, account, nil
		}
		return "", nil, fmt.Errorf("account with ID %s not found", accountID)
	}

	// Taking the first value a map iteration yields is taking one at random,
	// which used to send requests to an arbitrary account. Selection also
	// runs before any spinner starts, so the prompt is not overwritten by the
	// animation.
	return SelectAccount(m.db.GetData())
}

// maxAccounts bounds how many accounts one user store holds. It is a
// property of the command, so it lives with the command, and the CLI reports
// hitting it as a failure (exit 1) rather than printing a warning and
// claiming success.
const maxAccounts = 10

// CreateAccount creates new account
func (m *MailManager) CreateAccount() error {
	spinner := NewSpinner("creating...")
	spinner.Start()
	defer spinner.Stop()

	// Read account data
	if err := m.db.Read(); err != nil {
		return fmt.Errorf("failed to read database: %w", err)
	}

	// Check if maximum accounts limit reached
	accounts := m.db.GetData()
	if len(accounts) >= maxAccounts {
		return fmt.Errorf("maximum %d accounts allowed", maxAccounts)
	}

	// Get available domain
	domain, err := m.getDomain()
	if err != nil {
		return fmt.Errorf("failed to get domain: %w", err)
	}

	// Generate random email and password
	emailLocalPart, err := GenerateRandomString(7)
	if err != nil {
		return fmt.Errorf("failed to generate email address: %w", err)
	}
	email := fmt.Sprintf("%s@%s", emailLocalPart, domain)

	password, err := GenerateRandomString(10)
	if err != nil {
		return fmt.Errorf("failed to generate password: %w", err)
	}

	// Create account
	accountID, err := m.createAccountAPI(email, password)
	if err != nil {
		return fmt.Errorf("failed to create account: %w", err)
	}

	// Get JWT token
	token, err := m.getToken(email, password)
	if err != nil {
		return fmt.Errorf("failed to get token: %w", err)
	}

	// Build account information
	account := &Account{
		ID:        accountID,
		Address:   email,
		Password:  password,
		Token:     TokenData{Token: token},
		CreatedAt: time.Now(),
	}

	// Copy email to clipboard
	if err := Copy(email); err != nil {
		fmt.Printf("Warning: failed to copy email to clipboard: %v\n", err)
	}

	// Save account data
	if err := m.db.AddAccount(account); err != nil {
		return fmt.Errorf("failed to save account: %w", err)
	}
	if err := m.db.Write(); err != nil {
		return fmt.Errorf("failed to save account: %w", err)
	}

	fmt.Printf("\r%s: %s (ID: %s)\n", m.color.Blue("Account created"), m.color.Underline(m.color.Green(email)), m.color.Green(account.ID))
	return nil
}

// exportAccounts is the single write path behind both export variants.
//
// The whole-store variant used to copy the raw bytes of ~/.gotmail.json while
// the by-id variant re-serialized a parsed account, so the same command could
// emit two different shapes (legacy single-object files included). Both now
// serialize from memory: one contract, and it round-trips through Read.
func (m *MailManager) exportAccounts(exportFolder, fileName string, accounts map[string]*Account) error {
	// Ensure export directory exists. The export holds plaintext credentials,
	// so a directory this program creates defaults to owner-only too.
	if err := os.MkdirAll(exportFolder, 0700); err != nil {
		return fmt.Errorf("failed to create export directory: %w", err)
	}

	exportData, err := json.MarshalIndent(accounts, "", "  ")
	if err != nil {
		return fmt.Errorf("failed to marshal account data: %w", err)
	}

	exportPath := filepath.Join(exportFolder, fileName)
	if err := writeFilePrivate(exportPath, exportData, false); err != nil {
		return fmt.Errorf("failed to write export file: %w", err)
	}

	fmt.Printf("Account data exported to: %s\n", exportPath)
	return nil
}

// ExportAccount exports all stored accounts to the given folder. An empty
// store fails (exit 1): export is an operation, and producing nothing is not
// the result the user asked for.
func (m *MailManager) ExportAccount(exportFolder string) error {
	if err := m.db.Read(); err != nil {
		return fmt.Errorf("failed to read database: %w", err)
	}

	accounts := m.db.GetData()
	if len(accounts) == 0 {
		return errNoAccounts
	}

	return m.exportAccounts(exportFolder, "accounts.json", accounts)
}

// ExportAccountByID exports specific account data to specified path
func (m *MailManager) ExportAccountByID(accountID string, exportFolder string) error {
	if err := m.db.Read(); err != nil {
		return fmt.Errorf("failed to read database: %w", err)
	}

	account := m.db.GetAccount(accountID)
	if account == nil {
		return fmt.Errorf("account with ID %s not found", accountID)
	}

	return m.exportAccounts(exportFolder, fmt.Sprintf("account_%s.json", accountID), map[string]*Account{accountID: account})
}

// GetAllAccountsJSON returns all accounts data as JSON string
func (m *MailManager) GetAllAccountsJSON() (string, error) {
	if err := m.db.Read(); err != nil {
		return "", fmt.Errorf("failed to read database: %w", err)
	}

	accounts := m.db.GetData()
	if len(accounts) == 0 {
		return "[]", nil
	}

	// Convert accounts to JSON
	jsonData, err := json.MarshalIndent(accounts, "", "  ")
	if err != nil {
		return "", fmt.Errorf("failed to marshal accounts data: %w", err)
	}

	return string(jsonData), nil
}

// ListAccounts lists all accounts
func (m *MailManager) ListAccounts() error {
	if err := m.db.Read(); err != nil {
		return fmt.Errorf("failed to read database: %w", err)
	}

	accounts := m.db.GetData()
	if len(accounts) == 0 {
		fmt.Printf("%s\n", m.color.Red("No accounts found"))
		return nil
	}

	fmt.Println(FormatAccountList(accounts))
	return nil
}

// FetchMessages fetches one page of email messages for an interactively
// selected account when --id is not given.
//
// A quiet (nil, nil) return is deliberate for the empty cases: "no accounts"
// and "no messages" are queries that legitimately come back empty, and the
// CLI contract reserves a non-nil error — hence exit 1 — for operations that
// were attempted and failed. Creating an account that the cap rejects is the
// opposite case and does return an error.
func (m *MailManager) FetchMessages(page int) ([]Message, error) {
	return m.fetchMessages("", page)
}

// FetchMessagesByAccountID fetches one page of messages for specific account.
// Unlike the interactive form, an account that does not exist is a hard
// error: the user named it, so silence would read as success on the wrong
// mailbox.
func (m *MailManager) FetchMessagesByAccountID(accountID string, page int) ([]Message, error) {
	return m.fetchMessages(accountID, page)
}

func (m *MailManager) fetchMessages(accountID string, page int) ([]Message, error) {
	_, account, err := m.resolveAccount(accountID)
	if err != nil {
		if accountID == "" && errors.Is(err, errNoAccounts) {
			fmt.Printf("%s\n", m.color.Red("No accounts found"))
			return nil, nil
		}
		return nil, err
	}

	spinner := NewSpinner("fetching...")
	spinner.Start()
	defer spinner.Stop()

	messages, total, err := m.fetchMessagesAPI(account, page)
	if err != nil {
		return nil, fmt.Errorf("failed to fetch messages: %w", err)
	}

	if len(messages) == 0 {
		eraseSpinnerLine()
		if total > 0 {
			// An empty page inside a non-empty inbox is a paging result, not
			// an empty mailbox; saying "No Emails" would be wrong.
			fmt.Printf("%s\n", m.color.Red(fmt.Sprintf("No messages on page %d (%d in total)", page, total)))
		} else {
			fmt.Printf("%s\n", m.color.Red("No Emails"))
		}
		return nil, nil
	}

	if total > len(messages) {
		eraseSpinnerLine()
		fmt.Printf("%s\n", m.color.Blue(fmt.Sprintf("Page %d shows %d of %d messages — use --page %d for the next ones", page, len(messages), total, page+1)))
	}

	return messages, nil
}

// ShowAccountDetails shows details for specific account
func (m *MailManager) ShowAccountDetails(accountID string) error {
	spinner := NewSpinner("fetching details...")
	spinner.Start()
	defer spinner.Stop()

	if err := m.db.Read(); err != nil {
		return fmt.Errorf("failed to read database: %w", err)
	}

	account := m.db.GetAccount(accountID)
	if account == nil {
		return fmt.Errorf("account with ID %s not found", accountID)
	}

	// Use existing account data instead of API call for basic info
	fmt.Printf("\n    Account ID: %s\n    Email: %s\n    Created: %s\n",
		m.color.Green(account.ID),
		m.color.Underline(m.color.Green(account.Address)),
		m.color.Green(account.CreatedAt.Format("2006-01-02 15:04:05")))

	return nil
}

// DeleteAccountByID deletes specific account by ID
func (m *MailManager) DeleteAccountByID(accountID string) error {
	return m.deleteAccount(accountID)
}

// DeleteAccount deletes an interactively selected account when --id is not
// given. Nothing to delete is a failed operation, not a success: it returns
// an error so the CLI exits 1, unlike the query paths that may legitimately
// find nothing.
func (m *MailManager) DeleteAccount() error {
	return m.deleteAccount("")
}

func (m *MailManager) deleteAccount(accountID string) error {
	// Resolution runs before the spinner so an interactive prompt is not
	// overwritten by the animation.
	key, account, err := m.resolveAccount(accountID)
	if err != nil {
		return err
	}

	spinner := NewSpinner("deleting...")
	spinner.Start()
	defer spinner.Stop()

	if err := m.deleteAccountAPI(account); err != nil {
		return fmt.Errorf("failed to delete account: %w", err)
	}

	// key, not account.ID: the store addresses entries by their map key, and
	// a hand-edited file can hold a record whose id field disagrees with it.
	if err := m.db.DeleteAccount(key); err != nil {
		return fmt.Errorf("failed to delete account data: %w", err)
	}

	if err := m.db.Write(); err != nil {
		return fmt.Errorf("failed to save database: %w", err)
	}

	fmt.Printf("%s\n", m.color.Blue("Account deleted"))
	return nil
}

// OpenEmail opens one message of an interactively selected account when --id
// is not given, counting within the given page.
func (m *MailManager) OpenEmail(emailIndex, page int) error {
	return m.openEmail("", emailIndex, page)
}

// OpenEmailByAccountID opens specified email for specific account
func (m *MailManager) OpenEmailByAccountID(accountID string, emailIndex, page int) error {
	return m.openEmail(accountID, emailIndex, page)
}

func (m *MailManager) openEmail(accountID string, emailIndex, page int) error {
	_, account, err := m.resolveAccount(accountID)
	if err != nil {
		return err
	}

	spinner := NewSpinner("opening...")
	spinner.Start()
	defer spinner.Stop()

	messages, total, err := m.fetchMessagesAPI(account, page)
	if err != nil {
		return fmt.Errorf("failed to fetch messages: %w", err)
	}

	if emailIndex < 1 || emailIndex > len(messages) {
		switch {
		case len(messages) == 0 && total > 0:
			// The page came back empty while the account has mail, so the
			// page number is past the end. Items per page are unknown when a
			// page is empty, so point at the first page.
			return fmt.Errorf("email number %d not found: page %d is empty but the account has %d messages — try --page 1",
				emailIndex, page, total)
		case total > len(messages):
			// A number above this page's count most likely means the same
			// position on a later page; pages hold len(messages) items.
			return fmt.Errorf("email number %d not found on page %d (%d messages there, %d in total) — try --page %d",
				emailIndex, page, len(messages), total, (emailIndex-1)/len(messages)+1)
		default:
			return fmt.Errorf("email number %d not found on page %d (%d messages there)",
				emailIndex, page, len(messages))
		}
	}

	mailToOpen := messages[emailIndex-1]
	emailDetail, err := m.getEmailDetailAPI(mailToOpen.ID, account)
	if err != nil {
		return fmt.Errorf("failed to get email detail: %w", err)
	}

	if len(emailDetail.HTML) == 0 {
		fmt.Printf("%s\n", m.color.Red("No HTML content found"))
		return nil
	}

	// Write HTML file. Every render gets a fresh 0600 file in the user cache
	// directory; see writeEmailHTML for why it is not deleted afterwards.
	emailFilePath, err := writeEmailHTML(emailDetail.HTML[0])
	if err != nil {
		return fmt.Errorf("failed to write email file: %w", err)
	}

	// Open file in browser
	if err := openInBrowser(emailFilePath); err != nil {
		return fmt.Errorf("failed to open email in browser: %w", err)
	}

	return nil
}

// getDomain gets available domain
func (m *MailManager) getDomain() (string, error) {
	resp, err := m.doWithTransientRetry(func() (*http.Request, error) {
		return http.NewRequest(http.MethodGet, m.apiBase()+"/domains?page=1", nil)
	})
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return "", buildAPIStatusError("get domain", resp)
	}

	var domainResp DomainResponse
	if err := json.NewDecoder(resp.Body).Decode(&domainResp); err != nil {
		return "", err
	}

	if len(domainResp.HydraMember) == 0 {
		return "", fmt.Errorf("no domains available")
	}

	return domainResp.HydraMember[0].Domain, nil
}

// createAccountAPI calls API to create account
func (m *MailManager) createAccountAPI(email, password string) (string, error) {
	payload := map[string]string{
		"address":  email,
		"password": password,
	}

	jsonData, err := json.Marshal(payload)
	if err != nil {
		return "", err
	}

	// A new body reader per attempt: the previous attempt consumed the
	// buffer, and retrying with an exhausted one would send an empty body.
	resp, err := m.doWithTransientRetry(func() (*http.Request, error) {
		req, err := http.NewRequest(http.MethodPost, m.apiBase()+"/accounts", bytes.NewBuffer(jsonData))
		if err != nil {
			return nil, err
		}
		req.Header.Set("Content-Type", "application/json")
		return req, nil
	})
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusCreated {
		return "", buildAPIStatusError("create account", resp)
	}

	var result struct {
		ID string `json:"id"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&result); err != nil {
		return "", err
	}

	if result.ID == "" {
		return "", fmt.Errorf("create account response missing id")
	}

	return result.ID, nil
}

// getToken gets JWT token
func (m *MailManager) getToken(email, password string) (string, error) {
	payload := map[string]string{
		"address":  email,
		"password": password,
	}

	jsonData, err := json.Marshal(payload)
	if err != nil {
		return "", err
	}

	resp, err := m.doWithTransientRetry(func() (*http.Request, error) {
		req, err := http.NewRequest(http.MethodPost, m.apiBase()+"/token", bytes.NewBuffer(jsonData))
		if err != nil {
			return nil, err
		}
		req.Header.Set("Content-Type", "application/json")
		return req, nil
	})
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return "", buildAPIStatusError("get token", resp)
	}

	var result struct {
		Token string `json:"token"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&result); err != nil {
		return "", err
	}

	if result.Token == "" {
		return "", fmt.Errorf("token response missing token")
	}

	return result.Token, nil
}

// fetchMessagesAPI fetches one page of the account's messages. It returns the
// messages on that page and the total across all pages (hydra:totalItems), so
// callers can tell "this page is empty" from "the account is empty".
func (m *MailManager) fetchMessagesAPI(account *Account, page int) ([]Message, int, error) {
	if page < 1 {
		page = 1
	}

	url := fmt.Sprintf("%s/messages?page=%d", m.apiBase(), page)
	resp, err := m.authorizedRequest(http.MethodGet, url, account)
	if err != nil {
		return nil, 0, err
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return nil, 0, buildAPIStatusError("fetch messages", resp)
	}

	var msgResp MessageResponse
	if err := json.NewDecoder(resp.Body).Decode(&msgResp); err != nil {
		return nil, 0, err
	}

	return msgResp.HydraMember, msgResp.TotalItems, nil
}

// deleteAccountAPI deletes account API
func (m *MailManager) deleteAccountAPI(account *Account) error {
	url := fmt.Sprintf("%s/accounts/%s", m.apiBase(), account.ID)
	resp, err := m.authorizedRequest(http.MethodDelete, url, account)
	if err != nil {
		return err
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusNoContent {
		return buildAPIStatusError("delete account", resp)
	}

	return nil
}

// getEmailDetailAPI gets email detail API
func (m *MailManager) getEmailDetailAPI(messageID string, account *Account) (*EmailDetail, error) {
	url := fmt.Sprintf("%s/messages/%s", m.apiBase(), messageID)
	resp, err := m.authorizedRequest(http.MethodGet, url, account)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return nil, buildAPIStatusError("get email detail", resp)
	}

	var result EmailDetail
	if err := json.NewDecoder(resp.Body).Decode(&result); err != nil {
		return nil, err
	}

	return &result, nil
}

// emailHTMLMaxAge is how long a rendered email is kept before the next render
// prunes it. It only needs to outlast the browser handing the file to a viewer.
const emailHTMLMaxAge = time.Hour

// emailCacheDir returns the per-user directory that holds rendered emails.
//
// This used to be <executable dir>/../data/email.html, which fails when the
// install prefix is read-only (for example a Homebrew binary in
// /opt/homebrew/bin) and leaves mail content inside the installation
// directory. The user cache directory is always writable and is the
// conventional home for data the program can regenerate.
func emailCacheDir() (string, error) {
	base, err := os.UserCacheDir()
	if err != nil {
		// Deliberately no fallback to os.TempDir(). That directory is
		// world-writable, so on a shared machine an attacker could pre-create
		// the path component used below; because they would own the parent
		// directory they could then swap the rendered file before the browser
		// reads it, turning a mail preview into script execution under
		// file://. A missing cache directory is an environment problem worth
		// reporting rather than papering over.
		return "", fmt.Errorf("cannot determine a user cache directory: %w", err)
	}

	dir := filepath.Join(base, "gotmail", "email")
	if err := os.MkdirAll(dir, 0700); err != nil {
		return "", fmt.Errorf("failed to create cache directory: %w", err)
	}

	return dir, nil
}

// writeEmailHTML renders html into a fresh file in the cache directory and
// returns its path.
//
// Every render gets its own file: os.CreateTemp opens with O_CREATE|O_EXCL, so
// a symbolic link planted at a predictable name cannot redirect the write, and
// two concurrent renders cannot clobber each other. The file is created 0600
// because email HTML is attacker-influenced content.
//
// The file is deliberately not deleted afterwards. openInBrowser launches the
// browser with exec.Start and does not wait for it, so removing the file
// straight away would race the viewer. Instead stale renders are pruned once
// they are older than emailHTMLMaxAge, which bounds how long message content
// stays on disk; the rest is documented in `gotmail help open`.
func writeEmailHTML(html string) (string, error) {
	dir, err := emailCacheDir()
	if err != nil {
		return "", err
	}

	// Best effort: a stale file that cannot be removed must not fail this render.
	cleanStaleEmailHTML(dir)

	f, err := os.CreateTemp(dir, "email-*.html")
	if err != nil {
		return "", fmt.Errorf("failed to create email file: %w", err)
	}
	path := f.Name()

	if _, err := f.WriteString(html); err != nil {
		f.Close()
		os.Remove(path)
		return "", fmt.Errorf("failed to write email file: %w", err)
	}
	if err := f.Close(); err != nil {
		os.Remove(path)
		return "", fmt.Errorf("failed to write email file: %w", err)
	}

	return path, nil
}

// cleanStaleEmailHTML removes rendered emails older than emailHTMLMaxAge.
//
// Errors are deliberately ignored. The cache is best-effort, and on Windows a
// file the browser still holds open cannot be removed at all; leaving it until
// the next render is the correct outcome there.
func cleanStaleEmailHTML(dir string) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return
	}

	cutoff := time.Now().Add(-emailHTMLMaxAge)
	for _, entry := range entries {
		name := entry.Name()
		if entry.IsDir() || !strings.HasPrefix(name, "email-") || !strings.HasSuffix(name, ".html") {
			continue
		}

		info, err := entry.Info()
		if err != nil || info.ModTime().After(cutoff) {
			continue
		}

		os.Remove(filepath.Join(dir, name))
	}
}

// browserLaunch returns the command and arguments that open filePath with the
// user's default browser on the given GOOS. It is pure — the OS is a
// parameter, not runtime.GOOS — so the Windows quoting case is testable from
// any platform.
func browserLaunch(goos, filePath string) (string, []string) {
	switch goos {
	case "windows":
		// cmd /c start treats its first *quoted* argument as a window title.
		// Go quotes any argument containing spaces when building the command
		// line, so a path under a profile like C:\Users\ms ain\... would be
		// consumed as the title and the browser would never open. The empty
		// string occupies the title slot so the path is always taken as the
		// document to open.
		return "cmd", []string{"/c", "start", "", filePath}
	case "darwin":
		return "open", []string{filePath}
	default: // "linux", "freebsd", "openbsd", "netbsd"
		return "xdg-open", []string{filePath}
	}
}

// openInBrowser opens file in browser
func openInBrowser(filePath string) error {
	cmd, args := browserLaunch(runtime.GOOS, filePath)
	return exec.Command(cmd, args...).Start()
}

func buildAPIStatusError(action string, resp *http.Response) error {
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 2048))
	msg := extractAPIErrorMessage(body)
	if msg == "" {
		return fmt.Errorf("%s failed with status %d", action, resp.StatusCode)
	}
	return fmt.Errorf("%s failed with status %d: %s", action, resp.StatusCode, msg)
}

func extractAPIErrorMessage(body []byte) string {
	trimmed := strings.TrimSpace(string(body))
	if trimmed == "" {
		return ""
	}

	var payload map[string]interface{}
	if err := json.Unmarshal(body, &payload); err == nil {
		for _, key := range []string{"message", "detail", "hydra:description", "title"} {
			if raw, ok := payload[key]; ok {
				if msg, ok := raw.(string); ok {
					msg = strings.TrimSpace(msg)
					if msg != "" {
						return msg
					}
				}
			}
		}
	}

	return trimmed
}
