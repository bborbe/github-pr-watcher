// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package handler

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"strings"

	"github.com/bborbe/errors"
	"github.com/bborbe/github-pr-watcher/pkg/coalesce"
	"github.com/bborbe/github-pr-watcher/pkg/command"
	"github.com/bborbe/github-pr-watcher/pkg/trust"
	libhttp "github.com/bborbe/http"
	libtime "github.com/bborbe/time"
	"github.com/golang/glog"

	"github.com/bborbe/maintainer/prurl"
)

// WebhookHeader is a typed GitHub webhook header name, so header-name typos
// are caught by the type system.
type WebhookHeader string

const (
	WebhookSignatureHeader WebhookHeader = "X-Hub-Signature-256"
	WebhookEventHeader     WebhookHeader = "X-GitHub-Event"
)

// AvailableWebhookHeaders lists the webhook header names the handler reads.
var AvailableWebhookHeaders = []WebhookHeader{WebhookSignatureHeader, WebhookEventHeader}

//counterfeiter:generate -o ../../mocks/webhook_metrics.go --fake-name WebhookMetrics . WebhookMetrics

// WebhookMetrics is the narrow slice of watcher metrics the webhook handler
// records. pkg.Metrics satisfies it structurally, keeping this handler free
// of the pkg import — mirroring trigger_handler's thin dependency set.
type WebhookMetrics interface {
	IncWebhookDelivery(result string)
	IncWebhookSignatureRejected()
	ObserveWebhookDispatchLatency(seconds float64)
}

// WebhookHandler handles POST /webhook/github-pr.
// The handler is intentionally thin, mirroring SinglePRTriggerHandler: verify
// the GitHub HMAC signature, extract the PR URL from the pull_request event,
// publish a TriggerPRReviewCommand to Kafka, and return 202. All GitHub API
// access, filter evaluation, and trust logic stays in the in-pod command
// consumer (shared with /trigger), so gates 1–4 and the (repo, sha) task-ID
// dedup apply to webhook deliveries unchanged.
//
// The one decision made here is who may ask for a review by mention: that
// needs only the delivery's actor login and a static allowlist, and making it
// in the consumer would mean publishing a command for every comment anyone
// writes.
type WebhookHandler = libhttp.WithError

// NewWebhookHandler returns a handler that publishes a TriggerPRReviewCommand
// for each signature-verified pull_request webhook delivery, unless the
// coalescer holds the push for its trailing dispatch, and the do-not-merge
// gate's commands on every delivery that can change the label state, plus the
// task-link status on every delivery that can change the PR body.
//
// It also publishes a mention-triggered TriggerPRReviewCommand when a trusted
// actor writes mentionHandle into a PR body, a PR comment or a review comment.
// mentionTrust decides who may ask: it is evaluated against the actor's login
// only, so it must be a login allowlist, not a chain that needs repo facts. An
// empty mentionHandle disables mention detection.
func NewWebhookHandler(
	sender command.TriggerPRReviewCommandSender,
	statusSender command.SetDoNotMergeStatusCommandSender,
	reviewSender command.SetDoNotMergeReviewCommandSender,
	taskLinkSender command.SetTaskLinkStatusCommandSender,
	coalescer coalesce.Coalescer,
	secret string,
	mentionHandle string,
	mentionTrust trust.Trust,
	metrics WebhookMetrics,
	clock libtime.CurrentDateTimeGetter,
) WebhookHandler {
	return &webhookHandler{
		sender:         sender,
		statusSender:   statusSender,
		reviewSender:   reviewSender,
		taskLinkSender: taskLinkSender,
		coalescer:      coalescer,
		secret:         secret,
		mentionHandle:  mentionHandle,
		mentionTrust:   mentionTrust,
		metrics:        metrics,
		clock:          clock,
	}
}

