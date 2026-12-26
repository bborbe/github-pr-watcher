// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

// Package forgejo is the Forgejo (Gitea-compatible) PR source for the
// watcher. It implements the same pkg.GitHubClient interface the GitHub
// client implements, backed by the Forgejo REST API v1, so the poll loop, the
// filter chain, the trust gate and the publisher run unchanged against a
// Forgejo repo — only the transport differs.
//
// The operations that exist to mutate GitHub — auto-merge arming, branch
// updates, closing a superseded PR, commit statuses, reviews — return
// ErrNotSupported. They belong to the GitHub-only side-effect paths, which the
// Forgejo watcher is wired without (empty override label, empty auto-merge
// label, empty mechanical-override author list), so reaching one is a wiring
// bug rather than a routine call.
package forgejo

import (
	"bytes"
	"context"
	"encoding/json"
	stderrors "errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/bborbe/errors"
	"github.com/bborbe/github-pr-watcher/pkg"
	"github.com/bborbe/github-pr-watcher/pkg/reviewignore"
	libtime "github.com/bborbe/time"
	"github.com/golang/glog"

	"github.com/bborbe/maintainer/maintainerconfig"
)

const (
	// prPageLimit is the page size for every paginated Forgejo list call.
	prPageLimit = 50
	// maxPRPages bounds the pagination loop so a server that keeps answering
	// full pages cannot stall a poll cycle.
	maxPRPages = 40
	// defaultHTTPTimeout bounds a single Forgejo request.
	defaultHTTPTimeout = 30 * time.Second
	// errorBodyLimit caps how much of a non-2xx body is quoted in an error.
	errorBodyLimit = 256
)

// ErrNotSupported marks an operation that exists only on GitHub. The Forgejo
// watcher is wired without the paths that call them, so an error is the honest
// answer — a silent nil would let a side-effect path believe it acted.
var ErrNotSupported = stderrors.New("operation is not supported by the forgejo client")

// repoRef is one `owner/repo` pair this client polls.
type repoRef struct {
	owner string
	name  string
}

// client implements pkg.GitHubClient against the Forgejo REST API v1.
type client struct {
	baseURL    string
	host       string
	token      string
	repos      []repoRef
	httpClient *http.Client
}

// NewClient returns a pkg.GitHubClient backed by the Forgejo API at cfg.BaseURL,
// polling exactly cfg.Repos. scope arguments are ignored: the watcher's GitHub
// scope is a user/org, while Forgejo has no cross-repo PR search, so the repo
// list from FORGEJO_REPOS is the scope.
func NewClient(ctx context.Context, cfg Config) (pkg.GitHubClient, error) {
	baseURL := strings.TrimSuffix(strings.TrimSpace(cfg.BaseURL), "/")
	u, err := url.Parse(baseURL)
	if err != nil || u.Host == "" {
		return nil, errors.Errorf(ctx, "forgejo: invalid base URL %q", cfg.BaseURL)
	}
	if strings.TrimSpace(cfg.Token) == "" {
		return nil, errors.Errorf(ctx, "forgejo: FORGEJO_TOKEN is empty")
	}
	repos, err := parseRepos(ctx, cfg.Repos)
	if err != nil {
		return nil, err
	}
	if len(repos) == 0 {
		return nil, errors.Errorf(ctx, "forgejo: FORGEJO_REPOS names no repo")
	}
	httpClient := cfg.HTTPClient
	if httpClient == nil {
		httpClient = &http.Client{Timeout: defaultHTTPTimeout}
	}
	return &client{
		baseURL:    baseURL,
		host:       u.Host,
		token:      cfg.Token,
		repos:      repos,
		httpClient: httpClient,
	}, nil
}

