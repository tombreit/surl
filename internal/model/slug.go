package model

import (
	"crypto/rand"
	"regexp"
	"slices"
	"strings"
)

// Alphabet is 32 characters: digits 2-9 plus a-z without l and o.
//
// Lowercase only, so a slug read off a printed poster works whatever case it is
// typed in, with no COLLATE NOCASE anywhere and no entropy lost to case
// folding. The confusable characters 0/1/l/o are omitted for the same reason.
// At the default length of 7 that is 32^7, roughly 3.4e10 slugs.
const Alphabet = "23456789abcdefghijkmnpqrstuvwxyz"

// PublicPrefixes are the first path segments owned by the public zone. Every
// one of them is unavailable as a slug, because a slug that collided would be
// an unreachable dead link.
//
// This list is short precisely because the entire backend lives under /manage/.
// A test asserts that it covers the first segment of every registered route.
var PublicPrefixes = []string{
	"manage", // the whole backend zone
	"qr",     // QR images
	"static", // CSS and JS
	"healthz",
	"robots.txt",
	"favicon.ico",
}

// reserved holds every name that must never be handed out as a slug: the real
// routes above, plus names that are not routes today but would be alarming or
// confusing as short links, or are likely to become routes later. IsReserved
// and ReservedNames are its only readers; nothing outside can change it.
var reserved = func() map[string]bool {
	m := make(map[string]bool)
	for _, p := range PublicPrefixes {
		m[p] = true
	}
	for _, extra := range []string{
		".well-known", "admin", "api", "assets", "auth", "config", "css",
		"delete", "docs", "edit", "export", "help", "img", "index", "js",
		"login", "logout", "media", "metrics", "new", "robots", "settings",
		"sitemap.xml", "status", "surl", "user", "users", "well-known",
		// Paths other software owns: web frameworks, CMSs, sign-in systems and
		// the proxy in front. Scanners probe them constantly, a person would not
		// trust a short link called /wp-admin, and Apache's /server-status sits
		// on the short domain whenever mod_status is left on.
		"account", "accounts", "administrator", "cgi-bin", "dashboard", "graphql",
		"health", "oauth", "password", "phpmyadmin", "register", "server-info",
		"server-status", "signin", "signout", "signup", "sso", "wp-admin",
		"wp-content", "wp-login", "xmlrpc",
		// "p" served the destination preview until that was removed. It stays
		// reserved: a one-letter name nobody should be handed anyway, and the
		// prefix may yet be wanted back.
		"p",
	} {
		m[extra] = true
	}
	return m
}()

// IsReserved reports whether name may never be a slug. It expects the
// canonical, lowercase form.
func IsReserved(name string) bool { return reserved[name] }

// ReservedNames lists every reserved name, sorted, for the startup check
// against links that already exist.
func ReservedNames() []string {
	names := make([]string, 0, len(reserved))
	for name := range reserved {
		names = append(names, name)
	}
	slices.Sort(names)
	return names
}

// customSlugRe allows letters of either case, digits, hyphen and underscore,
// must start with a letter or digit, and is between 2 and 64 characters long.
//
// Capitals are accepted here and nowhere else. The generated alphabet above
// stays lowercase and confusable-free because a random name has to survive
// being read off paper; a name somebody chose is a word they already know, and
// "AnnualReport" is easier to read than "annualreport". The case is kept only
// for display — the canonical form is lowercase, so the link resolves however
// it is typed and the two spellings can never be separate links.
var customSlugRe = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_-]{1,63}$`)

var allDigitsRe = regexp.MustCompile(`^[0-9]+$`)

// GenerateSlug returns a random slug of n characters that is not a reserved
// word.
//
// crypto/rand rather than math/rand is deliberate: a name must not be
// predictable from the ones issued before it. Because the alphabet is exactly
// 32 characters, five bits map onto one character with no modulo bias to
// correct for.
//
// A draw that spells a reserved word is thrown away and drawn again. "manage"
// is six letters of the alphabet, so at SURL_SLUG_LENGTH=6 it could come up,
// and the route that owns the word would answer before the link ever could.
func GenerateSlug(n int) string {
	buf := make([]byte, n)
	out := make([]byte, n)
	for {
		rand.Read(buf) // documented never to fail
		for i, b := range buf {
			out[i] = Alphabet[b&0x1f]
		}
		if s := string(out); !reserved[s] {
			return s
		}
	}
}

// TrimPasted drops the punctuation a short link picks up from the sentence
// around it — "see s.example.org/abc." or "(s.example.org/abc)" — so the link
// still resolves. No name can end in any of these characters. "-" and "_" are
// left alone: a chosen name may legitimately end in either.
func TrimPasted(s string) string {
	return strings.TrimRight(s, `.,;:!?'")]}>`)
}

// IsGeneratedSlug reports whether s has exactly the shape GenerateSlug(n)
// produces and could be issued as one: n characters from Alphabet, and not a
// reserved word.
//
// The create form shows a generated name before it is saved, so that name
// comes back from the browser. This is what stops the round trip from being a
// way to pick a name that is not the shape of a random one.
func IsGeneratedSlug(s string, n int) bool {
	if len(s) != n || reserved[s] {
		return false
	}
	for i := 0; i < len(s); i++ {
		if strings.IndexByte(Alphabet, s[i]) < 0 {
			return false
		}
	}
	return true
}

// NormaliseSlug returns the canonical form of a slug: trimmed and lowercased.
//
// This is what every lookup goes through, which is what makes a short link
// resolve whatever case it is typed in, and what keeps "AnnualReport" and
// "annualreport" the same link rather than two.
func NormaliseSlug(s string) string {
	return strings.ToLower(strings.TrimSpace(s))
}

// DisplaySlug returns the slug as it should be printed, given the canonical
// form and whatever the person typed. It is empty when the two match, which is
// what the database stores in that case.
func DisplaySlug(canonical, typed string) string {
	typed = strings.TrimSpace(typed)
	if typed == "" || typed == canonical {
		return ""
	}
	return typed
}

// ValidateCustomSlug reports why a user-chosen slug is unacceptable, or returns
// an empty string if it is fine. The message is shown directly to the user, so
// it explains rather than just refusing.
//
// It takes the slug as typed, capitals included, and every check that cares
// about identity rather than spelling is made against the canonical form.
func ValidateCustomSlug(s string) string {
	switch {
	case s == "":
		return ""
	case !customSlugRe.MatchString(s):
		return "A custom short link may only contain letters, digits, hyphens and underscores, " +
			"must start with a letter or digit, and must be between 2 and 64 characters long."
	case reserved[strings.ToLower(s)]:
		return "That name is reserved by the service itself. Please choose another."
	case allDigitsRe.MatchString(s):
		return "A custom short link cannot consist only of digits."
	}
	return ""
}
