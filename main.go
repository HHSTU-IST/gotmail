package main

import (
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"

	"github.com/ivaquero/gotmail/utils"
)

// accountIDPattern is compiled at package load: validateAccountID runs on
// every --id invocation, and regexp.MatchString would reparse the expression
// each time.
var accountIDPattern = regexp.MustCompile("^[a-zA-Z0-9]+$")

// validateAccountID validates account ID format
func validateAccountID(accountID string) error {
	if accountID == "" {
		return fmt.Errorf("account ID cannot be empty")
	}
	// Account ID should be alphanumeric with length between 10-50 characters
	if len(accountID) < 10 || len(accountID) > 50 {
		return fmt.Errorf("account ID length must be between 10 and 50 characters")
	}
	if !accountIDPattern.MatchString(accountID) {
		return fmt.Errorf("account ID can only contain letters and numbers")
	}
	return nil
}

// validateExportPath validates export folder path
func validateExportPath(path string) error {
	if path == "" {
		return fmt.Errorf("export path cannot be empty")
	}
	// The final component may be created by the export itself, but its
	// parent has to exist — relative paths included. Checking only absolute
	// paths let a mistyped ./out/deep/dir reach MkdirAll, which then silently
	// created the whole typo tree instead of flagging the mistake.
	parent := filepath.Dir(path)
	if _, err := os.Stat(parent); err != nil {
		return fmt.Errorf("parent directory does not exist: %s", parent)
	}
	return nil
}

// dataPathEnv names the override for the account store location.
const dataPathEnv = "GOTMAIL_DATA"

// resolveDataPath returns the account store path: GOTMAIL_DATA when set and
// non-empty, otherwise ~/.gotmail.json. The override exists for self-hosted
// setups and for tests — the black-box suite previously faked HOME and
// USERPROFILE to reach the same thing. An explicitly empty value is ignored
// rather than treated as a bad path: setting GOTMAIL_DATA="" reads as "no
// preference", the same way the flag layer treats an absent flag.
func resolveDataPath() (string, error) {
	if p := os.Getenv(dataPathEnv); p != "" {
		return p, nil
	}

	homeDir, err := os.UserHomeDir()
	if err != nil {
		return "", fmt.Errorf("failed to get home directory: %w", err)
	}
	return filepath.Join(homeDir, ".gotmail.json"), nil
}

// splitArgs separates the --id and --page flags from positional arguments.
//
// The flag package stops parsing as soon as it meets the first non-flag
// argument, so `gotmail open 3 --id abc123` silently dropped --id and acted on
// the wrong account. Pulling the flags out up front makes their position
// irrelevant. Unknown flags are still rejected.
func splitArgs(args []string) (positional []string, accountID string, page int, err error) {
	// Pages are 1-based, matching mail.tm's ?page= query.
	page = 1
	// Repetition is refused rather than resolved by "last wins": two values
	// for one flag mean the user's intent is ambiguous, and silently
	// favouring one hides the mistake.
	seenID, seenPage := false, false
	for i := 0; i < len(args); i++ {
		switch arg := args[i]; {
		case arg == "--":
			// "--" ends flag parsing: everything after it is positional, which
			// is how the flag package this replaced behaved.
			positional = append(positional, args[i+1:]...)
			return positional, accountID, page, nil
		case arg == "--id" || arg == "-id":
			if seenID {
				return nil, "", 1, fmt.Errorf("flag %s provided more than once", arg)
			}
			seenID = true
			if i+1 >= len(args) {
				return nil, "", 1, fmt.Errorf("flag needs an argument: %s", arg)
			}
			if args[i+1] == "" {
				return nil, "", 1, fmt.Errorf("flag needs a non-empty argument: %s", arg)
			}
			accountID = args[i+1]
			i++
		case strings.HasPrefix(arg, "--id="), strings.HasPrefix(arg, "-id="):
			if seenID {
				return nil, "", 1, fmt.Errorf("flag --id provided more than once")
			}
			seenID = true
			value := strings.SplitN(arg, "=", 2)[1]
			if value == "" {
				return nil, "", 1, fmt.Errorf("flag needs a non-empty argument: %s", strings.SplitN(arg, "=", 2)[0])
			}
			accountID = value
		case arg == "--page" || arg == "-page":
			if seenPage {
				return nil, "", 1, fmt.Errorf("flag %s provided more than once", arg)
			}
			seenPage = true
			if i+1 >= len(args) {
				return nil, "", 1, fmt.Errorf("flag needs an argument: %s", arg)
			}
			p, perr := parsePageFlag(args[i+1])
			if perr != nil {
				return nil, "", 1, perr
			}
			page = p
			i++
		case strings.HasPrefix(arg, "--page="), strings.HasPrefix(arg, "-page="):
			if seenPage {
				return nil, "", 1, fmt.Errorf("flag --page provided more than once")
			}
			seenPage = true
			p, perr := parsePageFlag(strings.SplitN(arg, "=", 2)[1])
			if perr != nil {
				return nil, "", 1, perr
			}
			page = p
		case len(arg) > 1 && arg[0] == '-':
			return nil, "", 1, fmt.Errorf("flag provided but not defined: %s", arg)
		default:
			positional = append(positional, arg)
		}
	}
	return positional, accountID, page, nil
}