// parseRepos validates a list of `owner/repo` pairs.
func parseRepos(ctx context.Context, raw []string) ([]repoRef, error) {
	repos := make([]repoRef, 0, len(raw))
	for _, entry := range raw {
		entry = strings.TrimSpace(entry)
		if entry == "" {
			continue
		}
		parts := strings.Split(entry, "/")
		if len(parts) != 2 || parts[0] == "" || parts[1] == "" {
			return nil, errors.Errorf(ctx, "forgejo: repo %q must be owner/repo", entry)
		}
		repos = append(repos, repoRef{owner: parts[0], name: parts[1]})
	}
	return repos, nil
}

// PRURL is the browsable URL of one PR on this forge. It is the URL the
// emitted task carries: prurl.ParsePRURL routes `https://{host}/{owner}/{repo}/pulls/{n}`
// to PlatformForgejo, which is what sends the review to the Forgejo poster.
func (c *client) PRURL(owner, repo string, number int) string {
	return fmt.Sprintf("%s/%s/%s/pulls/%d", c.baseURL, owner, repo, number)
}

// SearchPRs returns the open PRs updated at or after since, across every
// configured repo.
//
// Forgejo has no cross-repo PR search, so this reads each repo's open-PR list
// and filters client-side. All pages of every repo are fetched within the one
// call and the result reports HasNextPage=false: the watcher's page protocol
// is per-call, and a per-repo page N is not a page of the aggregate. The
// alternative — one aggregate page per poll — would either skip PRs or need
// per-repo page cursors the interface does not carry.
func (c *client) SearchPRs(
	ctx context.Context,
	_ string,
	since libtime.DateTime,
	page int,
) (pkg.SearchResult, error) {
	return c.searchPRs(ctx, page, func(pr pkg.PullRequest) bool {
		return !pr.UpdatedAt.Before(since)
	})
}

// SearchLabeledPRs returns every open PR carrying label, with no updated
// bound. The label is matched client-side against the PR's label names.
func (c *client) SearchLabeledPRs(
	ctx context.Context,
	_ string,
	label string,
	page int,
) (pkg.SearchResult, error) {
	return c.searchPRs(ctx, page, func(pr pkg.PullRequest) bool {
		for _, name := range pr.Labels {
			if name == label {
				return true
			}
		}
		return false
	})
}

// SearchOpenPRs returns every open PR in every configured repo, with no
// updated bound.
func (c *client) SearchOpenPRs(
	ctx context.Context,
	_ string,
	page int,
) (pkg.SearchResult, error) {
	return c.searchPRs(ctx, page, func(pkg.PullRequest) bool { return true })
}

// searchPRs is the shared body of the three searches. keep decides whether a
// PR belongs in the result. Pages above the first return an empty result: the
// aggregate was already complete on page 1 (see SearchPRs).
func (c *client) searchPRs(
	ctx context.Context,
	page int,
	keep func(pkg.PullRequest) bool,
) (pkg.SearchResult, error) {
	if page > 1 {
		return pkg.SearchResult{}, nil
	}
	prs := make([]pkg.PullRequest, 0, len(c.repos))
	for _, repo := range c.repos {
		listed, err := c.listOpenPRs(ctx, repo)
		if err != nil {
			return pkg.SearchResult{}, err
		}
		for _, pr := range listed {
			if keep(pr) {
				prs = append(prs, pr)
			}
		}
	}
	return pkg.SearchResult{PullRequests: prs}, nil
}

// listOpenPRs reads every page of one repo's open PRs.
//
// sort=recentupdate is the Forgejo spelling of "most recently updated first";
// the API validates the value against a fixed set that has no `updated` member,
// so `sort=updated` is rejected with 400. `direction` is not a parameter of this
// endpoint at all. Neither matters to the result — the caller filters by
// updated-at — but the query must be one the server accepts.
func (c *client) listOpenPRs(ctx context.Context, repo repoRef) ([]pkg.PullRequest, error) {
	var prs []pkg.PullRequest
	for page := 1; page <= maxPRPages; page++ {
		select {
		case <-ctx.Done():
			return nil, errors.Wrapf(ctx, ctx.Err(), "list forgejo prs %s", repo)
		default:
		}
		path := fmt.Sprintf(
			"/api/v1/repos/%s/%s/pulls?state=open&sort=recentupdate&page=%d&limit=%d",
			url.PathEscape(repo.owner),
			url.PathEscape(repo.name),
			page,
			prPageLimit,
		)
		var listed []apiPullRequest
		if err := c.get(ctx, path, &listed); err != nil {
			return nil, errors.Wrapf(ctx, err, "list forgejo prs %s", repo)
		}
		for _, apiPR := range listed {
			prs = append(prs, c.pullRequest(repo, apiPR))
		}
		if len(listed) < prPageLimit {
			break
		}
	}
	return prs, nil
}

