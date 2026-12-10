// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg

import (
	"context"
	stderrors "errors"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"path"
	"strconv"
	"sync"
	"time"

	"github.com/bborbe/errors"
	"github.com/bborbe/github-pr-watcher/pkg/reviewignore"
	libhttp "github.com/bborbe/http"
	libtime "github.com/bborbe/time"
	"github.com/golang/glog"
	gogithub "github.com/google/go-github/v62/github"

	"github.com/bborbe/maintainer/maintainerconfig"
)

// githubAPIInflightBound caps the concurrent GitHub API requests this watcher
// issues. GitHub's secondary rate limit is a concurrency heuristic, so a retry
// that fires more requests in parallel makes it worse.
const githubAPIInflightBound = 4

// retryHostsForBaseURL derives the retry allowlist from GITHUB_API_BASE_URL.
// Nil means the library default (api.github.com); a base URL override must be
// added explicitly or the round-tripper silently never retries that host.
func retryHostsForBaseURL() []string {
	base := os.Getenv("GITHUB_API_BASE_URL")
	if base == "" {
		return nil
	}
	u, err := url.Parse(base)
	if err != nil || u.Hostname() == "" {
		return nil
	}
	return []string{u.Hostname()}
}

// PullRequest holds the fields the watcher needs from a GitHub PR.
type PullRequest struct {
	GlobalID    int64
	Number      int
	Owner       string
	Repo        string
	Title       string
	HTMLURL     string
	HeadSHA     string
	AuthorLogin string
	IsDraft     bool
	UpdatedAt   libtime.DateTime
	// Labels holds the PR's label names (e.g. `override-review`). Populated
	// from the Search API's issue labels.
	Labels []string
	// Host is the forge host the PR lives on, e.g. "forgejo.seibert.tools".
	// Empty means github.com — every GitHub code path leaves it unset, so the
	// GitHub behaviour is unchanged. See ForgeHost, RepoKey and Provider.
	Host string
}

// SearchResult is the result of a single paginated search call.
type SearchResult struct {
	PullRequests  []PullRequest
	HasNextPage   bool
	NextPage      int
	RateRemaining int
	RateResetAt   libtime.DateTime
}

// PRDetails holds the per-PR fields the watcher needs to materialize a task
// the execution phase can act on. The Search API does not expose any of
// these; they require a follow-up PullRequests.Get call.
type PRDetails struct {
	// HeadSHA is the commit hash of the PR's head branch. Used for force-push
	// detection and as the `ref` the agent checks out for review.
	HeadSHA string

	// CloneURL is the HTTPS clone URL of the base repo (e.g.
	// `https://github.com/owner/repo.git`). Used as the `clone_url` the
	// agent's execution phase passes to git clone. It must name the base
	// repo, not the head: on a fork PR the head repo is the contributor's
	// fork, which carries no PR of that number and cannot be resolved by a
	// reader holding only the PR number.
	CloneURL string

	// BaseRef is the base branch name (e.g. `master`, `main`). Used as
	// the `base_ref` the execution phase diffs against.
	BaseRef string

	// HeadRef is the head branch name (e.g. `fix/update-go-c0cf2ac`). Used to
	// recognise the update-go agent's dep-bump PRs, which it names
	// `fix/update-go-<sha>` — see isSupersededDepBump.
	HeadRef string

	// HeadRepoFullName is the head repository's `owner/repo` full name. Empty
	// when GitHub no longer reports a head repo (a deleted fork). It feeds the
	// same-repo trust check, so an empty value denies.
	HeadRepoFullName string

	// BaseRepoFullName is the base repository's `owner/repo` full name. Empty
	// when unknown. It feeds the same-repo trust check, so an empty value
	// denies.
	BaseRepoFullName string

	// AuthorLogin is the GitHub author login; empty for deleted accounts.
	AuthorLogin string

	// Title is the PR title.
	Title string

	// IsDraft indicates whether the PR is a draft.
	IsDraft bool

	// UpdatedAt is the PR last-updated timestamp; required for AgeFilter.
	UpdatedAt libtime.DateTime

	// Labels holds the PR's label names (e.g. `override-review`). Used to
	// route a labeled PR to the override task type.
	Labels []string

	// Additions is the PR's added-line count (diff size). Used to park
	// oversized PRs at human_review before spawning a review pod whose
	// prompt would overflow the reviewer's context window.
	Additions int

	// ChangedFiles is the number of files the PR touches. Used alongside
	// Additions for the same oversized-PR park decision.
	ChangedFiles int

	// MergeableState is GitHub's REST merge-state for the PR. Used by
	// tryUpdateBranch to decide whether the head branch is stale against its
	// base.
	//
	// `behind` means the base moved with no conflict; that is the case
	// update-branch resolves. `dirty` means the merge commit cannot be created
	// (a real conflict), which update-branch does NOT fix — it merges base
	// into head, so a conflicting merge fails. GraphQL exposes the same
	// concept as `mergeStateStatus` with upper-cased values.
	MergeableState MergeState
}

//counterfeiter:generate -o ../mocks/github_client.go --fake-name GitHubClient . GitHubClient

