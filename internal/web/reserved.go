package web

import (
	"context"
	"log/slog"
	"strings"
	"time"

	"github.com/tombreit/surl/internal/model"
)

// routePrefixes returns the fixed first path segment of every route: the names
// the mux itself owns at the root of the short domain.
func (a *App) routePrefixes() map[string]bool {
	out := make(map[string]bool)
	for _, rt := range a.routes() {
		pattern := rt.pattern
		if i := strings.IndexByte(pattern, ' '); i >= 0 {
			pattern = pattern[i+1:]
		}
		first, _, _ := strings.Cut(strings.TrimPrefix(pattern, "/"), "/")
		// The catch-all redirect and the bare root are not fixed names.
		if first == "" || strings.HasPrefix(first, "{") {
			continue
		}
		out[first] = true
	}
	return out
}

// reservedSlugsInUse finds existing links whose name the service has claimed
// for itself since they were made.
//
// Validation keeps a new link off a reserved name, but it only runs when a link
// is created. Reserving a word later does nothing to a link that already has
// it, and adding a route for that word would silently shadow a name that may be
// printed on a poster. shadowed are links a route already hides; atRisk are on
// a reserved name with no route yet, so they work today.
func (a *App) reservedSlugsInUse(ctx context.Context) (shadowed, atRisk []string, err error) {
	inUse, err := a.store.SlugsInUse(ctx, model.ReservedNames())
	if err != nil {
		return nil, nil, err
	}

	routes := a.routePrefixes()
	for _, slug := range inUse {
		if routes[slug] {
			shadowed = append(shadowed, slug)
		} else {
			atRisk = append(atRisk, slug)
		}
	}
	return shadowed, atRisk, nil
}

// CheckReservedSlugs logs every existing link that collides with a reserved
// name, once, at startup.
//
// It reports rather than refuses to start: one unreachable link is a problem
// to fix, while a service that will not start takes every other redirect down
// with it. A slug can never be renamed — that is the whole promise — so the fix
// is on the service's side: move the route, or take the word back out of
// the reserved list in model/slug.go.
func (a *App) CheckReservedSlugs(ctx context.Context) {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()

	shadowed, atRisk, err := a.reservedSlugsInUse(ctx)
	if err != nil {
		slog.Warn("could not check existing links against reserved names", "err", err)
		return
	}
	for _, slug := range shadowed {
		slog.Error("short link is unreachable: a route of this service owns its name",
			"slug", slug, "fix", "move the route, or drop the name from the reserved list in model/slug.go")
	}
	for _, slug := range atRisk {
		slog.Warn("short link uses a reserved name: it works today, but a route with this name would hide it",
			"slug", slug)
	}
}