type webhookHandler struct {
	sender         command.TriggerPRReviewCommandSender
	statusSender   command.SetDoNotMergeStatusCommandSender
	reviewSender   command.SetDoNotMergeReviewCommandSender
	taskLinkSender command.SetTaskLinkStatusCommandSender
	coalescer      coalesce.Coalescer
	secret         string
	// mentionHandle is the literal string that asks for a review, e.g.
	// `@ben-pr-review-agent`. It is a match string, not a GitHub account:
	// GitHub neither autocompletes nor notifies it.
	mentionHandle string
	// mentionTrust gates who may ask for a review by mention. Without it any
	// account able to comment on a public repo could spend a reviewer pod.
	mentionTrust trust.Trust
	metrics      WebhookMetrics
	clock        libtime.CurrentDateTimeGetter
}

// WebhookEvent is a typed value of the X-GitHub-Event header, so the event
// names the handler dispatches on are declared once.
type WebhookEvent string

const (
	WebhookEventPing                     WebhookEvent = "ping"
	WebhookEventPullRequest              WebhookEvent = "pull_request"
	WebhookEventIssueComment             WebhookEvent = "issue_comment"
	WebhookEventPullRequestReviewComment WebhookEvent = "pull_request_review_comment"
)

// AvailableWebhookEvents lists the GitHub events the handler acts on. The
// GitHub App must subscribe to each of them; any other event is acknowledged
// and dropped.
var AvailableWebhookEvents = []WebhookEvent{
	WebhookEventPing,
	WebhookEventPullRequest,
	WebhookEventIssueComment,
	WebhookEventPullRequestReviewComment,
}

// dispatchActions are the pull_request actions worth triggering a review for.
// Everything else (labeled, closed, edited, ...) is acknowledged but dropped
// for review dispatch — the poll loop remains the backfill for anything this
// filter misses. An `edited` delivery is still re-evaluated for the task-link
// status (see taskLinkActions); it just does not start a review.
var dispatchActions = map[string]bool{
	"opened":           true,
	"reopened":         true,
	"synchronize":      true, // a push to the PR head
	"ready_for_review": true, // draft → ready
}

// gateActions are the pull_request actions that can change the do-not-merge
// gate: the label itself, plus every action that presents a head SHA the
// ruleset will evaluate.
//
// This set is deliberately SEPARATE from dispatchActions. Widening
// dispatchActions instead would start a full review on every label event —
// labelled/unlabelled never change the head, so there is nothing to review,
// but the gate must still be re-evaluated or the hold goes stale the moment
// the label moves.
//
// Both gate commands are published BEFORE shouldDispatch and never through the
// coalescer: coalescing collapses a burst of pushes into one trailing
// dispatch, which would leave a superseded head SHA without a status and
// block the merge on that SHA.
var gateActions = map[string]bool{
	"opened":           true,
	"reopened":         true,
	"synchronize":      true,
	"ready_for_review": true,
	"labeled":          true,
	"unlabeled":        true,
}

// taskLinkActions are the pull_request actions that can change the task-link
// check. The PR body is the check's only input, so `edited` is load-bearing:
// without it a body fix never re-evaluates and a body broken after passing
// stays green.
//
// This set is deliberately SEPARATE from dispatchActions (an edit must not
// trigger a full review) and from gateActions (an edit cannot change labels,
// and adding `edited` there would publish a needless do-not-merge status and
// CHANGES_REQUESTED review on every title/body edit). labelled/unlabelled are
// absent because they cannot change the body.
var taskLinkActions = map[string]bool{
	"opened":           true,
	"reopened":         true,
	"synchronize":      true,
	"ready_for_review": true,
	"edited":           true,
}

func (h *webhookHandler) ServeHTTP(
	ctx context.Context,
	resp http.ResponseWriter,
	req *http.Request,
) error {
	start := h.clock.Now()
	body, err := io.ReadAll(req.Body)
	if err != nil {
		return libhttp.WrapWithStatusCode(
			errors.Wrap(ctx, err, "read webhook body"),
			http.StatusBadRequest,
		)
	}
	if err := verifyWebhookSignature(
		ctx,
		h.secret,
		req.Header.Get(string(WebhookSignatureHeader)),
		body,
	); err != nil {
		h.metrics.IncWebhookSignatureRejected()
		return libhttp.WrapWithStatusCode(err, http.StatusUnauthorized)
	}

	switch event := WebhookEvent(req.Header.Get(string(WebhookEventHeader))); event {
	case WebhookEventPing:
		return writeWebhookAck(resp)
	case WebhookEventPullRequest:
		return h.servePullRequest(ctx, resp, body, start)
	case WebhookEventIssueComment, WebhookEventPullRequestReviewComment:
		return h.serveComment(ctx, resp, event, body, start)
	default:
		glog.V(2).Infof("webhook ignored event=%s", event)
		return writeWebhookAck(resp)
	}
}