// GitHubClient abstracts the GitHub API calls.
type GitHubClient interface {
	// SearchPRs issues a GitHub Search query for open PRs updated since cursor.
	// page=1 for the first call; use SearchResult.NextPage for subsequent calls.
	// PullRequest.HeadSHA in the result is empty — call GetPRDetails to fetch it.
	SearchPRs(
		ctx context.Context,
		scope string,
		since libtime.DateTime,
		page int,
	) (SearchResult, error)

	// SearchLabeledPRs issues a GitHub Search query for open PRs carrying
	// label, with NO `updated:>=` bound. page=1 for the first call; use
	// SearchResult.NextPage for subsequent calls.
	//
	// The absence of an updated bound is the point: SearchPRs is scoped by a
	// monotonic cursor, so a PR that has stopped being updated — which is what
	// a stale branch IS — drops out of its window permanently. The side-effect
	// paths (update-branch, auto-merge, supersede) exist precisely for those
	// PRs, so they query by label instead and stay reachable for as long as
	// the label is present. See processLabeledPRs.
	//
	// PullRequest.HeadSHA in the result is empty — call GetPRDetails to fetch it.
	SearchLabeledPRs(
		ctx context.Context,
		scope string,
		label string,
		page int,
	) (SearchResult, error)

	// SearchOpenPRs issues a GitHub Search query for every open PR in scope,
	// with NO `updated:` bound. Used by the unreviewed-PR scan, which must see
	// a PR whose review was lost long ago and whose updated-at has since
	// fallen behind the cursor. page=1 for the first call; use
	// SearchResult.NextPage for subsequent calls.
	//
	// PullRequest.HeadSHA in the result is empty — call GetPRDetails to fetch it.
	SearchOpenPRs(ctx context.Context, scope string, page int) (SearchResult, error)

	// GetPRDetails fetches the head SHA, clone URL, and base ref for a single PR.
	// The Search API does NOT return any of these, so the poll loop must call
	// this for every PR before publishing a task command.
	GetPRDetails(ctx context.Context, owner, repo string, number int) (PRDetails, error)

	// ListReviews returns the PR's reviews, paginated to exhaustion. Used by
	// the unreviewed-PR scan to decide whether a configured reviewer bot has
	// reviewed the PR's current head SHA. A review in any state counts.
	ListReviews(ctx context.Context, owner, repo string, number int) ([]Review, error)

	// GetCommitState returns the merge-blocking state of ref as one of
	// "success", "pending" or "failure". It merges BOTH signals GitHub uses:
	// the legacy combined commit-status state AND the check runs. The combined
	// status alone excludes GitHub Actions check runs, so a repo whose CI is an
	// Actions workflow would read success while its test run failed.
	//
	// It is the read the checks-not-green escalation is built on — the watcher
	// arms auto-merge and GitHub holds the PR, so this is the only place the
	// watcher can observe that the hold is not clearing.
	GetCommitState(ctx context.Context, owner, repo, ref string) (string, error)

	// EnableAutoMerge arms GitHub-native auto-merge on a PR: when all merge
	// requirements (required status checks + required reviews per the repo
	// ruleset) are met, GitHub merges the PR automatically. Re-arming an
	// already-armed PR succeeds. Arming a PR that is ALREADY mergeable fails
	// with UNPROCESSABLE "Pull request is in clean status" — auto-merge only
	// applies while something still blocks the merge. Requires the
	// authenticating identity to hold Pull requests: Write on the repo.
	EnableAutoMerge(ctx context.Context, owner, repo string, number int) error

	// UpdateBranch merges the PR's base branch into its head branch —
	// GitHub-native update-branch, a merge and never a force-push. Used to
	// clear the `behind` state that strands an otherwise-mergeable PR once
	// master moves. A conflicting merge fails (GitHub answers 422), so a
	// `dirty` PR is NOT resolvable this way — update-branch fixes staleness,
	// not conflicts. Requires the authenticating identity to hold
	// Contents: Write on the repo.
	UpdateBranch(ctx context.Context, owner, repo string, number int) error

	// ClosePR closes the PR without merging it, optionally posting a comment
	// first explaining why. This is the abort half of the update-go
	// abort-and-reemit policy: a dep-bump PR whose CHANGELOG hunk conflicts
	// with a release cannot be refreshed by UpdateBranch — that merges base
	// into head, and a conflicting merge fails — so it is retired and the
	// update-go pipeline produces a fresh one off current master.
	//
	// This is NOT a merge route and the never-merge boundary holds: closing is
	// strictly weaker than merging, and the watcher still cannot land a
	// change. Requires Pull requests: Write.
	ClosePR(ctx context.Context, owner, repo string, number int, comment string) error

	// GetMaintainerConfig fetches and parses the repo's `.maintainer.yaml`
	// trust file via maintainerconfig. An absent file (404) returns the
	// zero-value config with nil error — matching the "opt-in, never
	// defaulted-on" trust-gate contract. Other errors are wrapped.
	GetMaintainerConfig(
		ctx context.Context,
		owner, repo string,
	) (maintainerconfig.MaintainerConfig, error)

	// ListPRFiles returns the PR's changed files with their patches, used by
	// the mechanical triviality classifier.
	ListPRFiles(ctx context.Context, owner, repo string, number int) ([]PRFile, error)

	// GetReviewIgnore fetches the repo's root `.reviewignore` and returns a
	// matcher for the paths it excludes from the size gate. An absent file
	// (404) returns a matcher that excludes nothing, with a nil error —
	// matching the "opt-in, never defaulted-on" contract GetMaintainerConfig
	// uses. Other errors are wrapped.
	GetReviewIgnore(
		ctx context.Context,
		owner, repo string,
	) (reviewignore.Matcher, error)

	// AddLabel adds a label to a PR (a no-op when already present). Requires
	// the authenticating identity to hold Pull requests: Write on the repo.
	AddLabel(ctx context.Context, owner, repo string, number int, label string) error

	// PostCommitStatus posts a commit status on sha under the given context.
	// This is the reporter that replaces the per-repo bridge workflows: the
	// `do-not-merge` and `task-link` contexts are required status checks in
	// the master-protection rulesets, so a missing reporter blocks every merge
	// there. Requires the authenticating identity to hold Commit statuses:
	// Write on the repo.
	PostCommitStatus(
		ctx context.Context,
		owner, repo, sha string,
		state CommitState,
		statusContext string,
	) error

	// SubmitReview posts a review on commitID. The do-not-merge gate uses it to
	// submit a CHANGES_REQUESTED review, which blocks the merge on every
	// ruleset that requires an approving review — the mechanism the fleet's
	// held-PR route depends on. It was added while the reviewer App lacked
	// Commit statuses: Write; the App holds it now, and the commit-status
	// route posts alongside. Requires Pull requests: Write.
	SubmitReview(
		ctx context.Context,
		owner, repo string,
		number int,
		commitID, body string,
		event ReviewEvent,
	) error

	// DismissReview dismisses one review by id, removing its standing verdict
	// from the PR's review decision. The do-not-merge gate uses it to release
	// its own CHANGES_REQUESTED review when the label is removed, which
	// restores whatever verdict the reviewer held before the label appeared.
	// Requires Pull requests: Write, and — where a ruleset restricts dismissals
	// to authorized actors — membership of that list.
	DismissReview(
		ctx context.Context,
		owner, repo string,
		number int,
		reviewID int64,
		message string,
	) error

	// RateLimitRemaining returns the requests remaining in the current primary
	// rate-limit window, as reported by the last API response's
	// X-RateLimit-Remaining header. Zero until the first request populates it.
	// Both watchers share the same App installation token, so this watcher's
	// reading reflects the shared 12,500/hour budget — the metric built from
	// this is the alert surface that catches quota exhaustion BEFORE the
	// fleet-wide 403 stall (2026-08-23 incident).
	RateLimitRemaining() int

	// GetRateLimitCoreRemaining returns the shared token's primary (core)
	// rate-limit remaining via the GET /rate_limit endpoint. Used to populate
	// the gauge on poll cycles where no core-API call happens (search-only
	// cycles with no open PRs would otherwise leave the gauge at 0 — the
	// "unpopulated" sentinel — which falsely reads as quota exhaustion).
	GetRateLimitCoreRemaining(ctx context.Context) (int, error)
}

