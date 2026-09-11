package config

import (
	"encoding/base64"
	"fmt"
	"net/url"
	"os"
	"strings"
)

// maxLogoBytes is a sanity bound, not a design target. A wordmark that does not
// fit in a quarter of a megabyte is not an SVG, it is a mistake.
const maxLogoBytes = 256 * 1024

// Brand is what an institution can put its own name and mark on.
//
// Deliberately small: this is a short-link service, not a theming engine. The
// colours, layout and typography are the product; the name and the logo are
// yours.
type Brand struct {
	Name string

	// Tagline says what this installation is for, under the name on every
	// page. People use a short-link service a few times a year; someone
	// arriving on a 410 page months later should be able to tell what service
	// told them that.
	Tagline string

	// ContactEmail is who to write to, shown in the footer. Empty leaves it out.
	ContactEmail string

	// LogoDataURI is a complete data: URI, or empty to show the name instead.
	//
	// Rendered through <img src="…">, which is what makes accepting an
	// arbitrary SVG safe: browsers do not run scripts in an SVG loaded as an
	// image, and the Content-Security-Policy allows data: for images only.
	LogoDataURI string

	// QRGeneratorURL points at an external QR-code generator, offered beside
	// the plain SVG this service draws. Empty leaves it out.
	//
	// The built-in code is a correct QR code and nothing more: no logo in the
	// middle, no colour, no choice of error-correction level or file format.
	// An institution that has a house generator producing print-ready marks
	// should be able to send people there rather than have this service grow
	// into one.
	//
	// A "{url}" in the value is replaced with the short link, so the generator
	// opens with the address already filled in:
	//
	//	http://127.0.0.1:8000/qrcode-generator.html?url={url}
	//	→ http://127.0.0.1:8000/qrcode-generator.html?url=https://s.example.org/abc
	//
	// It can sit anywhere — a query value, the fragment, a path segment — and
	// is escaped to suit where it is; see QRGeneratorFor. Without it the
	// generator is linked exactly as configured.
	QRGeneratorURL string

	// LogoDarkDataURI is used when the reader prefers a dark colour scheme.
	//
	// Most institutional marks are a single dark colour and disappear against
	// a dark background. Optional: without it the one logo is used for both,
	// which is right for a mark that already works either way.
	LogoDarkDataURI string

	// PrivacyURL and ImprintURL link the institution's privacy notice and
	// imprint from the footer of every page, the public 404 and 410 pages
	// included. Both are optional. Where they are required — an imprint under
	// §5 DDG in Germany, a notice under Art. 13 GDPR for the people who sign
	// in — they almost always exist on the main website already, so this
	// links to them rather than hosting a copy.
	PrivacyURL string
	ImprintURL string
}

func loadBrand() (Brand, error) {
	b := Brand{
		Name:           env("SURL_BRAND_NAME", "SURL"),
		Tagline:        env("SURL_BRAND_TAGLINE", "Short, durable links for long web addresses"),
		ContactEmail:   strings.TrimSpace(os.Getenv("SURL_CONTACT_EMAIL")),
		QRGeneratorURL: strings.TrimSpace(os.Getenv("SURL_QR_GENERATOR_URL")),
		PrivacyURL:     strings.TrimSpace(os.Getenv("SURL_PRIVACY_URL")),
		ImprintURL:     strings.TrimSpace(os.Getenv("SURL_IMPRINT_URL")),
	}

	if err := validateQRGenerator(b.QRGeneratorURL); err != nil {
		return b, err
	}
	if err := validateHTTPURL("SURL_PRIVACY_URL", b.PrivacyURL); err != nil {
		return b, err
	}
	if err := validateHTTPURL("SURL_IMPRINT_URL", b.ImprintURL); err != nil {
		return b, err
	}

	var err error
	if b.LogoDataURI, err = loadLogo("SURL_BRAND_LOGO"); err != nil {
		return b, err
	}
	if b.LogoDarkDataURI, err = loadLogo("SURL_BRAND_LOGO_DARK"); err != nil {
		return b, err
	}
	if b.LogoDataURI == "" && b.LogoDarkDataURI != "" {
		return b, fmt.Errorf("SURL_BRAND_LOGO_DARK is set without a light logo; set SURL_BRAND_LOGO too")
	}
	return b, nil
}

