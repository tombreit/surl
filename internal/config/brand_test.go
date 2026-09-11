package config

import (
	"encoding/base64"
	"os"
	"strings"
	"testing"
)

const wordmark = `<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 100 20"><text y="15">Example</text></svg>`

func TestBrandDefaults(t *testing.T) {
	b, err := loadBrand()
	if err != nil {
		t.Fatal(err)
	}
	if b.Name == "" {
		t.Error("there is no default product name")
	}
	if b.LogoDataURI != "" {
		t.Error("a logo appeared without one being configured")
	}
}

func TestBrandFromBase64(t *testing.T) {
	t.Setenv("SURL_BRAND_NAME", "Example Institute")
	t.Setenv("SURL_BRAND_LOGO", base64.StdEncoding.EncodeToString([]byte(wordmark)))

	b, err := loadBrand()
	if err != nil {
		t.Fatal(err)
	}
	if b.Name != "Example Institute" {
		t.Errorf("name = %q", b.Name)
	}
	if !strings.HasPrefix(b.LogoDataURI, "data:image/svg+xml;base64,") {
		t.Errorf("logo is not a data URI: %q", b.LogoDataURI)
	}
}

// TestBrandRejectsNonsenseAtStartup: a broken logo should stop the service,
// not render a broken image on every page.
func TestBrandRejectsNonsenseAtStartup(t *testing.T) {
	for _, tc := range []struct{ name, value string }{
		{"not base64", "this is not base64 !!"},
		{"base64 of something that is not an SVG", base64.StdEncoding.EncodeToString([]byte("\x89PNG\r\n"))},
		{"a path pasted by mistake", base64.StdEncoding.EncodeToString([]byte("/srv/logo.svg"))},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("SURL_BRAND_LOGO", tc.value)
			if _, err := loadBrand(); err == nil {
				t.Errorf("accepted %s", tc.name)
			}
		})
	}

	t.Run("too large", func(t *testing.T) {
		huge := "<svg>" + strings.Repeat("x", maxLogoBytes) + "</svg>"
		t.Setenv("SURL_BRAND_LOGO", base64.StdEncoding.EncodeToString([]byte(huge)))
		if _, err := loadBrand(); err == nil {
			t.Error("accepted a logo past the size limit")
		}
	})
}

// TestBrandDarkLogo: a mark in a single dark colour disappears on a dark
// background, so a second one can be supplied for that case.
func TestBrandDarkLogo(t *testing.T) {
	dark := strings.Replace(wordmark, "<text", `<text fill="#fff"`, 1)
	t.Setenv("SURL_BRAND_LOGO", base64.StdEncoding.EncodeToString([]byte(wordmark)))
	t.Setenv("SURL_BRAND_LOGO_DARK", base64.StdEncoding.EncodeToString([]byte(dark)))

	b, err := loadBrand()
	if err != nil {
		t.Fatal(err)
	}
	if b.LogoDataURI == "" || b.LogoDarkDataURI == "" {
		t.Fatal("both logos should be present")
	}
	if b.LogoDataURI == b.LogoDarkDataURI {
		t.Error("the two variants are identical; the dark logo was not read")
	}
}

// TestBrandDarkLogoWithoutLight is a configuration that would show nothing at
// all in light mode, so it is refused rather than left to be discovered.
func TestBrandDarkLogoWithoutLight(t *testing.T) {
	t.Setenv("SURL_BRAND_LOGO_DARK", base64.StdEncoding.EncodeToString([]byte(wordmark)))

	if _, err := loadBrand(); err == nil {
		t.Error("a dark logo without a light one was accepted")
	}
}

// TestBrandContactAndTagline covers the rest of what an installation can set.
func TestBrandContactAndTagline(t *testing.T) {
	t.Setenv("SURL_BRAND_TAGLINE", "Links for the library")
	t.Setenv("SURL_CONTACT_EMAIL", "web@example.com")

	b, err := loadBrand()
	if err != nil {
		t.Fatal(err)
	}
	if b.Tagline != "Links for the library" || b.ContactEmail != "web@example.com" {
		t.Errorf("got %+v", b)
	}

	// The tagline has a default because a page with no explanation on it is
	// worse than a generic one.
	os.Unsetenv("SURL_BRAND_TAGLINE")
	b, _ = loadBrand()
	if b.Tagline == "" {
		t.Error("there is no default tagline")
	}
}