// ErrPermanent marks a GitHub error that a redelivery cannot fix — a 401/403
// (credential or permission) or a 404 (repo or ref gone). The command consumer
// maps it to a skip rather than a retry: without the distinction one missing
// App permission (Commit statuses: Write) turns every webhook delivery into an
// endless redelivery loop, and the failure looks like a Kafka problem.
var ErrPermanent = stderrors.New("permanent github error")

// isPermanentGitHubError reports whether err is a GitHub API response whose
// status code makes a retry pointless.
//
// Every 4xx is a client error a redelivery cannot fix, except the two that are
// explicitly retryable: 408 (request timeout) and 429 (rate limited). 422 is
// the one this endpoint returns for an unknown or malformed ref, and treating
// it as transient would retry it forever — the endless-redelivery loop
// ErrPermanent exists to prevent.
//
// A rate-limit 403 does NOT reach here: go-github surfaces those as
// *RateLimitError / *AbuseRateLimitError, which do not match *ErrorResponse,
// so only a plain permission 403 is classified permanent.
func isPermanentGitHubError(err error) bool {
	var ghErr *gogithub.ErrorResponse
	if !stderrors.As(err, &ghErr) || ghErr.Response == nil {
		return false
	}
	code := ghErr.Response.StatusCode
	return code >= 400 && code < 500 &&
		code != http.StatusRequestTimeout &&
		code != http.StatusTooManyRequests
}

// CommitState is a GitHub commit-status state. Only the two values the
// watcher's commit-status checks use are modelled; the API also accepts
// pending and error, which this watcher never posts.
type CommitState string

const (
	// CommitStateSuccess reports that the check passes.
	CommitStateSuccess CommitState = "success"
	// CommitStateFailure reports that the check fails.
	CommitStateFailure CommitState = "failure"
)

// ReviewEvent is the value the reviews API accepts in the `event` field when
// SUBMITTING a review. It is deliberately a different type from ReviewState
// because the two vocabularies do not match: the API takes REQUEST_CHANGES and
// reports back CHANGES_REQUESTED. Passing the state name as the event is a 422
// ("Variable $event of type PullRequestReviewEvent was provided invalid
// value") — measured live on bborbe/go-skeleton#127, 2026-11-13, on the first
// dev deploy of the do-not-merge gate.
type ReviewEvent string

const (
	// ReviewEventApprove submits an approving review.
	ReviewEventApprove ReviewEvent = "APPROVE"
	// ReviewEventRequestChanges submits a blocking review. The resulting
	// ReviewState is CHANGES_REQUESTED, not this value.
	ReviewEventRequestChanges ReviewEvent = "REQUEST_CHANGES"
	// ReviewEventComment submits a comment-only review.
	ReviewEventComment ReviewEvent = "COMMENT"
)

// Review is a single PR review, reduced to the fields the unreviewed-PR scan
// and the do-not-merge gate need: who reviewed, which commit they reviewed,
// what verdict they left, and — for the gate's dismissal path — which review
// to dismiss and whether this mechanism wrote it.
type Review struct {
	// ID is the review's GitHub id. Required to dismiss it; zero when the API
	// reported none.
	ID int64
	// AuthorLogin is the reviewer's GitHub login; empty for a deleted account.
	AuthorLogin string
	// CommitID is the head SHA the review was posted against.
	CommitID string
	// Body is the review's body text. The do-not-merge gate reads its own
	// marker here so it can tell its reviews from the bot's genuine verdicts
	// and never dismiss a real finding.
	Body string
	// State is the review's verdict. Only a CHANGES_REQUESTED review on the
	// current head SHA blocks the merge and escalates.
	State ReviewState
}

// ReviewState is a GitHub review verdict, typed so a state-name typo is caught
// by the compiler rather than silently never matching.
type ReviewState string

const (
	// ReviewStateApproved clears a previous CHANGES_REQUESTED for that reviewer.
	ReviewStateApproved ReviewState = "APPROVED"
	// ReviewStateChangesRequested blocks the merge until the same reviewer
	// approves or the review is dismissed — a later push does not clear it.
	ReviewStateChangesRequested ReviewState = "CHANGES_REQUESTED"
	// ReviewStateCommented is a comment-only review; it does not change the
	// reviewer's standing verdict.
	ReviewStateCommented ReviewState = "COMMENTED"
	// ReviewStateDismissed removes the reviewer's standing verdict.
	ReviewStateDismissed ReviewState = "DISMISSED"
	// ReviewStatePending is a review not yet submitted.
	ReviewStatePending ReviewState = "PENDING"
)

// PRFile is a single changed file in a PR with its patch, as returned by the
// pull-request files endpoint. Patch may be empty for large/binary files.
type PRFile struct {
	Filename string
	Patch    string
	// Additions is the file's added-line count, as reported by the GitHub
	// files API. Used to compute how many additions a repo's `.reviewignore`
	// excludes from the size gate, so the park decision counts only
	// reviewable content.
	Additions int
}

