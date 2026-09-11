package model

import (
	"strings"
	"testing"
)

// TestAlphabetExcludesConfusables: short links are read off printed posters, so
// the alphabet must not contain characters that are easy to mistake for one
// another.
func TestAlphabetExcludesConfusables(t *testing.T) {
	for _, bad := range []string{"0", "1", "l", "o"} {
		if strings.Contains(Alphabet, bad) {
			t.Errorf("slug alphabet contains the confusable character %q", bad)
		}
	}
	if len(Alphabet) != 32 {
		t.Errorf("alphabet has %d characters, want 32 so five bits map cleanly with no modulo bias",
			len(Alphabet))
	}
	if strings.ToLower(Alphabet) != Alphabet {
		t.Error("alphabet must be lowercase only, so case-insensitive lookup needs no collation")
	}
}

func TestGenerateSlug(t *testing.T) {
	seen := make(map[string]bool, 50000)
	for i := 0; i < 50000; i++ {
		s := GenerateSlug(7)
		if len(s) != 7 {
			t.Fatalf("GenerateSlug(7) returned %q, length %d", s, len(s))
		}
		for _, r := range s {
			if !strings.ContainsRune(Alphabet, r) {
				t.Fatalf("generated slug %q contains %q, which is outside the alphabet", s, r)
			}
		}
		if seen[s] {
			t.Fatalf("GenerateSlug produced a duplicate (%q) within 50k draws", s)
		}
		seen[s] = true
	}
}

func TestValidateCustomSlug(t *testing.T) {
	for _, tc := range []struct {
		in   string
		want bool // true = accepted
	}{
		{"", true}, // empty means "generate one for me"
		{"jobs", true},
		{"annual-report", true},
		{"ar_2026", true},
		{"a1", true},
		// Capitals are for names somebody chose. A generated slug never has
		// them; a chosen one is a word the person already knows how to read.
		{"AnnualReport", true},
		{"MPG", true},
		{"x", false},        // too short
		{"-leading", false}, // must start alphanumeric
		{"has space", false},
		{"has.dot", false},
		{"123", false},    // all digits
		{"manage", false}, // the backend prefix
		{"Manage", false}, // reserved regardless of how it is written
		{"ADMIN", false},
		{"static", false},
		{"healthz", false},
		{"qr", false},
		{"p", false},
		{"robots.txt", false},
		{"admin", false},
		{"login", false},
		{"accounts", false},      // other software's paths
		{"Accounts", false},      // in any case
		{"wp-admin", false},      // what scanners probe
		{"server-status", false}, // Apache's, when mod_status is on
		{"accountant", true},     // a reserved word is a whole name, not a prefix
		{strings.Repeat("a", 65), false},
	} {
		got := ValidateCustomSlug(tc.in) == ""
		if got != tc.want {
			t.Errorf("ValidateCustomSlug(%q) accepted=%v, want %v (%s)",
				tc.in, got, tc.want, ValidateCustomSlug(tc.in))
		}
	}
}

// TestNormaliseAndDisplaySlug pins down the split that lets a chosen name keep
// its capitals without becoming a second, different link.
func TestNormaliseAndDisplaySlug(t *testing.T) {
	for _, tc := range []struct {
		typed            string
		canonical, shown string
	}{
		{"AnnualReport", "annualreport", "AnnualReport"},
		{"  Spaced  ", "spaced", "Spaced"},
		{"already-lower", "already-lower", ""}, // nothing to remember
		{"MPG", "mpg", "MPG"},
	} {
		canonical := NormaliseSlug(tc.typed)
		if canonical != tc.canonical {
			t.Errorf("NormaliseSlug(%q) = %q, want %q", tc.typed, canonical, tc.canonical)
		}
		if shown := DisplaySlug(canonical, tc.typed); shown != tc.shown {
			t.Errorf("DisplaySlug(%q, %q) = %q, want %q", canonical, tc.typed, shown, tc.shown)
		}
	}
}

// TestGeneratedSlugIsNeverReserved: "p" is reserved and is one character of the
// alphabet, so a thousand one-character draws would all but certainly produce
// it if a reserved word were not drawn again.
func TestGeneratedSlugIsNeverReserved(t *testing.T) {
	for range 1000 {
		if s := GenerateSlug(1); IsReserved(s) {
			t.Fatalf("GenerateSlug(1) returned the reserved name %q", s)
		}
	}
}

// TestTrimPasted: the punctuation of the sentence around a pasted link goes,
// and nothing a name may legitimately end in does.
func TestTrimPasted(t *testing.T) {
	for in, want := range map[string]string{
		"abc":            "abc",
		"abc.":           "abc",
		"abc).":          "abc",
		`abc"`:           "abc",
		"abc>":           "abc",
		"AnnualReport!":  "AnnualReport",
		"annual-report-": "annual-report-",
		"ar_":            "ar_",
		"...":            "",
	} {
		if got := TrimPasted(in); got != want {
			t.Errorf("TrimPasted(%q) = %q, want %q", in, got, want)
		}
	}
}