// pullRequest maps one API PR onto the watcher's view of it. HeadSHA is
// deliberately empty: the interface's contract is that a search result carries
// no SHA and the caller fetches details, and the poll loop never reads it.
func (c *client) pullRequest(repo repoRef, apiPR apiPullRequest) pkg.PullRequest {
	return pkg.PullRequest{
		GlobalID:    apiPR.ID,
		Number:      apiPR.Number,
		Owner:       repo.owner,
		Repo:        repo.name,
		Title:       apiPR.Title,
		HTMLURL:     c.PRURL(repo.owner, repo.name, apiPR.Number),
		HeadSHA:     "",
		AuthorLogin: apiPR.userLogin(),
		IsDraft:     apiPR.Draft,
		UpdatedAt:   libtime.DateTime(apiPR.UpdatedAt),
		Labels:      apiPR.labelNames(),
		Host:        c.host,
	}
}

// GetPRDetails fetches the head SHA, clone URL, refs and size of one PR.
//
// MergeableState is always empty. Forgejo reports only a boolean `mergeable`,
// which is false both for a conflicting PR and for one whose mergeability has
// not been computed — mapping it to `dirty` would let the GitHub-only
// update-branch and supersede paths act on a wrong reading. Those paths are
// not wired for Forgejo, and an empty state is what keeps them inert.
func (c *client) GetPRDetails(
	ctx context.Context,
	owner, repo string,
	number int,
) (pkg.PRDetails, error) {
	var apiPR apiPullRequest
	path := fmt.Sprintf(
		"/api/v1/repos/%s/%s/pulls/%d",
		url.PathEscape(owner),
		url.PathEscape(repo),
		number,
	)
	if err := c.get(ctx, path, &apiPR); err != nil {
		return pkg.PRDetails{}, errors.Wrapf(
			ctx,
			err,
			"get forgejo pr %s/%s#%d",
			owner,
			repo,
			number,
		)
	}
	return pkg.PRDetails{
		HeadSHA:          apiPR.headSHA(),
		CloneURL:         apiPR.baseCloneURL(),
		BaseRef:          apiPR.baseRef(),
		HeadRef:          apiPR.headRef(),
		HeadRepoFullName: apiPR.headRepoFullName(),
		BaseRepoFullName: apiPR.baseRepoFullName(),
		AuthorLogin:      apiPR.userLogin(),
		Title:            apiPR.Title,
		IsDraft:          apiPR.Draft,
		UpdatedAt:        libtime.DateTime(apiPR.UpdatedAt),
		Labels:           apiPR.labelNames(),
		Additions:        apiPR.Additions,
		ChangedFiles:     apiPR.ChangedFiles,
		MergeableState:   "",
	}, nil
}