// NewGitHubClient returns a GitHubClient backed by the real GitHub API.
// The httpClient must already carry authentication (App auth via
// lib/githubapp.NewClient). The client's transport is wrapped to observe
// X-RateLimit-Remaining on every response, so RateLimitRemaining() reflects
// the shared App token's live quota. The wrapped transport also counts every
// call into the per-caller github_api_* counters via apiMetrics; a nil
// apiMetrics disables that counting.
func NewGitHubClient(httpClient *http.Client, apiMetrics GitHubAPIMetrics) GitHubClient {
	c := &githubClient{
		repoFiles: map[repoFileKey]repoFileEntry{},
		now:       time.Now,
	}
	inner := httpClient.Transport
	if inner == nil {
		inner = http.DefaultTransport
	}
	// Chain, outermost first: retry → capture → limit → network. The capture
	// must sit INSIDE the retry so it records one line per attempt, not one per
	// request — otherwise a healthy retry logs `retry attempt=` with no matching
	// capture line and the regression metric's `rate_limited − retry` reads
	// negative, cancelling a real stop elsewhere in the window.
	httpClient.Transport = libhttp.NewRoundTripperRetryWithBackoff(
		&rateCapturingTransport{
			inner: libhttp.NewRoundTripperLimitConcurrency(
				inner,
				githubAPIInflightBound,
				nil,
			),
			set:     c.setRateRemaining,
			log:     logNon2xxV2,
			metrics: apiMetrics,
		},
		libhttp.RetryBackoffOptions{RetryHosts: retryHostsForBaseURL()},
	)
	c.client = gogithub.NewClient(httpClient)
	return c
}

type githubClient struct {
	client        *gogithub.Client
	mu            sync.Mutex
	rateRemaining int

	// repoFiles caches each repo's opt-in files (`.maintainer.yaml`,
	// `.reviewignore`) for repoFileTTL. The watcher reads `.maintainer.yaml`
	// once per OPEN PR, so a repo with N open PRs costs N identical calls per
	// cycle; the TTL collapses them to one per repo per window. A repo's config
	// change takes at most repoFileTTL to take effect.
	repoFilesMu sync.Mutex
	repoFiles   map[repoFileKey]repoFileEntry
	now         func() time.Time
}

type repoFileKey struct {
	owner, repo, path string
}

// repoFileEntry is one cached file read: raw content, or absent for a 404.
type repoFileEntry struct {
	raw     []byte
	absent  bool
	expires time.Time
}

// repoFileTTL bounds how stale an opt-in file may be. Five minutes is far
// shorter than the poll interval's consequences and long enough to collapse a
// burst of per-PR reads in one cycle.
const repoFileTTL = 5 * time.Minute

func (c *githubClient) setRateRemaining(n int) {
	c.mu.Lock()
	c.rateRemaining = n
	c.mu.Unlock()
}

func (c *githubClient) RateLimitRemaining() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.rateRemaining
}

// GetRateLimitCoreRemaining returns the shared token's core rate-limit
// remaining from GET /rate_limit. This is a core-API call, so its response
// also updates the transport-captured gauge.
func (c *githubClient) GetRateLimitCoreRemaining(ctx context.Context) (int, error) {
	limits, _, err := c.client.RateLimit.Get(ctx)
	if err != nil {
		return 0, errors.Wrap(ctx, err, "get rate limits")
	}
	return limits.GetCore().Remaining, nil
}

// rateCapturingTransport wraps an http.RoundTripper and records the primary
// rate-limit remaining from each response's X-RateLimit-Remaining header. One
// capture point covers every API call (success, pagination, and error
// responses that carry the header), so the watcher can expose the shared
// token's remaining quota without touching each method.
//
// GitHub scopes X-RateLimit-Remaining to the bucket named by
// X-RateLimit-Resource: "core" is the shared 12,500/hour token budget, but
// Search API responses report their own much smaller "search" bucket
// (30/minute). Capturing every bucket lets a search response overwrite the
// gauge with a low number while the primary quota is healthy — the false
// "29 remaining" critical alarm seen on both dev and prod 2026-08-24 (pr-watcher
// pinned at 29 = search quota while release-watcher, same token, read 6.6k-12k).
// So only the "core" bucket is captured; responses without the header (non-GitHub
// or legacy) are captured defensively.
//
// The same capture point logs one line per non-2xx response (status, rate-limit
// bucket, remaining, Retry-After, body snippet) via log — the only record of
// whether a 429/403 is primary-quota exhaustion or secondary rate limiting.
// go-github does not log at its HTTP boundary, so without this line that
// evidence is lost. A nil log disables it.
//
// The same capture point also counts every round trip into
// github_api_calls_total / github_api_rate_limited_total, attributing the call
// to a rate-limit bucket derived from the request path. A nil metrics disables
// the counters.
type rateCapturingTransport struct {
	inner   http.RoundTripper
	set     func(int)
	log     func(string)
	metrics GitHubAPIMetrics
}

func (t *rateCapturingTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	resp, err := t.inner.RoundTrip(req)
	t.recordCall(req, resp, err)
	if err != nil || resp == nil {
		return resp, err
	}
	t.captureRemaining(resp)
	if t.log != nil {
		logNon2xxResponse(req, resp, t.log)
	}
	return resp, err
}

// recordCall counts the round trip into the per-caller github_api_* counters.
// It runs before the early return so transport errors are counted too.
func (t *rateCapturingTransport) recordCall(
	req *http.Request,
	resp *http.Response,
	err error,
) {
	if t.metrics == nil {
		return
	}
	bucket := GitHubAPIBucket(req)
	if err != nil || resp == nil {
		t.metrics.IncGitHubAPICall(bucket, githubAPIOutcomeError)
		return
	}
	outcome := githubAPIOutcomeSuccess
	if resp.StatusCode >= 400 {
		outcome = githubAPIOutcomeError
	}
	t.metrics.IncGitHubAPICall(bucket, outcome)
	if isRateLimitedResponse(resp) {
		t.metrics.IncGitHubAPIRateLimited(bucket, githubAPIRateLimitClassUnclassified)
	}
}

// isRateLimitedResponse reports whether a response was rejected by GitHub rate
// limiting: 429, or 403 with the quota-exhausted or retry-after signal. It
// reads headers only; the response body belongs to the non-2xx logger.
func isRateLimitedResponse(resp *http.Response) bool {
	if resp.StatusCode == http.StatusTooManyRequests {
		return true
	}
	if resp.StatusCode != http.StatusForbidden {
		return false
	}
	return resp.Header.Get("X-RateLimit-Remaining") == "0" ||
		resp.Header.Get("Retry-After") != ""
}

