package web

import (
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strings"

	"minicdn/internal/store"
)

type purgeForm struct {
	Kind    string
	Pattern string
	Error   string
}

// purgePattern turns what the user typed into the path (plus query) that
// edges match against. Pasting a full URL is the natural thing to do, so we
// accept one as long as its host belongs to the zone, with or without the
// scheme ("cdn.example.com/img/a.png"). The store validates the result.
func purgePattern(z store.Zone, kind store.PurgeKind, input string) (string, error) {
	if kind == store.PurgeAll {
		return "", nil
	}
	input = strings.TrimSpace(input)
	if input == "" {
		return "", patternError("is required, e.g. /img/logo.png")
	}
	if strings.HasPrefix(input, "/") {
		// A fragment never reaches the server, so it cannot be cached.
		path, _, _ := strings.Cut(input, "#")
		return path, nil
	}

	lower := strings.ToLower(input)
	if !strings.HasPrefix(lower, "http://") && !strings.HasPrefix(lower, "https://") {
		input = "http://" + input
	}
	u, err := url.Parse(input)
	if err != nil || !strings.Contains(u.Host, ".") {
		return "", patternError("must start with / or be a URL on one of this zone's hostnames")
	}
	host := strings.ToLower(u.Hostname())
	if !slices.Contains(z.Hostnames, host) {
		return "", patternError(fmt.Sprintf("is on %s, which is not a hostname of this zone", host))
	}
	path := u.EscapedPath()
	if path == "" {
		path = "/"
	}
	if u.RawQuery != "" || u.ForceQuery {
		path += "?" + u.RawQuery
	}
	return path, nil
}

func patternError(msg string) error {
	return store.ValidationErrors{{Field: "pattern", Msg: msg}}
}

// purge validates and logs a purge; shared by the UI and the API.
func (s *Server) purge(r *http.Request, z store.Zone, kind store.PurgeKind, input string) (store.Purge, error) {
	pattern, err := purgePattern(z, kind, input)
	if err != nil {
		return store.Purge{}, err
	}
	p, err := s.store.CreatePurge(r.Context(), z.ID, kind, pattern)
	if err != nil {
		return store.Purge{}, err
	}
	s.log.Info("purge queued", "zone", z.Name, "id", p.ID, "kind", p.Kind, "pattern", p.Pattern)
	return p, nil
}

func (s *Server) handlePurge(w http.ResponseWriter, r *http.Request) {
	z, ok := s.zoneFromPath(w, r)
	if !ok {
		return
	}
	pf := purgeForm{Kind: r.PostFormValue("kind"), Pattern: r.PostFormValue("pattern")}
	p, err := s.purge(r, z, store.PurgeKind(pf.Kind), pf.Pattern)
	var verrs store.ValidationErrors
	switch {
	case err == nil:
		http.Redirect(w, r, fmt.Sprintf("/zones/%d?purged=%d#purge", z.ID, p.ID), http.StatusSeeOther)
	case errors.As(err, &verrs):
		label := "Path"
		if verrs[0].Field == "kind" {
			label = "Purge type"
		}
		pf.Error = sentence(label, verrs[0].Msg)
		s.renderZone(w, r, http.StatusUnprocessableEntity, z, pf)
	case errors.Is(err, store.ErrNotFound):
		http.NotFound(w, r) // deleted in the meantime
	default:
		s.serverError(w, r, err)
	}
}