// loadLogo reads one logo: an SVG, base64-encoded, in the named variable.
//
// A value rather than a path, so the whole configuration is the environment
// and nothing has to be mounted beside the binary for it.
func loadLogo(name string) (string, error) {
	encoded := strings.TrimSpace(os.Getenv(name))
	if encoded == "" {
		return "", nil
	}

	svg, err := base64.StdEncoding.DecodeString(encoded)
	if err != nil {
		return "", fmt.Errorf("%s is not valid base64: %w", name, err)
	}
	if len(svg) > maxLogoBytes {
		return "", fmt.Errorf("%s is %d bytes; the limit is %d", name, len(svg), maxLogoBytes)
	}
	// Catch a PNG, a path pasted by mistake, or base64 of the wrong thing —
	// at startup, rather than as a broken image on every page.
	if !strings.Contains(strings.ToLower(string(svg)), "<svg") {
		return "", fmt.Errorf("%s does not contain an <svg> element; "+
			"it must be an SVG, base64-encoded", name)
	}

	return "data:image/svg+xml;base64," + base64.StdEncoding.EncodeToString(svg), nil
}

// validateQRGenerator checks SURL_QR_GENERATOR_URL.
//
// The placeholder is not valid in a URL, so it goes before checking. What is
// left must still be a complete address on its own: "https://{url}" is not.
func validateQRGenerator(raw string) error {
	if raw == "" {
		return nil
	}
	stripped := strings.ReplaceAll(raw, qrURLPlaceholder, "")
	if stripped == "" {
		return fmt.Errorf("SURL_QR_GENERATOR_URL must be an http:// or https:// address, got %q", raw)
	}
	return validateHTTPURL("SURL_QR_GENERATOR_URL", stripped)
}

// validateHTTPURL refuses anything that is not an absolute http(s) URL. An
// empty value is fine: it leaves the setting out.
//
// Checked at startup rather than left to the template: html/template would
// silently blank a javascript: URL, leaving a dead link on every page and no
// clue why. This is operator configuration, but an operator who pastes the
// wrong thing deserves to be told at once.
func validateHTTPURL(name, raw string) error {
	if raw == "" {
		return nil
	}
	u, err := url.Parse(raw)
	if err != nil {
		return fmt.Errorf("%s is not a valid URL: %w", name, err)
	}
	switch strings.ToLower(u.Scheme) {
	case "http", "https":
	default:
		return fmt.Errorf("%s must be an http:// or https:// address, got %q", name, raw)
	}
	if u.Host == "" {
		return fmt.Errorf("%s is missing a host name, got %q", name, raw)
	}
	return nil
}

// qrURLPlaceholder is what an operator writes in SURL_QR_GENERATOR_URL where
// the short link should go.
const qrURLPlaceholder = "{url}"

// QRGeneratorFor returns the external generator's address for one short link,
// or an empty string when no generator is configured.
//
// How the link is written depends on where the placeholder sits. In the query
// or the fragment, ":" and "/" are ordinary characters, so the link goes in
// readably — ?url=https://s.example.org/abc — with only the characters that
// would change what the query means encoded. In the path a "/" would split
// the segment, so there the link is encoded in full.
func (b Brand) QRGeneratorFor(shortURL string) string {
	if b.QRGeneratorURL == "" {
		return ""
	}
	path, rest := b.QRGeneratorURL, ""
	if i := strings.IndexAny(path, "?#"); i >= 0 {
		path, rest = path[:i], path[i:]
	}
	return strings.ReplaceAll(path, qrURLPlaceholder, url.PathEscape(shortURL)) +
		strings.ReplaceAll(rest, qrURLPlaceholder, queryValueEscape(shortURL))
}

// queryValueEscape percent-encodes s for use as a query value, leaving ":",
// "/" and "@" as they are.
//
// RFC 3986 allows all three in a query, and a parser decodes the result to
// the same value as url.QueryEscape's. What still has to be encoded is what a
// query parser would read as structure — "&" and "=" as separators, "+" as a
// space, "#" as the end of the query, "%" as the start of an escape — along
// with anything outside the unreserved set.
func queryValueEscape(s string) string {
	var out strings.Builder
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch {
		case 'a' <= c && c <= 'z', 'A' <= c && c <= 'Z', '0' <= c && c <= '9',
			strings.IndexByte("-._~:/@", c) >= 0:
			out.WriteByte(c)
		default:
			fmt.Fprintf(&out, "%%%02X", c)
		}
	}
	return out.String()
}