// captureRemaining records the response's remaining quota into the gauge.
func (t *rateCapturingTransport) captureRemaining(resp *http.Response) {
	if resource := resp.Header.Get("X-RateLimit-Resource"); resource != "" && resource != "core" {
		return
	}
	v := resp.Header.Get("X-RateLimit-Remaining")
	if v == "" {
		return
	}
	n, parseErr := strconv.Atoi(v)
	if parseErr != nil {
		return
	}
	t.set(n)
}

func (c *githubClient) SearchPRs(
	ctx context.Context,
	scope string,
	since libtime.DateTime,
	page int,
) (SearchResult, error) {
	query := fmt.Sprintf(
		"is:pr is:open archived:false user:%s updated:>=%s",
		scope,
		since.Format(time.RFC3339),
	)
	return c.searchIssuePRs(ctx, scope, query, page)
}

// SearchLabeledPRs searches by label with no updated bound — see the interface
// doc for why the bound must be absent on this path.
func (c *githubClient) SearchLabeledPRs(
	ctx context.Context,
	scope string,
	label string,
	page int,
) (SearchResult, error) {
	query := fmt.Sprintf(
		"is:pr is:open archived:false user:%s label:%q",
		scope,
		label,
	)
	return c.searchIssuePRs(ctx, scope, query, page)
}

// SearchOpenPRs searches every open PR in scope with no updated bound — see
// the interface doc for why the scan cannot use SearchPRs' cursor window.
func (c *githubClient) SearchOpenPRs(
	ctx context.Context,
	scope string,
	page int,
) (SearchResult, error) {
	query := fmt.Sprintf("is:pr is:open archived:false user:%s", scope)
	return c.searchIssuePRs(ctx, scope, query, page)
}

// searchIssuePRs runs query and maps the issue results onto PullRequests.
// Shared by SearchPRs and SearchLabeledPRs, which differ only in their query.
func (c *githubClient) searchIssuePRs(
	ctx context.Context,
	scope string,
	query string,
	page int,
) (SearchResult, error) {
	opts := &gogithub.SearchOptions{
		ListOptions: gogithub.ListOptions{
			Page:    page,
			PerPage: 100,
		},
	}

	result, resp, err := c.client.Search.Issues(ctx, query, opts)
	if err != nil {
		return SearchResult{}, errors.Wrapf(ctx, err, "search github prs scope=%s", scope)
	}

	prs := make([]PullRequest, 0, len(result.Issues))
	for _, issue := range result.Issues {
		select {
		case <-ctx.Done():
			return SearchResult{}, errors.Wrapf(ctx, ctx.Err(), "search github prs scope=%s", scope)
		default:
		}
		repoURL := issue.GetRepositoryURL()
		owner, repo := parseOwnerRepo(repoURL)
		prs = append(prs, PullRequest{
			GlobalID:    issue.GetID(),
			Number:      issue.GetNumber(),
			Owner:       owner,
			Repo:        repo,
			Title:       issue.GetTitle(),
			HTMLURL:     issue.GetHTMLURL(),
			HeadSHA:     "",
			AuthorLogin: issue.GetUser().GetLogin(),
			IsDraft:     issue.GetDraft(),
			UpdatedAt:   libtime.DateTime(issue.GetUpdatedAt().Time),
			Labels:      labelNames(issue.Labels),
		})
	}

	return SearchResult{
		PullRequests:  prs,
		HasNextPage:   resp.NextPage > 0,
		NextPage:      resp.NextPage,
		RateRemaining: resp.Rate.Remaining,
		RateResetAt:   libtime.DateTime(resp.Rate.Reset.Time),
	}, nil
}

func (c *githubClient) GetPRDetails(
	ctx context.Context,
	owner, repo string,
	number int,
) (PRDetails, error) {
	pr, _, err := c.client.PullRequests.Get(ctx, owner, repo, number)
	if err != nil {
		return PRDetails{}, errors.Wrapf(
			ctx,
			err,
			"get pull request %s/%s#%d",
			owner,
			repo,
			number,
		)
	}
	return PRDetails{
		HeadSHA:          pr.GetHead().GetSHA(),
		CloneURL:         pr.GetBase().GetRepo().GetCloneURL(),
		BaseRef:          pr.GetBase().GetRef(),
		HeadRef:          pr.GetHead().GetRef(),
		HeadRepoFullName: pr.GetHead().GetRepo().GetFullName(),
		BaseRepoFullName: pr.GetBase().GetRepo().GetFullName(),
		AuthorLogin:      pr.GetUser().GetLogin(),
		Title:            pr.GetTitle(),
		IsDraft:          pr.GetDraft(),
		UpdatedAt:        libtime.DateTime(pr.GetUpdatedAt().Time),
		Labels:           labelNames(pr.Labels),
		Additions:        pr.GetAdditions(),
		ChangedFiles:     pr.GetChangedFiles(),
		MergeableState:   MergeState(pr.GetMergeableState()),
	}, nil
}