// servePullRequest handles a pull_request delivery: the two gates first, then
// a mention in the PR body, then the automatic review dispatch.
func (h *webhookHandler) servePullRequest(
	ctx context.Context,
	resp http.ResponseWriter,
	body []byte,
	start libtime.DateTime,
) error {
	payload, err := parseWebhookPullRequestEvent(ctx, body)
	if err != nil {
		return err
	}
	// Post the do-not-merge gate commands first, and outside the coalescer:
	// the gate must be re-evaluated on every head SHA the ruleset evaluates,
	// including a push the coalescer collapses.
	if err := h.postDoNotMergeGate(ctx, payload); err != nil {
		return err
	}
	// The task-link status is published outside the coalescer for the same
	// reason: every head SHA the ruleset evaluates needs its own status.
	if err := h.postTaskLinkGate(ctx, payload); err != nil {
		return err
	}
	// A mention in the PR body replaces the automatic dispatch for this
	// delivery rather than joining it: publishing both on `opened` would start
	// two reviews of one head. It runs after the gates, which every delivery
	// owes regardless of who asked for what.
	mentioned, err := h.dispatchPullRequestMention(ctx, payload, start)
	if err != nil {
		return err
	}
	if mentioned {
		return writeWebhookDispatched(resp)
	}
	if !dispatchActions[payload.Action] {
		glog.V(2).Infof("webhook ignored action=%s", payload.Action)
		h.metrics.IncWebhookDelivery("skip")
		return writeWebhookAck(resp)
	}

	key, publish, err := h.shouldDispatch(ctx, payload)
	if err != nil {
		return libhttp.WrapWithStatusCode(err, http.StatusBadRequest)
	}
	if !publish {
		return writeWebhookDispatched(resp)
	}

	if err := h.sender.SendCommand(ctx, command.TriggerPRReviewCommand{
		URL:     payload.PullRequest.HTMLURL,
		Webhook: true,
	}); err != nil {
		return libhttp.WrapWithStatusCode(
			errors.Wrap(ctx, err, "send TriggerPRReviewCommand"),
			http.StatusBadGateway,
		)
	}
	// Only a publish that actually reached Kafka claims the head. A failed send
	// leaves it claimable, so GitHub's retry or the poll path can still emit it.
	h.coalescer.MarkEmitted(key, payload.PullRequest.Head.SHA, h.clock.Now())

	h.metrics.IncWebhookDelivery("success")
	h.metrics.ObserveWebhookDispatchLatency(h.clock.Now().Sub(start).Duration().Seconds())
	glog.V(2).Infof(
		"webhook accepted url=%s action=%s",
		payload.PullRequest.HTMLURL,
		payload.Action,
	)
	return writeWebhookDispatched(resp)
}

// mentionActions are the pull_request actions whose PR body is read for a
// mention. `opened` carries the body the author wrote; `edited` carries a
// changed one. Every other action leaves the body as it was, so reading it
// there would re-trigger on a mention that was already answered.
var mentionActions = map[string]bool{
	"opened": true,
	"edited": true,
}

// mentionRequest is one detected ask for a review: which PR, who asked, and
// where the mention was written (for the log line only).
type mentionRequest struct {
	url     string
	actor   string
	surface string
}