// parsePageFlag interprets a --page value. The number goes straight into the
// API's ?page= query, where only positive integers mean anything, so anything
// else is a usage error caught before any request leaves the process.
func parsePageFlag(value string) (int, error) {
	n, err := strconv.Atoi(value)
	if err != nil || n < 1 {
		return 0, fmt.Errorf("flag --page requires a positive integer, got %q", value)
	}
	return n, nil
}

func main() {
	os.Exit(run(os.Args[1:]))
}

// run executes a single gotmail invocation and returns the process exit code:
// 0 on success, 1 on runtime failure, 2 on usage error.
func run(args []string) int {
	// Account store location: GOTMAIL_DATA when set, ~/.gotmail.json otherwise.
	dataPath, err := resolveDataPath()
	if err != nil {
		fmt.Fprintf(os.Stderr, "Error: %v\n", err)
		return 1
	}

	// Create mail manager
	mailManager := utils.NewMailManager(dataPath)

	// If no arguments, show help
	if len(args) == 0 {
		utils.ShowHelp()
		fmt.Println("\nTip: Use 'gotmail help <command>' for detailed command information")
		return 0
	}

	command := args[0]

	// Extract --id and --page before dispatching, so they are honoured no
	// matter where they sit relative to positional arguments.
	positional, accountID, page, err := splitArgs(args[1:])
	if err != nil {
		fmt.Fprintf(os.Stderr, "Error parsing flags: %v\n", err)
		utils.ShowHelp()
		return 2
	}
	hasAccountID := accountID != ""

	switch command {
	case "new":
		if err := mailManager.CreateAccount(); err != nil {
			fmt.Fprintf(os.Stderr, "Error creating account: %v\n", err)
			return 1
		}
		fmt.Println("Account created successfully!")
		return 0

	case "ls":
		if err := mailManager.ListAccounts(); err != nil {
			fmt.Fprintf(os.Stderr, "Error listing accounts: %v\n", err)
			return 1
		}
		return 0

	case "msg":
		var messages []utils.Message
		var err error

		if hasAccountID {
			if err := validateAccountID(accountID); err != nil {
				fmt.Fprintf(os.Stderr, "Invalid account ID: %v\n", err)
				return 2
			}
			messages, err = mailManager.FetchMessagesByAccountID(accountID, page)
		} else {
			messages, err = mailManager.FetchMessages(page)
		}

		if err != nil {
			fmt.Fprintf(os.Stderr, "Error fetching messages: %v\n", err)
			return 1
		}
		if messages != nil {
			if len(messages) == 0 {
				fmt.Println("No messages found")
			} else {
				// The numbers printed here are the numbers `open` consumes,
				// and both count within one page — naming the page keeps the
				// pairing honest once an inbox has more than one page.
				fmt.Printf("Found %d message(s) on page %d:\n", len(messages), page)
				for i, msg := range messages {
					fmt.Printf("  %d. ID: %s, From: %s\n", i+1, msg.ID, msg.From)
				}
			}
		}
		return 0

	case "del":
		if hasAccountID {
			// Validate account ID format
			if err := validateAccountID(accountID); err != nil {
				fmt.Fprintf(os.Stderr, "Invalid account ID: %v\n", err)
				return 2
			}
			if err := mailManager.DeleteAccountByID(accountID); err != nil {
				fmt.Fprintf(os.Stderr, "Error deleting account: %v\n", err)
				return 1
			}
		} else {
			if err := mailManager.DeleteAccount(); err != nil {
				fmt.Fprintf(os.Stderr, "Error deleting account: %v\n", err)
				return 1
			}
		}
		return 0

	case "show":
		if hasAccountID {
			// 指定 id 时，显示 accounts.json 中的 id 对应信息
			if err := validateAccountID(accountID); err != nil {
				fmt.Fprintf(os.Stderr, "Invalid account ID: %v\n", err)
				return 2
			}
			if err := mailManager.ShowAccountDetails(accountID); err != nil {
				fmt.Fprintf(os.Stderr, "Error showing account details: %v\n", err)
				return 1
			}
		} else {
			// 未指定 id 时，打印整个 accounts.json
			jsonData, err := mailManager.GetAllAccountsJSON()
			if err != nil {
				fmt.Fprintf(os.Stderr, "Error getting accounts JSON: %v\n", err)
				return 1
			}

			fmt.Println(jsonData)
			fmt.Println("Account data displayed successfully!")
		}
		return 0

	case "open":
		if len(positional) < 1 {
			fmt.Fprintf(os.Stderr, "Please provide email number to open\n")
			fmt.Fprintf(os.Stderr, "💡 Usage: gotmail open <email-number> [--id <account-id>] [--page <n>]\n")
			return 2
		}

		// strconv, not Sscanf: "%d" would happily parse 3 out of "3abc" and
		// discard the rest, accepting input the user certainly did not mean.
		emailNum, err := strconv.Atoi(positional[0])
		if err != nil {
			fmt.Fprintf(os.Stderr, "Invalid email number: %q is not an integer\n", positional[0])
			fmt.Fprintf(os.Stderr, "💡 Usage: gotmail open <email-number> [--id <account-id>] [--page <n>]\n")
			return 2
		}

		if hasAccountID {
			// Validate account ID format
			if err := validateAccountID(accountID); err != nil {
				fmt.Fprintf(os.Stderr, "Invalid account ID: %v\n", err)
				return 2
			}
			if err := mailManager.OpenEmailByAccountID(accountID, emailNum, page); err != nil {
				fmt.Fprintf(os.Stderr, "Error opening email: %v\n", err)
				return 1
			}
		} else {
			if err := mailManager.OpenEmail(emailNum, page); err != nil {
				fmt.Fprintf(os.Stderr, "Error opening email: %v\n", err)
				return 1
			}
		}
		return 0

	case "export":
		if len(positional) < 1 {
			fmt.Fprintf(os.Stderr, "Please provide export folder\n")
			fmt.Fprintf(os.Stderr, "💡 Usage: gotmail export <folder> [--id <account-id>]\n")
			return 2
		}
		exportFolder := positional[0]
		// Validate the path for both branches. The --id path used to skip
		// this and fail later inside the export as a runtime error; an
		// unusable argument is a usage error either way.
		if err := validateExportPath(exportFolder); err != nil {
			fmt.Fprintf(os.Stderr, "Invalid export path: %v\n", err)
			// 2, not 1: an unusable argument is a usage error, the same as
			// the empty-folder case a few lines above and as the account ID
			// check. 1 is reserved for failures that come from doing the work.
			return 2
		}
		if hasAccountID {
			// Validate account ID format
			if err := validateAccountID(accountID); err != nil {
				fmt.Fprintf(os.Stderr, "Invalid account ID: %v\n", err)
				return 2
			}
			if err := mailManager.ExportAccountByID(accountID, exportFolder); err != nil {
				fmt.Fprintf(os.Stderr, "Error exporting account: %v\n", err)
				return 1
			}
		} else {
			if err := mailManager.ExportAccount(exportFolder); err != nil {
				fmt.Fprintf(os.Stderr, "Error exporting account: %v\n", err)
				return 1
			}
		}
		return 0

	case "help":
		if len(positional) > 0 {
			utils.ShowCommandHelp(positional[0])
		} else {
			utils.ShowHelp()
		}
		return 0

	default:
		fmt.Fprintf(os.Stderr, "Unknown command: %s\n", command)
		fmt.Fprintf(os.Stderr, "Available commands: new, ls, msg, del, show, open, export, help\n")
		fmt.Fprintf(os.Stderr, "   Use 'gotmail help' for more information\n")
		utils.ShowHelp()
		return 2
	}
}
