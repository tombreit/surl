package web

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"net/http"
	"strings"

	qr "github.com/piglig/go-qr"
)

// qrSVG renders a QR code for text as an SVG document.
//
// SVG rather than PNG is deliberate: it scales to any size a poster or slide
// needs without going blurry, it costs no image-encoding dependency, and
// WithOptimalSVG collapses the modules into a single <path> so the result stays
// small. Medium error correction tolerates a printed code being scuffed or
// partly covered.
func qrSVG(text string) ([]byte, error) {
	code, err := qr.EncodeText(text, qr.Medium)
	if err != nil {
		return nil, fmt.Errorf("encode QR for %q: %w", text, err)
	}
	// scale 8, quiet-zone border 4 modules, as the QR specification requires.
	cfg := qr.NewQrCodeImgConfig(8, 4, qr.WithOptimalSVG())
	return code.ToSVGBytes(cfg)
}

// serveQR writes an SVG QR code with caching headers.
//
// The endpoint is public: it encodes nothing but the public short URL, which
// anyone holding the short link already has. Keeping it out of the gated
// backend means a QR image can be embedded in a web page or handed to a
// designer without a login.
func serveQR(w http.ResponseWriter, r *http.Request, text string) {
	svg, err := qrSVG(text)
	if err != nil {
		http.Error(w, "could not render QR code", http.StatusInternalServerError)
		return
	}

	sum := sha256.Sum256(svg)
	etag := `"` + hex.EncodeToString(sum[:8]) + `"`

	// The QR only changes if the short URL changes, which it never does.
	if match := r.Header.Get("If-None-Match"); match != "" && strings.Contains(match, etag) {
		w.WriteHeader(http.StatusNotModified)
		return
	}

	w.Header().Set("Content-Type", "image/svg+xml; charset=utf-8")
	w.Header().Set("ETag", etag)
	w.Header().Set("Cache-Control", "public, max-age=86400")
	w.Write(svg)
}