// dispatchPullRequestMention publishes the mention command for a pull_request
// delivery whose body newly mentions the handle. It reports true when the
// command was published, which tells the caller to skip the automatic dispatch.
//
// An untrusted actor reports false, so the delivery continues exactly as it
// would without the mention: an `edited` delivery is acknowledged as a skip,
// and an `opened` one still publishes its automatic command — which a
// mention-mode repo then suppresses in the executor. Dropping the automatic
// command here instead would change what an automatic-mode repo gets for a PR
// whose body merely contains the handle.
func (h *webhookHandler) dispatchPullRequestMention(
	ctx context.Context,
	payload webhookPullRequestEvent,
	start libtime.DateTime,
) (bool, error) {
	if !h.pullRequestBodyMentions(payload) {
		return false, nil
	}
	prInfo, err := prurl.ParsePRURL(ctx, payload.PullRequest.HTMLURL)
	if err != nil {
		return false, libhttp.WrapWithStatusCode(
			errors.Wrap(ctx, err, "parse pull_request.html_url"),
			http.StatusBadRequest,
		)
	}
	sent, err := h.sendMention(ctx, mentionRequest{
		url:     payload.PullRequest.HTMLURL,
		actor:   payload.Sender.Login,
		surface: string(WebhookEventPullRequest) + "." + payload.Action,
	}, start)
	if err != nil || !sent {
		return false, err
	}
	// On `opened` the mention command stands in for the automatic one, so it
	// takes over that command's claim on the head as well. Without the claim
	// the poll path of an automatic-mode repo would admit the same head a few
	// minutes later and publish a second review next to the mention's.
	//
	// `edited` claims nothing: its head was dispatched when it was pushed.
	if payload.Action == "opened" && payload.PullRequest.Head.SHA != "" {
		h.coalescer.MarkEmitted(
			coalesce.Key{Owner: prInfo.Owner, Repo: prInfo.Repo, Number: prInfo.Number},
			payload.PullRequest.Head.SHA,
			h.clock.Now(),
		)
	}
	return true, nil
}

// pullRequestBodyMentions reports whether this pull_request delivery is a new
// ask for a review written into the PR body.
//
// `edited` fires for title and base-branch edits too, and for body edits that
// leave an existing mention in place. Only an edit that changed the body
// (`changes.body` present) and whose previous body did not already carry the
// handle counts — otherwise fixing a typo in the title would start a review
// every time.
func (h *webhookHandler) pullRequestBodyMentions(payload webhookPullRequestEvent) bool {
	if !mentionActions[payload.Action] {
		return false
	}
	if !containsMention(payload.PullRequest.Body, h.mentionHandle) {
		return false
	}
	if payload.Action != "edited" {
		return true
	}
	return payload.Changes.Body != nil &&
		!containsMention(payload.Changes.Body.From, h.mentionHandle)
}

// serveComment handles an issue_comment or pull_request_review_comment
// delivery: a newly created comment on a pull request that mentions the handle
// asks for a review. Everything else — an edited or deleted comment, a comment
// on a plain issue, a comment without the handle — is acknowledged and dropped.
//
// Only `created` is read. An `edited` comment would need the same
// previous-body comparison the PR body gets, and a mention the author wants
// repeated is cheaper to write as a new comment.
func (h *webhookHandler) serveComment(
	ctx context.Context,
	resp http.ResponseWriter,
	event WebhookEvent,
	body []byte,
	start libtime.DateTime,
) error {
	var payload webhookCommentEvent
	if err := json.Unmarshal(body, &payload); err != nil {
		return libhttp.WrapWithStatusCode(
			errors.Wrap(ctx, err, "parse webhook payload"),
			http.StatusBadRequest,
		)
	}
	url := commentPullRequestURL(event, payload)
	if payload.Action != "created" || url == "" ||
		!containsMention(payload.Comment.Body, h.mentionHandle) {
		glog.V(3).Infof("webhook ignored event=%s action=%s", event, payload.Action)
		h.metrics.IncWebhookDelivery("skip")
		return writeWebhookAck(resp)
	}
	sent, err := h.sendMention(ctx, mentionRequest{
		url:     url,
		actor:   payload.Comment.User.Login,
		surface: string(event),
	}, start)
	if err != nil {
		return err
	}
	if !sent {
		h.metrics.IncWebhookDelivery("skip")
		return writeWebhookAck(resp)
	}
	return writeWebhookDispatched(resp)
}