// TestQRGeneratorConfig: optional, and nonsense is refused at startup.
func TestQRGeneratorConfig(t *testing.T) {
	for _, tc := range []struct {
		value string
		ok    bool
	}{
		{"", true},
		{"https://qr.example.org/generate", true},
		{"http://127.0.0.1:8000/qrcode-generator.html?url={url}", true},
		{"https://qr.example.org/make/{url}/png", true},
		{"javascript:alert(1)", false},
		{"qr.example.org/make?u={url}", false}, // no scheme
		{"https://", false},                    // no host
		{"https://{url}", false},               // the link is not a host
		{"{url}", false},                       // nothing but the link
	} {
		t.Setenv("SURL_QR_GENERATOR_URL", tc.value)
		_, err := loadBrand()
		if (err == nil) != tc.ok {
			t.Errorf("SURL_QR_GENERATOR_URL=%q gave err=%v, want ok=%v", tc.value, err, tc.ok)
		}
	}
}

// TestLegalPageURLs: optional, and only ever an absolute http(s) address.
func TestLegalPageURLs(t *testing.T) {
	for _, name := range []string{"SURL_PRIVACY_URL", "SURL_IMPRINT_URL"} {
		for _, tc := range []struct {
			value string
			ok    bool
		}{
			{"", true},
			{"https://www.example.org/legal", true},
			{"javascript:alert(1)", false},
			{"www.example.org/legal", false}, // no scheme
			{"https://", false},              // no host
		} {
			t.Setenv(name, tc.value)
			_, err := loadBrand()
			if (err == nil) != tc.ok {
				t.Errorf("%s=%q gave err=%v, want ok=%v", name, tc.value, err, tc.ok)
			}
		}
		t.Setenv(name, "")
	}

	t.Setenv("SURL_PRIVACY_URL", "https://www.example.org/privacy")
	t.Setenv("SURL_IMPRINT_URL", "https://www.example.org/imprint")
	b, err := loadBrand()
	if err != nil {
		t.Fatal(err)
	}
	if b.PrivacyURL != "https://www.example.org/privacy" || b.ImprintURL != "https://www.example.org/imprint" {
		t.Errorf("got privacy %q, imprint %q", b.PrivacyURL, b.ImprintURL)
	}
}

func TestQRGeneratorFor(t *testing.T) {
	for _, tc := range []struct {
		name, generator, short, want string
	}{
		{"not configured", "",
			"https://s.example.org/abc", ""},
		{"no placeholder: linked as given", "https://qr.example.org/",
			"https://s.example.org/abc", "https://qr.example.org/"},
		{"the example from the request: readable in a query",
			"http://127.0.0.1:8000/qrcode-generator.html?url={url}",
			"https://google.de",
			"http://127.0.0.1:8000/qrcode-generator.html?url=https://google.de"},
		{"in the middle of a query, with a port",
			"https://qr.example.org/g?data={url}&size=1000",
			"http://127.0.0.1:8080/AnnualReport",
			"https://qr.example.org/g?data=http://127.0.0.1:8080/AnnualReport&size=1000"},
		{"in the fragment", "https://qr.example.org/#url={url}",
			"https://s.example.org/abc", "https://qr.example.org/#url=https://s.example.org/abc"},
		{"in the path, a slash is encoded so it cannot split the segment",
			"https://qr.example.org/make/{url}/png",
			"https://s.example.org/abc", "https://qr.example.org/make/https:%2F%2Fs.example.org%2Fabc/png"},
		{"characters that are query structure are still encoded",
			"https://qr.example.org/?url={url}",
			"https://s.example.org/a&b=c+d#e%f",
			"https://qr.example.org/?url=https://s.example.org/a%26b%3Dc%2Bd%23e%25f"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b := Brand{QRGeneratorURL: tc.generator}
			if got := b.QRGeneratorFor(tc.short); got != tc.want {
				t.Errorf("got\n  %s\nwant\n  %s", got, tc.want)
			}
		})
	}
}