// EnableAutoMerge arms GitHub-native auto-merge on a PR.
//
// There is NO REST endpoint for this. GitHub exposes auto-merge only through
// the GraphQL `enablePullRequestAutoMerge` mutation; the plausible-looking
// PUT /repos/{owner}/{repo}/pulls/{number}/auto-merge returns 404 Not Found.
// go-github has no typed wrapper because there is no REST route to wrap.
//
// The mutation needs the PR's GraphQL node id, so this fetches the PR first.
// mergeMethod is pinned to MERGE to match the repo convention (bborbe repos
// are merge-commit-only: allow_squash_merge=false, allow_rebase_merge=false).
//
// GitHub answers a failed mutation with HTTP 200 and a non-empty `errors`
// array, so the response body must be inspected — a nil error from Do is not
// success. The common failure is UNPROCESSABLE "Pull request is in clean
// status": auto-merge can only be armed while something still blocks the
// merge. An already-mergeable PR cannot be armed, it can only be merged.
func (c *githubClient) EnableAutoMerge(
	ctx context.Context,
	owner, repo string,
	number int,
) error {
	pr, _, err := c.client.PullRequests.Get(ctx, owner, repo, number)
	if err != nil {
		return errors.Wrapf(ctx, err, "get pull request %s/%s#%d", owner, repo, number)
	}
	nodeID := pr.GetNodeID()
	if nodeID == "" {
		return errors.Errorf(ctx, "missing node id for %s/%s#%d", owner, repo, number)
	}

	body := struct {
		Query     string         `json:"query"`
		Variables map[string]any `json:"variables"`
	}{
		Query: `mutation($id:ID!){enablePullRequestAutoMerge(input:{pullRequestId:$id,mergeMethod:MERGE}){pullRequest{number}}}`,
		Variables: map[string]any{
			"id": nodeID,
		},
	}
	req, err := c.client.NewRequest(http.MethodPost, "graphql", body)
	if err != nil {
		return errors.Wrapf(ctx, err, "enable auto merge %s/%s#%d", owner, repo, number)
	}
	var result struct {
		Errors []struct {
			Type    string `json:"type"`
			Message string `json:"message"`
		} `json:"errors"`
	}
	resp, err := c.client.Do(ctx, req, &result)
	if err != nil {
		return errors.Wrapf(ctx, err, "enable auto merge %s/%s#%d", owner, repo, number)
	}
	// GitHub answers a failed mutation with HTTP 200 + a non-empty `errors`
	// array, so success is NOT resp.StatusCode — it is len(result.Errors) == 0.
	// No latency field: measuring it would require a direct time.Now() call,
	// which the go-time rule forbids in business code.
	failed := len(result.Errors) > 0
	glog.V(2).Infof(
		"enable auto merge %s/%s#%d status=%d success=%t",
		owner, repo, number, resp.StatusCode, !failed,
	)
	if failed {
		return errors.Errorf(
			ctx,
			"enable auto merge %s/%s#%d: %s %s",
			owner, repo, number,
			result.Errors[0].Type,
			result.Errors[0].Message,
		)
	}
	return nil
}

// UpdateBranch merges the PR's base branch into its head branch via the REST
// `PUT /repos/{owner}/{repo}/pulls/{pull_number}/update-branch` endpoint.
//
// Unlike auto-merge, this operation HAS a REST route and go-github ships a
// typed wrapper for it (PullRequestsService.UpdateBranch), so no raw GraphQL
// is needed. The GraphQL `updatePullRequestBranch` mutation exists as well,
// but the typed wrapper is the smaller surface and is already vendored.
//
// The update is a MERGE of base into head — never a force-push or rebase —
// so it preserves the head branch's history and cannot discard commits.
//
// A conflicting merge fails with 422. That is expected for a PR in `dirty`
// state: update-branch resolves staleness, not conflicts. Callers treat it as
// a non-fatal skip rather than an error worth alerting on.
func (c *githubClient) UpdateBranch(
	ctx context.Context,
	owner, repo string,
	number int,
) error {
	_, resp, err := c.client.PullRequests.UpdateBranch(ctx, owner, repo, number, nil)
	if err != nil {
		return errors.Wrapf(ctx, err, "update branch %s/%s#%d", owner, repo, number)
	}
	glog.V(2).Infof(
		"update branch %s/%s#%d status=%d",
		owner, repo, number, resp.StatusCode,
	)
	return nil
}

// ClosePR closes the PR and, when comment is non-empty, posts it as an issue
// comment first so the reason is on the record before the PR goes read-only.
//
// A comment failure does NOT block the close. The abort is the load-bearing
// action, and leaving a superseded dep-bump PR open because a comment 403'd
// would keep the stale PR — and its conflicting CHANGELOG hunk — sitting in
// the merge queue, which is the exact residue this path exists to clear. The
// comment is best-effort and its failure is logged rather than returned.
func (c *githubClient) ClosePR(
	ctx context.Context,
	owner, repo string,
	number int,
	comment string,
) error {
	if comment != "" {
		if _, _, err := c.client.Issues.CreateComment(
			ctx, owner, repo, number,
			&gogithub.IssueComment{Body: gogithub.String(comment)},
		); err != nil {
			glog.Warningf("close pr comment failed pr=%s/%s#%d err=%v", owner, repo, number, err)
		}
	}
	_, _, err := c.client.PullRequests.Edit(
		ctx, owner, repo, number,
		&gogithub.PullRequest{State: gogithub.String("closed")},
	)
	if err != nil {
		return errors.Wrapf(ctx, err, "close pr %s/%s#%d", owner, repo, number)
	}
	glog.V(2).Infof("closed pr %s/%s#%d", owner, repo, number)
	return nil
}

// GetMaintainerConfig fetches and parses the repo's `.maintainer.yaml` trust
// file. A 404 (file absent) returns the zero-value config with nil error —
// the repo simply has not opted in. Any other failure is wrapped.
func (c *githubClient) cachedRepoFile(key repoFileKey) (repoFileEntry, bool) {
	c.repoFilesMu.Lock()
	defer c.repoFilesMu.Unlock()
	if c.repoFiles == nil {
		return repoFileEntry{}, false
	}
	entry, ok := c.repoFiles[key]
	if !ok || c.clock().After(entry.expires) {
		return repoFileEntry{}, false
	}
	return entry, true
}

func (c *githubClient) storeRepoFile(key repoFileKey, entry repoFileEntry) {
	entry.expires = c.clock().Add(repoFileTTL)
	c.repoFilesMu.Lock()
	defer c.repoFilesMu.Unlock()
	if c.repoFiles == nil {
		c.repoFiles = map[repoFileKey]repoFileEntry{}
	}
	c.repoFiles[key] = entry
}

// clock returns the injected time source, defaulting to time.Now for clients
// built outside NewGitHubClient (NewForTest).
func (c *githubClient) clock() time.Time {
	if c.now != nil {
		return c.now()
	}
	return time.Now()
}

