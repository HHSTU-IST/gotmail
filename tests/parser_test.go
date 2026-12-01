package utils_test

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/ivaquero/gotmail/utils"
)

// ParseAccountID and ParseEmailID lost their tests when the functions went
// away: main.go's splitArgs is the only flag parser, and it is covered by
// TestSplitArgs in the main package.

func TestFormatAccountList(t *testing.T) {
	fmt.Println("=== Test FormatAccountList function ===")

	// Test with empty accounts
	emptyResult := utils.FormatAccountList(map[string]*utils.Account{})
	if emptyResult != "No accounts found" {
		t.Errorf("Expected 'No accounts found', got '%s'", emptyResult)
	}

	// Test with accounts
	testAccounts := map[string]*utils.Account{
		"acc1": {
			ID:        "acc1",
			Address:   "user1@example.com",
			Password:  "pass1",
			CreatedAt: time.Now(),
		},
		"acc2": {
			ID:        "acc2",
			Address:   "user2@example.com",
			Password:  "pass2",
			CreatedAt: time.Now(),
		},
	}

	result := utils.FormatAccountList(testAccounts)

	// Verify result contains expected information
	expectedParts := []string{
		"Available accounts:",
		"acc1",
		"user1@example.com",
		"acc2",
		"user2@example.com",
	}

	for _, part := range expectedParts {
		if !strings.Contains(result, part) {
			t.Errorf("Formatted account list missing expected part: %s", part)
		}
	}

	fmt.Println("FormatAccountList test passed!")
}

// TestFormatAccountListIsDeterministic pins the sorted output. The map
// iteration order used to shuffle the same store differently on every run,
// which made the "Enter account ID" prompt hard to compare against docs or
// screenshots.
func TestFormatAccountListIsDeterministic(t *testing.T) {
	accounts := map[string]*utils.Account{
		"zebra":  {ID: "zebra", Address: "z@example.com", CreatedAt: time.Now()},
		"alpha":  {ID: "alpha", Address: "a@example.com", CreatedAt: time.Now()},
		"middle": {ID: "middle", Address: "m@example.com", CreatedAt: time.Now()},
	}

	for i := 0; i < 20; i++ {
		result := utils.FormatAccountList(accounts)
		ai := strings.Index(result, "alpha")
		mi := strings.Index(result, "middle")
		zi := strings.Index(result, "zebra")
		if !(ai >= 0 && ai < mi && mi < zi) {
			t.Fatalf("run %d: expected alpha < middle < zebra in order, got:\n%s", i, result)
		}
	}
}