// ListReviews returns every review on the PR, paginated to exhaustion.
//
// Forgejo's review states are mapped onto the GitHub vocabulary the rest of
// the watcher speaks — notably REQUEST_CHANGES onto CHANGES_REQUESTED — because
// the review-verdict logic compares against those values.
func (c *client) ListReviews(
	ctx context.Context,
	owner, repo string,
	number int,
) ([]pkg.Review, error) {
	var reviews []pkg.Review
	for page := 1; page <= maxPRPages; page++ {
		select {
		case <-ctx.Done():
			return nil, errors.Wrapf(
				ctx,
				ctx.Err(),
				"list forgejo reviews %s/%s#%d",
				owner,
				repo,
				number,
			)
		default:
		}
		path := fmt.Sprintf(
			"/api/v1/repos/%s/%s/pulls/%d/reviews?page=%d&limit=%d",
			url.PathEscape(owner),
			url.PathEscape(repo),
			number,
			page,
			prPageLimit,
		)
		var listed []apiReview
		if err := c.get(ctx, path, &listed); err != nil {
			return nil, errors.Wrapf(ctx, err, "list forgejo reviews %s/%s#%d", owner, repo, number)
		}
		for _, review := range listed {
			reviews = append(reviews, pkg.Review{
				ID:          review.ID,
				AuthorLogin: review.userLogin(),
				CommitID:    review.CommitID,
				Body:        review.Body,
				State:       review.pkgState(),
			})
		}
		if len(listed) < prPageLimit {
			break
		}
	}
	return reviews, nil
}

// ListPRFiles returns the PR's changed files.
//
// Forgejo's file list carries no patch, so PRFile.Patch is always empty. Every
// consumer of the patch is the mechanical-triviality classifier, which is
// GitHub-only (its paths are wired off for the Forgejo watcher); the size gate
// reads only Filename and Additions, and both are present.
func (c *client) ListPRFiles(
	ctx context.Context,
	owner, repo string,
	number int,
) ([]pkg.PRFile, error) {
	var files []pkg.PRFile
	for page := 1; page <= maxPRPages; page++ {
		select {
		case <-ctx.Done():
			return nil, errors.Wrapf(
				ctx,
				ctx.Err(),
				"list forgejo pr files %s/%s#%d",
				owner,
				repo,
				number,
			)
		default:
		}
		path := fmt.Sprintf(
			"/api/v1/repos/%s/%s/pulls/%d/files?page=%d&limit=%d",
			url.PathEscape(owner),
			url.PathEscape(repo),
			number,
			page,
			prPageLimit,
		)
		var listed []apiChangedFile
		if err := c.get(ctx, path, &listed); err != nil {
			return nil, errors.Wrapf(
				ctx,
				err,
				"list forgejo pr files %s/%s#%d",
				owner,
				repo,
				number,
			)
		}
		for _, file := range listed {
			files = append(files, pkg.PRFile{
				Filename:  file.Filename,
				Patch:     "",
				Additions: file.Additions,
			})
		}
		if len(listed) < prPageLimit {
			break
		}
	}
	return files, nil
}

// GetCommitState returns the combined commit-status state of ref as
// "success", "pending" or "failure". Forgejo reports `error` as a fourth
// state, which is mapped to failure — a red status must never read green.
//
// A ref with no status at all answers 404; that is reported as "pending", the
// direction that never claims a check passed.
func (c *client) GetCommitState(
	ctx context.Context,
	owner, repo, ref string,
) (string, error) {
	path := fmt.Sprintf(
		"/api/v1/repos/%s/%s/commits/%s/status",
		url.PathEscape(owner),
		url.PathEscape(repo),
		url.PathEscape(ref),
	)
	var status apiCombinedStatus
	statusCode, err := c.getStatus(ctx, path, &status)
	if err != nil {
		return "", errors.Wrapf(ctx, err, "get forgejo commit status %s/%s@%s", owner, repo, ref)
	}
	if statusCode == http.StatusNotFound {
		glog.V(2).
			Infof("forgejo commit status not found %s/%s@%s, reporting pending", owner, repo, ref)
		return "pending", nil
	}
	switch status.State {
	case "success":
		return "success", nil
	case "failure", "error":
		return "failure", nil
	default:
		return "pending", nil
	}
}