// commentPullRequestURL returns the URL of the pull request a comment was
// written on, or "" when the comment is not on a pull request.
//
// GitHub models a PR conversation comment as an issue comment: the delivery
// carries `issue`, and `issue.pull_request` is present only when that issue is
// a PR. A review comment always belongs to a PR and carries `pull_request`
// directly.
func commentPullRequestURL(event WebhookEvent, payload webhookCommentEvent) string {
	if event == WebhookEventPullRequestReviewComment {
		return payload.PullRequest.HTMLURL
	}
	if payload.Issue.PullRequest == nil {
		return ""
	}
	if payload.Issue.PullRequest.HTMLURL != "" {
		return payload.Issue.PullRequest.HTMLURL
	}
	return payload.Issue.HTMLURL
}

// sendMention publishes the mention-triggered review command when the actor is
// trusted, and reports whether it was published.
//
// The command carries Force, which is what makes a mention repeatable: the
// executor salts the task identifier and the title, so a second mention on an
// unchanged head SHA produces a second review instead of colliding with the
// first, while its in-flight guard still drops a mention that arrives while
// the previous review of that head is running. It never passes through the
// coalescer — a mention is one explicit ask, not a burst to collapse.
//
// An untrusted actor is logged and dropped. This check is about who ASKED; the
// executor's own trust check on the PR author still runs on the command.
func (h *webhookHandler) sendMention(
	ctx context.Context,
	request mentionRequest,
	start libtime.DateTime,
) (bool, error) {
	trustResult, err := h.mentionTrust.IsTrusted(ctx, trust.PR{AuthorLogin: request.actor})
	if err != nil {
		return false, errors.Wrapf(ctx, err, "check mention trust for %s", request.url)
	}
	if !trustResult.Success() {
		glog.V(2).Infof(
			"webhook mention skipped, untrusted actor=%s url=%s surface=%s reason=%s",
			request.actor, request.url, request.surface, trustResult.Description(),
		)
		return false, nil
	}
	if err := h.sender.SendCommand(ctx, command.TriggerPRReviewCommand{
		URL:     request.url,
		Mention: true,
		Force:   true,
	}); err != nil {
		return false, libhttp.WrapWithStatusCode(
			errors.Wrap(ctx, err, "send mention TriggerPRReviewCommand"),
			http.StatusBadGateway,
		)
	}
	h.metrics.IncWebhookDelivery("mention")
	h.metrics.ObserveWebhookDispatchLatency(h.clock.Now().Sub(start).Duration().Seconds())
	glog.V(2).Infof(
		"webhook mention accepted url=%s actor=%s surface=%s",
		request.url, request.actor, request.surface,
	)
	return true, nil
}

// containsMention reports whether text mentions handle as a whole token,
// ignoring case. An empty handle never matches, which is what disables mention
// detection.
//
// Whole token means the characters on either side are not ones a GitHub login
// can contain, so `@ben-pr-review-agent` does not match inside
// `@ben-pr-review-agent-2` or `someone@ben-pr-review-agent`, and does match
// before punctuation, a line end or `[bot]`.
func containsMention(text string, handle string) bool {
	if handle == "" {
		return false
	}
	text = strings.ToLower(text)
	handle = strings.ToLower(handle)
	for offset := 0; offset < len(text); {
		index := strings.Index(text[offset:], handle)
		if index < 0 {
			return false
		}
		begin := offset + index
		end := begin + len(handle)
		if (begin == 0 || !isLoginChar(text[begin-1])) &&
			(end == len(text) || !isLoginChar(text[end])) {
			return true
		}
		offset = begin + 1
	}
	return false
}

