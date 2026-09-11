// Package model holds the domain types and the rules that belong to them,
// independent of how they are stored or served.
package model

import "time"

// tsLayout is the on-disk timestamp format: UTC, ISO-8601, milliseconds. Fixed
// width and lexically sortable, so ORDER BY and range comparisons on the TEXT
// column behave chronologically.
const tsLayout = "2006-01-02T15:04:05.000Z"

func FormatTS(t time.Time) string { return t.UTC().Format(tsLayout) }

func ParseTS(s string) time.Time {
	t, err := time.Parse(tsLayout, s)
	if err != nil {
		return time.Time{}
	}
	return t
}

// NullTS formats an optional timestamp for storage, nil meaning NULL.
func NullTS(t *time.Time) any {
	if t == nil {
		return nil
	}
	return FormatTS(*t)
}

// User is an authenticated person. Identity comes from Active Directory; surl
// keeps a live copy in the session and a frozen copy on each link.
type User struct {
	Username    string // sAMAccountName, lowercased
	DisplayName string
	Email       string
	IsAdmin     bool
	// Local marks an account held by this service rather than the directory.
	// Shown in the interface, because signing in this way bypasses Active
	// Directory and nobody should be unaware they have done so.
	Local bool
}

// LocalAdmin is an administrator account held by this service rather than by
// the directory. See the local_admins table for why these exist.
type LocalAdmin struct {
	Username     string
	DisplayName  string
	PasswordHash string
	CreatedAt    time.Time
	LastLoginAt  *time.Time
}

// Link is one short link.
type Link struct {
	ID int64

	// Slug is the canonical name: always lowercase, and the only form anything
	// looks a link up by. Display is the same name written the way the person
	// chose it, which may carry capitals; it is what gets printed, copied and
	// encoded into the QR code. The two are always equal apart from case, and
	// for a generated slug they are simply equal.
	Slug    string
	Display string

	TargetURL     string
	Notes         string
	CreatedBy     string
	CreatedByName string
	CreatedByMail string
	CreatedAt     time.Time
	UpdatedAt     time.Time
	ExpiresAt     *time.Time
	DisabledAt    *time.Time
	DisabledBy    string
	HitCount      int64
	LastHitAt     *time.Time
}

// Disabled reports whether the link was retired by hand.
func (l *Link) Disabled() bool { return l.DisabledAt != nil }

// Expired reports whether the link's expiry has passed.
func (l *Link) Expired(now time.Time) bool {
	return l.ExpiresAt != nil && !l.ExpiresAt.After(now)
}

// Active reports whether the link should still redirect.
func (l *Link) Active(now time.Time) bool { return !l.Disabled() && !l.Expired(now) }
