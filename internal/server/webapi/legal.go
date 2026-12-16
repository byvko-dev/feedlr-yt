package webapi

import (
	"errors"
	"io"
	"net/http"

	shared "github.com/cufee/feedlr-yt/internal/content"
	"go.laravel.com/web"
)

func legalRedirect(req *http.Request, via []*http.Request) error {
	if len(via) > 3 || req.URL.Scheme != "https" || req.URL.Host != "byvko-dev.github.io" {
		return errors.New("legal document redirect was rejected")
	}
	return nil
}

func (a *API) legal(r *web.Request) (*web.Response, error) {
	var location string
	switch r.PathValue("document") {
	case "privacy-policy":
		location = "https://byvko-dev.github.io/legal/privacy-policy"
	case "terms-of-service":
		location = "https://byvko-dev.github.io/legal/terms-of-service-partial"
	default:
		return nil, fail(404, "not_found", "This legal document does not exist")
	}
	res, err := a.documents.Stream(r, http.MethodGet, location)
	if err != nil {
		return nil, fail(502, "legal_unavailable", "This document could not be loaded. Please try again.")
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return nil, fail(502, "legal_unavailable", "This document could not be loaded. Please try again.")
	}
	const limit = 1 << 20
	content, err := io.ReadAll(io.LimitReader(res.Body, limit+1))
	if err != nil || len(content) > limit {
		return nil, fail(502, "legal_unavailable", "This document could not be loaded. Please try again.")
	}
	return web.JSON(map[string]string{"html": shared.SanitizePodcastHTML(string(content))}), nil
}