// isLoginChar reports whether c can be part of a GitHub login. The underscore
// is included although GitHub logins cannot contain one, so a handle embedded
// in an identifier (`foo_@handle`, `@handle_v2`) is not read as a mention.
func isLoginChar(c byte) bool {
	return (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') || c == '-' || c == '_'
}

// postDoNotMergeGate publishes both gate commands for a delivery that can
// change the gate, wrapping a send failure as a 502. A delivery outside
// gateActions is a no-op, so ServeHTTP needs no second branch.
//
// The status command and the review command are independent: the status route
// cannot work while the App declares no Commit statuses: Write, and the review
// route is what actually holds the PR. Publishing both means the status
// context keeps its reporter wherever the permission exists, without the
// review route depending on it.
func (h *webhookHandler) postDoNotMergeGate(
	ctx context.Context,
	payload webhookPullRequestEvent,
) error {
	if !gateActions[payload.Action] {
		return nil
	}
	if err := h.sendDoNotMergeStatus(ctx, payload); err != nil {
		return libhttp.WrapWithStatusCode(
			errors.Wrap(ctx, err, "send SetDoNotMergeStatusCommand"),
			http.StatusBadGateway,
		)
	}
	if err := h.sendDoNotMergeReview(ctx, payload); err != nil {
		return libhttp.WrapWithStatusCode(
			errors.Wrap(ctx, err, "send SetDoNotMergeReviewCommand"),
			http.StatusBadGateway,
		)
	}
	return nil
}

// parseWebhookPullRequestEvent decodes a pull_request delivery and validates
// the fields every path depends on. Validate before either send: a malformed
// payload is a 400 on every action, not only on the ones that dispatch a
// review.
func parseWebhookPullRequestEvent(
	ctx context.Context,
	body []byte,
) (webhookPullRequestEvent, error) {
	var payload webhookPullRequestEvent
	if err := json.Unmarshal(body, &payload); err != nil {
		return webhookPullRequestEvent{}, libhttp.WrapWithStatusCode(
			errors.Wrap(ctx, err, "parse webhook payload"),
			http.StatusBadRequest,
		)
	}
	if payload.PullRequest.HTMLURL == "" {
		return webhookPullRequestEvent{}, libhttp.WrapWithStatusCode(
			errors.Errorf(ctx, "webhook payload missing pull_request.html_url"),
			http.StatusBadRequest,
		)
	}
	return payload, nil
}

// postTaskLinkGate publishes the task-link status command for a delivery that
// can change the PR body, wrapping a send failure as a 502. A delivery outside
// taskLinkActions is a no-op, so ServeHTTP needs no second branch.
func (h *webhookHandler) postTaskLinkGate(
	ctx context.Context,
	payload webhookPullRequestEvent,
) error {
	if !taskLinkActions[payload.Action] {
		return nil
	}
	if err := h.sendTaskLinkStatus(ctx, payload); err != nil {
		return libhttp.WrapWithStatusCode(
			errors.Wrap(ctx, err, "send SetTaskLinkStatusCommand"),
			http.StatusBadGateway,
		)
	}
	return nil
}

// sendTaskLinkStatus publishes the task-link commit-status command for this
// delivery.
//
// The body comes from the payload, not a second API read: a read issued here
// would race a rapid edit and could publish the state the PR had a moment
// ago. The executor derives success/failure from this body.
func (h *webhookHandler) sendTaskLinkStatus(
	ctx context.Context,
	payload webhookPullRequestEvent,
) error {
	if payload.PullRequest.HTMLURL == "" || payload.PullRequest.Head.SHA == "" {
		return errors.Errorf(
			ctx,
			"pull_request payload missing html_url or head.sha for action=%s",
			payload.Action,
		)
	}
	if err := h.taskLinkSender.SendCommand(ctx, command.SetTaskLinkStatusCommand{
		URL:     payload.PullRequest.HTMLURL,
		HeadSHA: payload.PullRequest.Head.SHA,
		Body:    payload.PullRequest.Body,
	}); err != nil {
		return errors.Wrap(ctx, err, "send SetTaskLinkStatusCommand")
	}
	glog.V(2).Infof(
		"webhook task-link status posted url=%s sha=%s action=%s bodyLen=%d",
		payload.PullRequest.HTMLURL,
		payload.PullRequest.Head.SHA,
		payload.Action,
		len(payload.PullRequest.Body),
	)
	return nil
}

// sendDoNotMergeStatus publishes the commit-status command for this delivery.
//
// The label set comes from the payload, not a second API read: a read issued
// here would race a rapid label/unlabel and could publish the state the PR
// had a moment ago. The executor derives success/failure from these labels.
func (h *webhookHandler) sendDoNotMergeStatus(
	ctx context.Context,
	payload webhookPullRequestEvent,
) error {
	if payload.PullRequest.HTMLURL == "" || payload.PullRequest.Head.SHA == "" {
		return errors.Errorf(
			ctx,
			"pull_request payload missing html_url or head.sha for action=%s",
			payload.Action,
		)
	}
	labels := payloadLabelNames(payload)
	if err := h.statusSender.SendCommand(ctx, command.SetDoNotMergeStatusCommand{
		URL:     payload.PullRequest.HTMLURL,
		HeadSHA: payload.PullRequest.Head.SHA,
		Labels:  labels,
	}); err != nil {
		return errors.Wrap(ctx, err, "send SetDoNotMergeStatusCommand")
	}
	glog.V(2).Infof(
		"webhook status posted url=%s sha=%s action=%s labels=%d",
		payload.PullRequest.HTMLURL,
		payload.PullRequest.Head.SHA,
		payload.Action,
		len(labels),
	)
	return nil
}

// sendDoNotMergeReview publishes the review command for this delivery.
//
// Same payload, same label-set-from-the-delivery rule as the status command:
// the executor derives block/release from these labels rather than re-reading
// the PR, so a rapid label/unlabel cannot make the two states disagree.
func (h *webhookHandler) sendDoNotMergeReview(
	ctx context.Context,
	payload webhookPullRequestEvent,
) error {
	if payload.PullRequest.HTMLURL == "" || payload.PullRequest.Head.SHA == "" {
		return errors.Errorf(
			ctx,
			"pull_request payload missing html_url or head.sha for action=%s",
			payload.Action,
		)
	}
	labels := payloadLabelNames(payload)
	if err := h.reviewSender.SendCommand(ctx, command.SetDoNotMergeReviewCommand{
		URL:     payload.PullRequest.HTMLURL,
		HeadSHA: payload.PullRequest.Head.SHA,
		Labels:  labels,
	}); err != nil {
		return errors.Wrap(ctx, err, "send SetDoNotMergeReviewCommand")
	}
	glog.V(2).Infof(
		"webhook review gate posted url=%s sha=%s action=%s labels=%d",
		payload.PullRequest.HTMLURL,
		payload.PullRequest.Head.SHA,
		payload.Action,
		len(labels),
	)
	return nil
}

// payloadLabelNames extracts the PR's label names from the delivery.
func payloadLabelNames(payload webhookPullRequestEvent) []string {
	labels := make([]string, 0, len(payload.PullRequest.Labels))
	for _, label := range payload.PullRequest.Labels {
		labels = append(labels, label.Name)
	}
	return labels
}

// coalescingActions are the deliveries that represent a new push to the head.
//
// Only these go through the coalescer. Every other dispatchable action is a
// state transition — opened, reopened, ready_for_review — and may carry an
// UNCHANGED head SHA. Gating those on the head would swallow them: a draft PR's
// push is dispatched as the leading edge and dropped by the consumer's draft
// gate, then `ready_for_review` arrives with the same SHA, the coalescer sees a
// head it already emitted and publishes nothing, and the poll settles that same
// head too — so the now-ready PR is never reviewed at all.
var coalescingActions = map[string]bool{
	"synchronize": true,
}

// shouldDispatch reports whether this delivery should publish now. Trailing
// coalesce: the first push of a burst is dispatched at once, every push behind
// it collapses into one trailing dispatch, so a burst of six pushes produces
// two review records rather than five. A false return with a nil error means
// the push was coalesced and nothing is published now.
func (h *webhookHandler) shouldDispatch(
	ctx context.Context,
	payload webhookPullRequestEvent,
) (coalesce.Key, bool, error) {
	prInfo, err := prurl.ParsePRURL(ctx, payload.PullRequest.HTMLURL)
	if err != nil {
		return coalesce.Key{}, false, errors.Wrap(ctx, err, "parse pull_request.html_url")
	}
	key := coalesce.Key{Owner: prInfo.Owner, Repo: prInfo.Repo, Number: prInfo.Number}
	if !coalescingActions[payload.Action] {
		return key, true, nil
	}
	if h.coalescer.Push(
		key,
		payload.PullRequest.Head.SHA,
		payload.PullRequest.HTMLURL,
		h.clock.Now(),
	) {
		return key, true, nil
	}
	h.metrics.IncWebhookDelivery("coalesced")
	glog.V(2).Infof(
		"webhook coalesced url=%s action=%s",
		payload.PullRequest.HTMLURL,
		payload.Action,
	)
	return key, false, nil
}

// webhookPullRequestEvent is the subset of a GitHub pull_request event the
// handler reads: the action, the PR's html_url, its head SHA, its labels, its
// body, the previous body of an edit, and who caused the delivery. Labels are
// read only to derive the do-not-merge commit status; body is read to derive
// the task-link status and to detect a mention.
//
// GitHub sends "body": null for a PR with no description. encoding/json
// leaves a string field at "" for null, so no pointer type is needed.
//
// Changes.Body IS a pointer: its presence is the signal. An `edited` delivery
// carries `changes.body` only when the body was the thing edited, and its
// `from` may legitimately be the empty string.
type webhookPullRequestEvent struct {
	Action      string `json:"action"`
	PullRequest struct {
		HTMLURL string `json:"html_url"`
		Head    struct {
			SHA string `json:"sha"`
		} `json:"head"`
		Body   string `json:"body"`
		Labels []struct {
			Name string `json:"name"`
		} `json:"labels"`
	} `json:"pull_request"`
	Changes struct {
		Body *struct {
			From string `json:"from"`
		} `json:"body"`
	} `json:"changes"`
	Sender struct {
		Login string `json:"login"`
	} `json:"sender"`
}

// webhookCommentEvent is the subset of a GitHub issue_comment or
// pull_request_review_comment event the handler reads. The two events share
// `action` and `comment`; an issue comment names its PR under `issue`, a review
// comment under `pull_request`.
type webhookCommentEvent struct {
	Action string `json:"action"`
	Issue  struct {
		HTMLURL string `json:"html_url"`
		// PullRequest is present only when the issue is a pull request.
		PullRequest *struct {
			HTMLURL string `json:"html_url"`
		} `json:"pull_request"`
	} `json:"issue"`
	PullRequest struct {
		HTMLURL string `json:"html_url"`
	} `json:"pull_request"`
	Comment struct {
		Body string `json:"body"`
		User struct {
			Login string `json:"login"`
		} `json:"user"`
	} `json:"comment"`
}

// verifyWebhookSignature checks the X-Hub-Signature-256 header ("sha256=<hex>")
// against an HMAC-SHA256 of the raw body, in constant time. An empty configured
// secret rejects everything (fail closed).
func verifyWebhookSignature(
	ctx context.Context,
	secret string,
	provided string,
	body []byte,
) error {
	if secret == "" {
		return errors.Errorf(ctx, "webhook secret not configured")
	}
	if provided == "" {
		return errors.Errorf(ctx, "missing webhook signature header")
	}
	_, sigHex, found := strings.Cut(provided, "=")
	if !found || sigHex == "" {
		return errors.Errorf(ctx, "malformed webhook signature header")
	}
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write(body)
	expected := hex.EncodeToString(mac.Sum(nil))
	if !hmac.Equal([]byte(expected), []byte(sigHex)) {
		return errors.Errorf(ctx, "invalid webhook signature")
	}
	return nil
}

// writeWebhookAck acknowledges a handled-but-not-dispatched delivery (ping,
// unsupported event, non-dispatch action) with 200 so GitHub does not retry.
func writeWebhookAck(resp http.ResponseWriter) error {
	resp.WriteHeader(http.StatusOK)
	return nil
}

// writeWebhookDispatched returns 202 with {"status":"accepted"} once the
// TriggerPRReviewCommand has been published to Kafka.
func writeWebhookDispatched(resp http.ResponseWriter) error {
	resp.Header().Set("Content-Type", "application/json")
	resp.WriteHeader(http.StatusAccepted)
	return json.NewEncoder(resp).Encode(map[string]string{"status": "accepted"})
}