// GetMaintainerConfig fetches and parses the repo's `.maintainer.yaml`. An
// absent file returns the zero-value config with a nil error, matching the
// GitHub client's opt-in contract.
func (c *client) GetMaintainerConfig(
	ctx context.Context,
	owner, repo string,
) (maintainerconfig.MaintainerConfig, error) {
	raw, absent, err := c.rawFile(ctx, owner, repo, ".maintainer.yaml")
	if err != nil {
		return maintainerconfig.MaintainerConfig{}, err
	}
	if absent {
		return maintainerconfig.MaintainerConfig{}, nil
	}
	cfg, err := maintainerconfig.Parse(ctx, raw)
	if err != nil {
		return maintainerconfig.MaintainerConfig{}, errors.Wrapf(
			ctx, err, "parse .maintainer.yaml %s/%s", owner, repo,
		)
	}
	return cfg, nil
}

// GetReviewIgnore fetches and parses the repo's root `.reviewignore`. An absent
// file yields a matcher that excludes nothing.
func (c *client) GetReviewIgnore(
	ctx context.Context,
	owner, repo string,
) (reviewignore.Matcher, error) {
	raw, absent, err := c.rawFile(ctx, owner, repo, reviewignore.Filename)
	if err != nil {
		return nil, err
	}
	if absent {
		return reviewignore.Parse(nil), nil
	}
	return reviewignore.Parse(raw), nil
}

// AddLabel adds a label to the PR's issue. Forgejo routes PR labels through the
// issue endpoint, exactly as GitHub does.
func (c *client) AddLabel(
	ctx context.Context,
	owner, repo string,
	number int,
	label string,
) error {
	path := fmt.Sprintf(
		"/api/v1/repos/%s/%s/issues/%d/labels",
		url.PathEscape(owner),
		url.PathEscape(repo),
		number,
	)
	body := map[string][]string{"labels": {label}}
	if err := c.post(ctx, path, body); err != nil {
		return errors.Wrapf(ctx, err, "add forgejo label %q %s/%s#%d", label, owner, repo, number)
	}
	return nil
}

// EnableAutoMerge is a GitHub-only operation — Forgejo has no native auto-merge
// to arm.
func (c *client) EnableAutoMerge(context.Context, string, string, int) error {
	return ErrNotSupported
}

// UpdateBranch is a GitHub-only side effect: the Forgejo watcher is wired
// without the branch-freshness path, and Forgejo's PR update endpoint is a
// different mechanism with its own preconditions.
func (c *client) UpdateBranch(context.Context, string, string, int) error {
	return ErrNotSupported
}

// ClosePR is a GitHub-only side effect (the update-go abort-and-reemit policy).
func (c *client) ClosePR(context.Context, string, string, int, string) error {
	return ErrNotSupported
}

// PostCommitStatus is a GitHub-only reporter: the do-not-merge and task-link
// statuses are required checks in GitHub rulesets.
func (c *client) PostCommitStatus(
	context.Context, string, string, string, pkg.CommitState, string,
) error {
	return ErrNotSupported
}

// SubmitReview is a GitHub-only mutation; the do-not-merge gate is a GitHub
// ruleset mechanism.
func (c *client) SubmitReview(
	context.Context, string, string, int, string, string, pkg.ReviewEvent,
) error {
	return ErrNotSupported
}

// DismissReview is a GitHub-only mutation, paired with SubmitReview.
func (c *client) DismissReview(context.Context, string, string, int, int64, string) error {
	return ErrNotSupported
}

// RateLimitRemaining reports zero. Forgejo has no primary rate-limit window to
// report; the watcher's gauge is fed from the GitHub token, and the Forgejo
// watcher is wired with a Metrics view that suppresses that gauge.
func (c *client) RateLimitRemaining() int {
	return 0
}

// GetRateLimitCoreRemaining reports zero and no error, for the same reason as
// RateLimitRemaining.
func (c *client) GetRateLimitCoreRemaining(context.Context) (int, error) {
	return 0, nil
}