// repoFileContent returns a repo's opt-in file bytes, serving a cached read
// while the entry is younger than repoFileTTL. absent reports a 404 — the repo
// has not opted in — and raw is nil in that case. Only successful and 404
// answers are cached; a transient error is retried on the next call.
func (c *githubClient) repoFileContent(
	ctx context.Context,
	owner, repo, path string,
) (raw []byte, absent bool, err error) {
	key := repoFileKey{owner: owner, repo: repo, path: path}
	if entry, ok := c.cachedRepoFile(key); ok {
		return entry.raw, entry.absent, nil
	}
	content, _, resp, err := c.client.Repositories.GetContents(ctx, owner, repo, path, nil)
	if err != nil {
		if resp != nil && resp.StatusCode == http.StatusNotFound {
			c.storeRepoFile(key, repoFileEntry{absent: true})
			return nil, true, nil
		}
		return nil, false, errors.Wrapf(ctx, err, "get %s %s/%s", path, owner, repo)
	}
	decoded, err := content.GetContent()
	if err != nil {
		return nil, false, errors.Wrapf(ctx, err, "decode %s %s/%s", path, owner, repo)
	}
	c.storeRepoFile(key, repoFileEntry{raw: []byte(decoded)})
	return []byte(decoded), false, nil
}

func (c *githubClient) GetMaintainerConfig(
	ctx context.Context,
	owner, repo string,
) (maintainerconfig.MaintainerConfig, error) {
	raw, absent, err := c.repoFileContent(ctx, owner, repo, ".maintainer.yaml")
	if err != nil {
		return maintainerconfig.MaintainerConfig{}, err
	}
	if absent {
		return maintainerconfig.MaintainerConfig{}, nil
	}
	cfg, err := maintainerconfig.Parse(ctx, raw)
	if err != nil {
		return maintainerconfig.MaintainerConfig{}, errors.Wrapf(
			ctx,
			err,
			"parse .maintainer.yaml %s/%s",
			owner,
			repo,
		)
	}
	return cfg, nil
}

// GetReviewIgnore fetches and parses the repo's root `.reviewignore`. An
// absent file yields a matcher that excludes nothing, so a repo that never
// opted in is unaffected by the size-gate exclusion path.
func (c *githubClient) GetReviewIgnore(
	ctx context.Context,
	owner, repo string,
) (reviewignore.Matcher, error) {
	raw, absent, err := c.repoFileContent(ctx, owner, repo, reviewignore.Filename)
	if err != nil {
		return nil, err
	}
	if absent {
		return reviewignore.Parse(nil), nil
	}
	return reviewignore.Parse(raw), nil
}

// ListPRFiles pages through the PR's changed files. Pagination is followed to
// exhaustion (GitHub caps at 100 per page; large PRs span multiple pages).
func (c *githubClient) ListPRFiles(
	ctx context.Context,
	owner, repo string,
	number int,
) ([]PRFile, error) {
	var files []PRFile
	opts := &gogithub.ListOptions{PerPage: 100}
	for {
		select {
		case <-ctx.Done():
			return nil, errors.Wrapf(ctx, ctx.Err(), "list pr files %s/%s#%d", owner, repo, number)
		default:
		}
		page, resp, err := c.client.PullRequests.ListFiles(ctx, owner, repo, number, opts)
		if err != nil {
			return nil, errors.Wrapf(
				ctx,
				err,
				"list pr files %s/%s#%d",
				owner,
				repo,
				number,
			)
		}
		for _, f := range page {
			files = append(files, PRFile{
				Filename:  f.GetFilename(),
				Patch:     f.GetPatch(),
				Additions: f.GetAdditions(),
			})
		}
		if resp.NextPage == 0 {
			break
		}
		opts.Page = resp.NextPage
	}
	return files, nil
}

// ListReviews pages through the PR's reviews. Pagination is followed to
// exhaustion, mirroring ListPRFiles. Every review state counts (APPROVED,
// CHANGES_REQUESTED, COMMENTED, DISMISSED) — the scan only cares whether the
// configured reviewer bot has looked at this head SHA at all.
func (c *githubClient) ListReviews(
	ctx context.Context,
	owner, repo string,
	number int,
) ([]Review, error) {
	var reviews []Review
	opts := &gogithub.ListOptions{PerPage: 100}
	for {
		select {
		case <-ctx.Done():
			return nil, errors.Wrapf(ctx, ctx.Err(), "list reviews %s/%s#%d", owner, repo, number)
		default:
		}
		page, resp, err := c.client.PullRequests.ListReviews(ctx, owner, repo, number, opts)
		if err != nil {
			return nil, errors.Wrapf(ctx, err, "list reviews %s/%s#%d", owner, repo, number)
		}
		for _, r := range page {
			reviews = append(reviews, Review{
				ID:          r.GetID(),
				AuthorLogin: r.GetUser().GetLogin(),
				CommitID:    r.GetCommitID(),
				Body:        r.GetBody(),
				State:       ReviewState(r.GetState()),
			})
		}
		if resp.NextPage == 0 {
			break
		}
		opts.Page = resp.NextPage
	}
	return reviews, nil
}

// AddLabel adds a label to a PR. Adding an already-present label is a no-op on
// the GitHub side; the call still succeeds.
func (c *githubClient) AddLabel(
	ctx context.Context,
	owner, repo string,
	number int,
	label string,
) error {
	_, _, err := c.client.Issues.AddLabelsToIssue(ctx, owner, repo, number, []string{label})
	if err != nil {
		return errors.Wrapf(
			ctx,
			err,
			"add label %q %s/%s#%d",
			label,
			owner,
			repo,
			number,
		)
	}
	return nil
}

