package mcpoauth

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"regexp"
	"slices"
)

var scopedID = regexp.MustCompile(`^https://chatgpt\.com/oauth/([A-Za-z0-9_-]{1,128})/client\.json$`)

// Each accepted ChatGPT client has exactly one permitted redirect, even if
// its metadata document lists other URLs. Never fetch arbitrary client URLs.
func callbackFor(id string) string {
	if id == "https://chatgpt.com/oauth/client.json" {
		return "https://chatgpt.com/connector_platform_oauth_redirect"
	}
	if m := scopedID.FindStringSubmatch(id); m != nil {
		return "https://chatgpt.com/connector/oauth/" + m[1]
	}
	return ""
}

type metadata struct {
	ID        string   `json:"client_id"`
	Redirects []string `json:"redirect_uris"`
	Grants    []string `json:"grant_types"`
	Responses []string `json:"response_types"`
	Method    string   `json:"token_endpoint_auth_method"`
	Methods   []string `json:"token_endpoint_auth_methods_supported"`
}

func (s *server) readJSON(req *http.Request, target any) bool {
	req.Header.Set("Accept", "application/json")
	res, err := s.client.Do(req)
	if err != nil {
		return false
	}
	defer res.Body.Close()
	const limit = 32 << 10
	body, err := io.ReadAll(io.LimitReader(res.Body, limit+1))
	return res.StatusCode == http.StatusOK && err == nil && len(body) <= limit && json.Unmarshal(body, target) == nil
}

func (s *server) clientMetadata(ctx context.Context, id string) (metadata, bool) {
	var doc metadata
	redirect := callbackFor(id)
	if redirect == "" {
		return doc, false
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, id, nil)
	if err != nil || !s.readJSON(req, &doc) {
		return doc, false
	}
	public := slices.Contains(doc.Methods, "none") || (doc.Methods == nil && doc.Method == "none")
	return doc, public && doc.ID == id && slices.Contains(doc.Redirects, redirect) &&
		slices.Contains(doc.Grants, "authorization_code") && slices.Contains(doc.Responses, "code")
}
