// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package forgejo

import (
	"context"
	"net/http"
	"net/url"
	"strings"

	"github.com/bborbe/errors"
)

// Config is the Forgejo polling configuration.
type Config struct {
	// BaseURL is the forge's base URL, e.g. https://forgejo.seibert.tools.
	// Requests go to BaseURL + "/api/v1/...", and the PR URL an emitted task
	// carries is BaseURL + "/{owner}/{repo}/pulls/{n}".
	BaseURL string
	// Token is a Forgejo access token, sent as `Authorization: token <token>`.
	Token string
	// Repos are the `owner/repo` pairs this client polls. They are the scope:
	// Forgejo has no cross-repo PR search.
	Repos []string
	// HTTPClient is the client every request uses. Nil means a default client
	// with a bounded timeout.
	HTTPClient *http.Client
}

// ParseConfig reads the three FORGEJO_* values into a Config.
//
// enabled=false is returned when none of them is set — the default deployment,
// where Forgejo polling is off and the GitHub behaviour is unchanged. A partial
// configuration is an error rather than a silent half-start: repos with no
// token would 401 on every cycle, and a token with no repos would poll nothing
// while looking healthy.
func ParseConfig(
	ctx context.Context,
	rawBaseURL, rawToken, rawRepos string,
) (Config, bool, error) {
	baseURL := strings.TrimSuffix(strings.TrimSpace(rawBaseURL), "/")
	token := strings.TrimSpace(rawToken)
	rawReposList := splitList(rawRepos)
	if baseURL == "" && token == "" && len(rawReposList) == 0 {
		return Config{}, false, nil
	}
	var missing []string
	if baseURL == "" {
		missing = append(missing, "FORGEJO_API_BASE_URL")
	}
	if token == "" {
		missing = append(missing, "FORGEJO_TOKEN")
	}
	if len(rawReposList) == 0 {
		missing = append(missing, "FORGEJO_REPOS")
	}
	if len(missing) > 0 {
		return Config{}, false, errors.Errorf(
			ctx,
			"forgejo: incomplete configuration — missing %v; set all of FORGEJO_API_BASE_URL, FORGEJO_TOKEN and FORGEJO_REPOS, or none",
			missing,
		)
	}
	u, err := url.Parse(baseURL)
	if err != nil || u.Host == "" || (u.Scheme != "https" && u.Scheme != "http") {
		return Config{}, false, errors.Errorf(
			ctx,
			"forgejo: FORGEJO_API_BASE_URL %q must be an absolute http(s) URL",
			baseURL,
		)
	}
	return Config{BaseURL: baseURL, Token: token, Repos: rawReposList}, true, nil
}

// splitList splits a comma-separated value, trimming whitespace and dropping
// empty entries.
func splitList(raw string) []string {
	var out []string
	for _, entry := range strings.Split(raw, ",") {
		entry = strings.TrimSpace(entry)
		if entry != "" {
			out = append(out, entry)
		}
	}
	return out
}