// GetCommitState returns the merge-blocking state of ref, merging the legacy
// combined commit-status state with the check runs.
//
// Both reads are required. The combined status covers commit statuses (the
// watcher's own `do-not-merge` status among them) but NOT GitHub Actions check
// runs, so reading it alone reports success for a repo whose `test` workflow is
// red. The check runs cover the workflow side. Failure wins over pending wins
// over success, so a red run is never masked by a green status.
func (c *githubClient) GetCommitState(
	ctx context.Context,
	owner, repo, ref string,
) (string, error) {
	status, _, err := c.client.Repositories.GetCombinedStatus(
		ctx,
		owner,
		repo,
		ref,
		nil,
	)
	if err != nil {
		return "", errors.Wrapf(
			ctx,
			err,
			"get combined status %s/%s@%s",
			owner,
			repo,
			ref,
		)
	}
	// Paginate to exhaustion: the default page is 30 runs, and a failing run
	// beyond the first page would otherwise be invisible.
	var runs []*gogithub.CheckRun
	opts := &gogithub.ListCheckRunsOptions{
		ListOptions: gogithub.ListOptions{PerPage: 100},
	}
	for {
		select {
		case <-ctx.Done():
			return "", errors.Wrapf(ctx, ctx.Err(), "list check runs %s/%s@%s", owner, repo, ref)
		default:
		}
		page, resp, err := c.client.Checks.ListCheckRunsForRef(
			ctx,
			owner,
			repo,
			ref,
			opts,
		)
		if err != nil {
			return "", errors.Wrapf(
				ctx,
				err,
				"list check runs %s/%s@%s",
				owner,
				repo,
				ref,
			)
		}
		runs = append(runs, page.CheckRuns...)
		if resp.NextPage == 0 {
			break
		}
		opts.Page = resp.NextPage
	}
	return mergeCommitState(status.GetState(), status.GetTotalCount(), runs), nil
}

// mergeCommitState folds the combined status state and the check runs into one
// verdict. Failure wins over pending wins over success.
//
// totalCount is the combined status's own count of statuses. GitHub reports a
// ref with NO commit statuses as `state: pending, total_count: 0`, so a repo
// whose gate is purely check runs would otherwise read pending forever and
// escalate every labelled PR. With zero statuses the commit-status half is
// neutral and the check runs decide.
func mergeCommitState(combined string, totalCount int, runs []*gogithub.CheckRun) string {
	state := combined
	if totalCount == 0 {
		state = "success"
	} else if state == "" {
		state = "pending"
	}
	for _, run := range runs {
		if run.GetStatus() != "completed" {
			if state == "success" {
				state = "pending"
			}
			continue
		}
		switch run.GetConclusion() {
		case "success", "neutral", "skipped":
			// Not blocking.
		default:
			return "failure"
		}
	}
	return state
}

// PostCommitStatus posts a commit status on sha under statusContext.
func (c *githubClient) PostCommitStatus(
	ctx context.Context,
	owner, repo, sha string,
	state CommitState,
	statusContext string,
) error {
	_, _, err := c.client.Repositories.CreateStatus(
		ctx,
		owner,
		repo,
		sha,
		&gogithub.RepoStatus{
			State:   gogithub.String(string(state)),
			Context: gogithub.String(statusContext),
		},
	)
	if err != nil {
		if isPermanentGitHubError(err) {
			return errors.Wrapf(
				ctx,
				ErrPermanent,
				"post commit status %q %s on %s/%s@%s: %v",
				statusContext,
				state,
				owner,
				repo,
				sha,
				err,
			)
		}
		return errors.Wrapf(
			ctx,
			err,
			"post commit status %q %s on %s/%s@%s",
			statusContext,
			state,
			owner,
			repo,
			sha,
		)
	}
	return nil
}

// SubmitReview posts a review on commitID with the given event and body.
//
// A permanent failure (401/403/404) is wrapped with ErrPermanent for the same
// reason PostCommitStatus does it: the command consumer must skip rather than
// retry a delivery that can never succeed — most often the App missing
// Pull requests: Write.
func (c *githubClient) SubmitReview(
	ctx context.Context,
	owner, repo string,
	number int,
	commitID, body string,
	event ReviewEvent,
) error {
	_, _, err := c.client.PullRequests.CreateReview(
		ctx,
		owner,
		repo,
		number,
		&gogithub.PullRequestReviewRequest{
			CommitID: gogithub.String(commitID),
			Body:     gogithub.String(body),
			Event:    gogithub.String(string(event)),
		},
	)
	if err != nil {
		if isPermanentGitHubError(err) {
			return errors.Wrapf(
				ctx,
				ErrPermanent,
				"submit %s review %s/%s#%d@%s: %v",
				event,
				owner,
				repo,
				number,
				commitID,
				err,
			)
		}
		return errors.Wrapf(
			ctx,
			err,
			"submit %s review %s/%s#%d@%s",
			event,
			owner,
			repo,
			number,
			commitID,
		)
	}
	glog.V(2).Infof(
		"submitted %s review %s/%s#%d@%s",
		event, owner, repo, number, commitID,
	)
	return nil
}

// DismissReview dismisses one review by id.
//
// Dismissing an already-dismissed review answers 404 or 422 — permanent, and
// correctly so: a redelivery of the same label-removal event must not retry
// forever. The caller treats the skip as success because the end state it
// wanted is already true.
func (c *githubClient) DismissReview(
	ctx context.Context,
	owner, repo string,
	number int,
	reviewID int64,
	message string,
) error {
	_, _, err := c.client.PullRequests.DismissReview(
		ctx,
		owner,
		repo,
		number,
		reviewID,
		&gogithub.PullRequestReviewDismissalRequest{Message: gogithub.String(message)},
	)
	if err != nil {
		if isPermanentGitHubError(err) {
			return errors.Wrapf(
				ctx,
				ErrPermanent,
				"dismiss review %d %s/%s#%d: %v",
				reviewID,
				owner,
				repo,
				number,
				err,
			)
		}
		return errors.Wrapf(
			ctx,
			err,
			"dismiss review %d %s/%s#%d",
			reviewID,
			owner,
			repo,
			number,
		)
	}
	glog.V(2).Infof("dismissed review %d %s/%s#%d", reviewID, owner, repo, number)
	return nil
}

// labelNames maps GitHub label objects to their names, skipping any with an
// empty name. Returns nil for an empty input so callers see no labels.
func labelNames(labels []*gogithub.Label) []string {
	if len(labels) == 0 {
		return nil
	}
	names := make([]string, 0, len(labels))
	for _, label := range labels {
		if name := label.GetName(); name != "" {
			names = append(names, name)
		}
	}
	return names
}

// parseOwnerRepo extracts owner and repo from a GitHub API repository URL.
// Input format: https://api.github.com/repos/{owner}/{repo}
func parseOwnerRepo(repoURL string) (owner, repo string) {
	dir, repoName := path.Split(repoURL)
	_, ownerName := path.Split(path.Clean(dir))
	return ownerName, repoName
}