// rawFile reads a repo file's raw bytes. absent reports a 404 — the file is not
// there — which every opt-in config file treats as "not configured".
func (c *client) rawFile(
	ctx context.Context,
	owner, repo, filePath string,
) (raw []byte, absent bool, err error) {
	u := fmt.Sprintf(
		"%s/api/v1/repos/%s/%s/raw/%s",
		c.baseURL,
		url.PathEscape(owner),
		url.PathEscape(repo),
		filePath,
	)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return nil, false, errors.Wrapf(ctx, err, "forgejo request %s", u)
	}
	req.Header.Set("Authorization", "token "+c.token)
	resp, err := c.httpClient.Do(req)
	if err != nil {
		return nil, false, errors.Wrapf(ctx, err, "forgejo get %s/%s/%s", owner, repo, filePath)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode == http.StatusNotFound {
		return nil, true, nil
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, false, errors.Errorf(
			ctx,
			"forgejo get %s/%s/%s status=%d body=%s",
			owner, repo, filePath, resp.StatusCode, bodySnippet(resp),
		)
	}
	content, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, false, errors.Wrapf(ctx, err, "read forgejo %s/%s/%s", owner, repo, filePath)
	}
	return content, false, nil
}

// get issues a GET and decodes a 2xx JSON body into out.
func (c *client) get(ctx context.Context, path string, out any) error {
	statusCode, err := c.getStatus(ctx, path, out)
	if err != nil {
		return err
	}
	if statusCode < 200 || statusCode >= 300 {
		return errors.Errorf(ctx, "forgejo %s status=%d", path, statusCode)
	}
	return nil
}

// getStatus issues a GET and returns the status code. A non-2xx answer that is
// not a 404 is an error carrying a short body snippet; a 404 is returned to the
// caller, which decides whether "not there" is meaningful.
func (c *client) getStatus(ctx context.Context, path string, out any) (int, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.baseURL+path, nil)
	if err != nil {
		return 0, errors.Wrapf(ctx, err, "forgejo request %s", path)
	}
	req.Header.Set("Authorization", "token "+c.token)
	req.Header.Set("Accept", "application/json")
	resp, err := c.httpClient.Do(req)
	if err != nil {
		return 0, errors.Wrapf(ctx, err, "forgejo get %s", path)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode == http.StatusNotFound {
		return resp.StatusCode, nil
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return resp.StatusCode, errors.Errorf(
			ctx,
			"forgejo %s status=%d body=%s",
			path, resp.StatusCode, bodySnippet(resp),
		)
	}
	if out == nil {
		return resp.StatusCode, nil
	}
	if err := json.NewDecoder(resp.Body).Decode(out); err != nil {
		return resp.StatusCode, errors.Wrapf(ctx, err, "decode forgejo %s", path)
	}
	return resp.StatusCode, nil
}

// post issues a JSON POST and discards the response body.
func (c *client) post(ctx context.Context, path string, body any) error {
	payload, err := json.Marshal(body)
	if err != nil {
		return errors.Wrapf(ctx, err, "marshal forgejo %s", path)
	}
	req, err := http.NewRequestWithContext(
		ctx, http.MethodPost, c.baseURL+path, bytes.NewReader(payload),
	)
	if err != nil {
		return errors.Wrapf(ctx, err, "forgejo request %s", path)
	}
	req.Header.Set("Authorization", "token "+c.token)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	resp, err := c.httpClient.Do(req)
	if err != nil {
		return errors.Wrapf(ctx, err, "forgejo post %s", path)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return errors.Errorf(
			ctx,
			"forgejo %s status=%d body=%s",
			path, resp.StatusCode, bodySnippet(resp),
		)
	}
	return nil
}

// bodySnippet reads a short prefix of a response body for an error message. It
// is bounded so a huge HTML error page cannot flood a log line.
func bodySnippet(resp *http.Response) string {
	body, err := io.ReadAll(io.LimitReader(resp.Body, errorBodyLimit))
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(body))
}

// apiPullRequest is the subset of Forgejo's PullRequest this client reads.
type apiPullRequest struct {
	ID           int64        `json:"id"`
	Number       int          `json:"number"`
	Title        string       `json:"title"`
	Draft        bool         `json:"draft"`
	Additions    int          `json:"additions"`
	ChangedFiles int          `json:"changed_files"`
	UpdatedAt    time.Time    `json:"updated_at"`
	User         *apiUser     `json:"user"`
	Head         *apiPRBranch `json:"head"`
	Base         *apiPRBranch `json:"base"`
	Labels       []apiLabel   `json:"labels"`
}

func (p apiPullRequest) userLogin() string {
	if p.User == nil {
		return ""
	}
	return p.User.Login
}

func (p apiPullRequest) labelNames() []string {
	if len(p.Labels) == 0 {
		return nil
	}
	names := make([]string, 0, len(p.Labels))
	for _, label := range p.Labels {
		if label.Name != "" {
			names = append(names, label.Name)
		}
	}
	return names
}

func (p apiPullRequest) headSHA() string {
	if p.Head == nil {
		return ""
	}
	return p.Head.SHA
}

func (p apiPullRequest) headRef() string {
	if p.Head == nil {
		return ""
	}
	return p.Head.Ref
}

func (p apiPullRequest) baseRef() string {
	if p.Base == nil {
		return ""
	}
	return p.Base.Ref
}

func (p apiPullRequest) headRepoFullName() string {
	if p.Head == nil || p.Head.Repo == nil {
		return ""
	}
	return p.Head.Repo.FullName
}

func (p apiPullRequest) baseRepoFullName() string {
	if p.Base == nil || p.Base.Repo == nil {
		return ""
	}
	return p.Base.Repo.FullName
}

func (p apiPullRequest) baseCloneURL() string {
	if p.Base == nil || p.Base.Repo == nil {
		return ""
	}
	return p.Base.Repo.CloneURL
}

// apiPRBranch is Forgejo's PRBranchInfo.
type apiPRBranch struct {
	Ref  string   `json:"ref"`
	SHA  string   `json:"sha"`
	Repo *apiRepo `json:"repo"`
}

// apiRepo is the subset of Forgejo's Repository this client reads.
type apiRepo struct {
	FullName string `json:"full_name"`
	CloneURL string `json:"clone_url"`
}

// apiUser is the subset of Forgejo's User this client reads.
type apiUser struct {
	Login string `json:"login"`
}

// apiLabel is the subset of Forgejo's Label this client reads.
type apiLabel struct {
	Name string `json:"name"`
}

// apiReview is the subset of Forgejo's PullReview this client reads.
type apiReview struct {
	ID        int64    `json:"id"`
	Body      string   `json:"body"`
	State     string   `json:"state"`
	CommitID  string   `json:"commit_id"`
	Dismissed bool     `json:"dismissed"`
	User      *apiUser `json:"user"`
}

func (r apiReview) userLogin() string {
	if r.User == nil {
		return ""
	}
	return r.User.Login
}

// pkgState maps a Forgejo review state onto the GitHub vocabulary the watcher
// compares against.
func (r apiReview) pkgState() pkg.ReviewState {
	if r.Dismissed {
		return pkg.ReviewStateDismissed
	}
	switch r.State {
	case "APPROVED":
		return pkg.ReviewStateApproved
	case "REQUEST_CHANGES":
		return pkg.ReviewStateChangesRequested
	case "COMMENT":
		return pkg.ReviewStateCommented
	case "PENDING", "REQUEST_REVIEW":
		return pkg.ReviewStatePending
	default:
		return pkg.ReviewState(r.State)
	}
}

// apiChangedFile is the subset of Forgejo's ChangedFile this client reads.
// Forgejo's file list carries no patch.
type apiChangedFile struct {
	Filename  string `json:"filename"`
	Additions int    `json:"additions"`
}

// apiCombinedStatus is the subset of Forgejo's CombinedStatus this client reads.
type apiCombinedStatus struct {
	State string `json:"state"`
}
