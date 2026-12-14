// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"sync/atomic"

	agentlib "github.com/bborbe/agent"
	task "github.com/bborbe/agent/command/task"
	"github.com/bborbe/errors"
	"github.com/bborbe/github-pr-watcher/pkg/coalesce"
	"github.com/bborbe/github-pr-watcher/pkg/escalate"
	"github.com/bborbe/github-pr-watcher/pkg/filter"
	"github.com/bborbe/github-pr-watcher/pkg/reviewignore"
	"github.com/bborbe/github-pr-watcher/pkg/trust"
	libtime "github.com/bborbe/time"
	"github.com/golang/glog"
)

//counterfeiter:generate -o ../mocks/watcher.go --fake-name Watcher . Watcher

// Watcher polls GitHub and publishes task commands to Kafka.
type Watcher interface {
	Poll(ctx context.Context) error
}

// TaskConfig groups the per-task publishing configuration.
type TaskConfig struct {
	Stage       string
	MaxSlugLen  int
	MaxTitleLen int
	TaskSuffix  string
	// TargetVault routes the CreateTaskCommand to a specific vault controller
	// (matched verbatim against the controller's VAULT_NAME). Empty leaves
	// TargetVault unset, so the controller's legacy default-vault fallback
	// applies — preserving pre-TARGET_VAULT behaviour.
	TargetVault string
	// MaxAdditions parks PRs with more than this many added lines at
	// human_review instead of spawning a review pod. 0 disables the check.
	MaxAdditions int
	// MaxChangedFiles parks PRs touching more than this many files at
	// human_review instead of spawning a review pod. 0 disables the check.
	MaxChangedFiles int
	// HumanReviewOwner is the GitHub login stamped as the `assignee` on every
	// record this publisher parks at human_review (an oversized PR, or an
	// untrusted author's PR). Empty leaves the assignee unset — the
	// pre-change behaviour, and the reason the park path was the one
	// human_review route that reached disk with no owner while every
	// review-pod route was stamped. The value must also appear in the
	// consuming controller's HUMAN_ASSIGNEES, or its human_review chokepoint
	// clears it on the next write.
	HumanReviewOwner string
}

//counterfeiter:generate -o ../mocks/task_publisher.go --fake-name TaskPublisher . TaskPublisher

// TaskPublisher publishes create-task commands for a given PR + details pair.
// Returns true on successful publish, false on trust check failure or send failure.
type TaskPublisher interface {
	PublishCreate(ctx context.Context, pr PullRequest, taskIDStr string, details PRDetails) bool
	// PublishRedrive publishes a review task for a record that has outlived the
	// retry guard's staleness bound with no verdict at its head SHA. It differs
	// from PublishCreate in exactly two ways, both required for the command to
	// do anything:
	//
	//   - The title carries a `retry-<token>` segment. The agent controller
	//     dedups on the TITLE PATH, not on task_identifier, so a salted id with
	//     an unchanged title is rejected with ErrTaskAlreadyExists and re-runs
	//     nothing — see computePRTitle.
	//   - The publish is NOT recorded in the retry guard's ledger. Recording it
	//     would keep the ledger permanently fresh while re-drives continue, and
	//     an operator's forced /trigger on the same PR would then be suppressed
	//     as in-flight for an hour after every re-drive, which is the manual
	//     lever's whole purpose gone.
	//
	// supersededTaskID names the record this re-drive replaces — the
	// deterministic DeriveTaskID the spent run was published under. Because the
	// re-drive lands on a SIBLING record (the salted taskIDStr), the original
	// would otherwise stay parked at human_review forever with no verdict, and
	// that parked record is what keeps the unreviewed queue from draining. It is
	// recorded in the RedriveLedger so CompleteRedriven can close it once a
	// reviewer verdict at the head SHA proves the re-drive actually ran. An empty
	// supersededTaskID records nothing, which is the pre-change behaviour.
	PublishRedrive(
		ctx context.Context,
		pr PullRequest,
		taskIDStr string,
		supersededTaskID string,
		details PRDetails,
	) bool
	// CompleteRedriven closes the original record a re-drive superseded, once a
	// reviewer verdict at pr's head SHA proves the re-drive produced a review.
	//
	// The close is deliberately NOT done at publish time. Closing the original
	// when its sibling is merely published would drain the queue whether or not
	// the sibling ever ran, so a re-drive that produced no pod would read as a
	// cleared review — the hollow-green shape this whole change exists to avoid.
	// The verdict at the head SHA is the only evidence the review happened, and
	// it is what the caller passes here.
	//
	// Returns nil when nothing was outstanding for the head SHA, or when the
	// close succeeded; a non-nil error when a close WAS attempted and failed.
	//
	// The caller must not treat a failure as settled. The ledger entry is only
	// cleared on success, so the next scan retries it — but only if the caller
	// refrains from caching the PR as reviewed. A discarded error would strand
	// the superseded record permanently on the first transient send failure.
	// Idempotent: a second call after a successful close finds nothing
	// outstanding and returns nil.
	CompleteRedriven(ctx context.Context, pr PullRequest, details PRDetails) error
	// PublishOverride publishes a `pr-override` task for a labeled PR. It is
	// trusted-authors-only. Returns (handled, emitted):
	//   - handled=true: this is a trusted-author override case; the caller must
	//     NOT emit a review task for this SHA (even when the send failed —
	//     retry on the next poll). This preserves the override-only invariant
	//     that prevents an APPROVE-vs-CHANGES_REQUESTED race.
	//   - emitted=true: the override task was actually sent; the caller records
	//     it in the cursor so the override fires at most once per head SHA.
	//   - untrusted author (or trust-check error) → (false, false): the caller
	//     falls through to the normal review path (which routes untrusted →
	//     human_review).
	PublishOverride(
		ctx context.Context,
		pr PullRequest,
		taskIDStr string,
		details PRDetails,
	) (handled, emitted bool)
	// PublishMechanicalOverride publishes the mechanical `pr-override` task for
	// a qualifying trivial bot bump. The caller (the watcher's mechanical gate)
	// has already evaluated the author list, trust, the repo's two opt-in flags
	// and the file classifier, so this method performs no trust check of its
	// own. Returns true when the command was sent; false when the send failed,
	// in which case the caller records nothing so the emission is retried on
	// the next poll.
	PublishMechanicalOverride(
		ctx context.Context,
		pr PullRequest,
		taskIDStr string,
		details PRDetails,
	) bool
}

// TaskPublisherOption configures optional TaskPublisher behaviour.
type TaskPublisherOption func(*taskPublisher)

// WithPublishRecorder makes the publisher record every review task it sends in
// the retry guard's ledger, so a later forced retry for the same head SHA is
// suppressed while that review is still in flight. Without it the publisher
// records nothing.
func WithPublishRecorder(recorder PublishRecorder) TaskPublisherOption {
	return func(p *taskPublisher) {
		p.recorder = recorder
	}
}

// WithOverrideLedger makes the publisher record every pr-override it sends and
// refuse to publish a review for a head SHA that a fresh override owns. It is
// what keeps the two override-only invariants from being broken by a producer
// that does not own the mechanical decision — see OverrideLedger.
func WithOverrideLedger(ledger OverrideLedger) TaskPublisherOption {
	return func(p *taskPublisher) {
		p.overrideLedger = ledger
	}
}

// WithPublishTracker makes the publisher note every successful send on the
// shared PublishTracker, so the watcher can report a cycle that published
// nothing instead of staying silent about it.
func WithPublishTracker(tracker *PublishTracker) TaskPublisherOption {
	return func(p *taskPublisher) {
		p.tracker = tracker
	}
}

// WithRedriveLedger makes the publisher record the original task id a re-drive
// superseded, so CompleteRedriven can close that record once a verdict proves
// the re-drive ran. Nil-tolerant: a publisher built without one records
// nothing, so no original is ever closed — the pre-change behaviour.
func WithRedriveLedger(ledger RedriveLedger) TaskPublisherOption {
	return func(p *taskPublisher) {
		p.redriveLedger = ledger
	}
}

// WithCompleteSender gives the publisher a CompleteCommandSender, which is what
// actually closes a superseded record. Nil-tolerant: a publisher built without
// one publishes re-drives but closes no original, which is the pre-change
// behaviour and is logged as such.
func WithCompleteSender(sender task.CompleteCommandSender) TaskPublisherOption {
	return func(p *taskPublisher) {
		p.completeSender = sender
	}
}

// CreateCommandOption configures BuildCreateCommand without widening its
// positional parameter list for every caller: most tests omit it, and an
// omitted option must keep the emitted frontmatter byte-identical to what
// shipped before. The trigger path does pass it — a non-forced /trigger of an
// oversized PR parks exactly like the poll path, so leaving it out there would
// recreate the unowned row this option exists to remove.
type CreateCommandOption func(*createCommandOptions)

type createCommandOptions struct {
	humanReviewOwner string
}

// WithHumanReviewOwner stamps assignee on a record BuildCreateCommand parks at
// human_review — the oversized park and the untrusted-author park. Empty leaves
// assignee unset, the pre-change behaviour. The value is trimmed here because a
// stray space from a values file would otherwise produce an assignee that never
// matches the controller's HUMAN_ASSIGNEES set and is silently cleared.
func WithHumanReviewOwner(owner string) CreateCommandOption {
	return func(o *createCommandOptions) {
		o.humanReviewOwner = strings.TrimSpace(owner)
	}
}

// NewTaskPublisher returns a TaskPublisher that performs trust evaluation
// then publishes a CreateTaskCommand via the given CreateCommandSender.
func NewTaskPublisher(
	createSender task.CreateCommandSender,
	trustDecision trust.Trust,
	metrics Metrics,
	cfg TaskConfig,
	ghClient GitHubClient,
	opts ...TaskPublisherOption,
) TaskPublisher {
	p := &taskPublisher{
		createSender:  createSender,
		trustDecision: trustDecision,
		metrics:       metrics,
		cfg:           cfg,
		ghClient:      ghClient,
	}
	for _, opt := range opts {
		opt(p)
	}
	return p
}

type taskPublisher struct {
	createSender  task.CreateCommandSender
	trustDecision trust.Trust
	metrics       Metrics
	cfg           TaskConfig
	// ghClient reads the repo's `.reviewignore` so the size gate counts only
	// reviewable content. Nil-tolerant: a publisher built without one simply
	// excludes nothing.
	ghClient GitHubClient
	// recorder writes the retry guard's ledger after every successful publish.
	// Nil-tolerant: a publisher built without one records nothing, which is the
	// pre-guard behaviour.
	recorder PublishRecorder
	// overrideLedger records the pr-override this publisher sends and gates
	// reviews on it, so a producer that does not own the mechanical decision
	// cannot publish a review for a SHA an override already owns.
	// Nil-tolerant: a publisher built without one never suppresses a review,
	// which is the pre-ledger behaviour.
	overrideLedger OverrideLedger
	// tracker notes every successful publish so the watcher can tell an idle
	// publish path from a stopped one. Nil-tolerant: a publisher built without
	// one simply records nothing.
	tracker *PublishTracker
	// redriveLedger carries the original task id a re-drive superseded from the
	// publish to the verdict that proves the re-drive ran. Nil-tolerant: a
	// publisher built without one closes no original, the pre-change behaviour.
	redriveLedger RedriveLedger
	// completeSender publishes the CompleteCommand that closes a superseded
	// record. Nil-tolerant: without one a re-drive still publishes its sibling
	// and the original stays parked, which is exactly the defect this change
	// fixes — so main.go always wires it.
	completeSender task.CompleteCommandSender
}

// PublishCreate implements TaskPublisher.
func (p *taskPublisher) PublishCreate(
	ctx context.Context,
	pr PullRequest,
	taskIDStr string,
	details PRDetails,
) bool {
	return p.publishReview(ctx, pr, taskIDStr, details, publishMode{record: true})
}

// PublishRedrive implements TaskPublisher — see the interface for why the title
// must change, why the guard's ledger must not be refreshed, and why the
// superseded record is recorded rather than closed here.
func (p *taskPublisher) PublishRedrive(
	ctx context.Context,
	pr PullRequest,
	taskIDStr string,
	supersededTaskID string,
	details PRDetails,
) bool {
	if !p.publishReview(ctx, pr, taskIDStr, details, publishMode{forced: true}) {
		return false
	}
	if supersededTaskID != "" && p.redriveLedger != nil {
		p.redriveLedger.Record(ctx, RetryGuardPR{
			Owner:   pr.Owner,
			Repo:    pr.Repo,
			Number:  pr.Number,
			HeadSHA: details.HeadSHA,
		}, supersededTaskID)
		glog.Infof(
			"unreviewed redrive pending close pr=%s/%s#%d sha=%s superseded_task_id=%s"+
				" redrive_task_id=%s",
			pr.Owner, pr.Repo, pr.Number, details.HeadSHA, supersededTaskID, taskIDStr,
		)
	}
	return true
}

// CompleteRedriven implements TaskPublisher — see the interface for why the
// close is gated on a verdict rather than on the re-drive publish.
func (p *taskPublisher) CompleteRedriven(
	ctx context.Context,
	pr PullRequest,
	details PRDetails,
) error {
	guardPR := RetryGuardPR{
		Owner:   pr.Owner,
		Repo:    pr.Repo,
		Number:  pr.Number,
		HeadSHA: details.HeadSHA,
	}
	if p.redriveLedger == nil {
		return nil
	}
	originalTaskID, pending := p.redriveLedger.Pending(ctx, guardPR)
	if !pending {
		return nil
	}
	if p.completeSender == nil {
		glog.Errorf(
			"unreviewed redrive clear skipped: no complete sender wired pr=%s/%s#%d"+
				" sha=%s superseded_task_id=%s",
			pr.Owner, pr.Repo, pr.Number, details.HeadSHA, originalTaskID,
		)
		return errors.Errorf(
			ctx,
			"unreviewed redrive clear skipped: no complete sender wired superseded_task_id=%s",
			originalTaskID,
		)
	}
	identifier := agentlib.TaskIdentifier(originalTaskID)
	if err := identifier.Validate(ctx); err != nil {
		glog.Errorf(
			"unreviewed redrive clear failed: bad task id pr=%s/%s#%d sha=%s"+
				" superseded_task_id=%s err=%v",
			pr.Owner, pr.Repo, pr.Number, details.HeadSHA, originalTaskID, err,
		)
		return errors.Wrapf(ctx, err, "unreviewed redrive clear: bad task id %s", originalTaskID)
	}
	cmd := task.CompleteCommand{
		TaskIdentifier: identifier,
		TargetVault:    p.cfg.TargetVault,
	}
	if err := p.completeSender.SendCommand(ctx, cmd); err != nil {
		glog.Errorf(
			"unreviewed redrive clear failed: send pr=%s/%s#%d sha=%s"+
				" superseded_task_id=%s err=%v",
			pr.Owner, pr.Repo, pr.Number, details.HeadSHA, originalTaskID, err,
		)
		return errors.Wrapf(ctx, err, "unreviewed redrive clear: send %s", originalTaskID)
	}
	p.redriveLedger.Clear(ctx, guardPR)
	glog.Infof(
		"unreviewed redrive cleared original task_id=%s from=human_review to=done"+
			" pr=%s/%s#%d sha=%s",
		originalTaskID, pr.Owner, pr.Repo, pr.Number, details.HeadSHA,
	)
	return nil
}

// publishMode selects the two things a review publish can do differently: salt
// the title with a retry token (forced), and record the publish in the retry
// guard's ledger (record).
type publishMode struct {
	forced bool
	record bool
}

// publishReview is the shared body of PublishCreate and PublishRedrive.
func (p *taskPublisher) publishReview(
	ctx context.Context,
	pr PullRequest,
	taskIDStr string,
	details PRDetails,
	mode publishMode,
) bool {
	// A review is never published for a SHA a fresh override owns.
	//
	// Returning false is the honest answer: nothing was published. The poll loop
	// then re-evaluates next poll, where its own override cursor entry handles
	// the PR; the scanner simply retries after its threshold, by which time the
	// override has either landed its APPROVE or the suppression window expired.
	if p.suppressedByOverride(ctx, pr, details) {
		return false
	}

	author := pr.AuthorLogin

	trustResult, err := p.trustDecision.IsTrusted(ctx, trust.PR{
		AuthorLogin:      author,
		HeadRepoFullName: details.HeadRepoFullName,
		BaseRepoFullName: details.BaseRepoFullName,
	})
	if err != nil {
		glog.Errorf("trust check failed pr=%s err=%v", pr.HTMLURL, err)
		p.metrics.IncPRPublished("error")
		return false
	}

	exclusion := ReviewIgnoreExclusion(ctx, p.ghClient, pr.Owner, pr.Repo, pr.Number, pr.HTMLURL)

	cmd := BuildCreateCommand(
		pr,
		details,
		taskIDStr,
		p.cfg.Stage,
		p.cfg.MaxSlugLen,
		p.cfg.MaxTitleLen,
		p.cfg.TaskSuffix,
		p.cfg.TargetVault,
		trustResult,
		mode.forced,
		p.cfg.MaxAdditions,
		p.cfg.MaxChangedFiles,
		exclusion,
		WithHumanReviewOwner(p.cfg.HumanReviewOwner),
	)

	if err := p.createSender.SendCommand(ctx, cmd); err != nil {
		glog.Errorf("publish create-task failed pr=%s err=%v", pr.HTMLURL, err)
		p.metrics.IncPRPublished("error")
		return false
	}
	// Count oversized trusted-author PRs the poll parked at human_review
	// separately from normal reviews — matches BuildCreateCommand's decision
	// (only an unforced publish parks). The parked count is how the crash fix
	// proves itself live.
	parked := ParksAtHumanReview(
		details,
		exclusion,
		p.cfg.MaxAdditions,
		p.cfg.MaxChangedFiles,
		trustResult.Success(),
		mode.forced,
	)
	if parked {
		p.metrics.IncPRPublished("parked")
	} else {
		p.metrics.IncPRPublished("create")
	}
	glog.V(2).Infof("published CreateTaskCommand pr=%s/%s#%d sha=%s taskID=%s"+
		" trusted=%t parked=%t forced=%t",
		pr.Owner, pr.Repo, pr.Number, details.HeadSHA, taskIDStr,
		trustResult.Success(), parked, mode.forced)
	p.tracker.Record()
	// A parked publish spawns no reviewer pod, so nothing is in flight for it.
	// Recording one made the guard suppress the very forced re-review the park
	// body recommends — for as long as the poll kept republishing the park,
	// because every republish refreshed the record.
	if mode.record && !parked {
		p.recordPublished(ctx, pr, taskIDStr, details)
	}
	return true
}

// recordPublished writes the retry guard's ledger entry for the review task
// this publisher just sent. Without it the ledger would only ever hold forced
// publishes, so a forced retry after a poll-path publish would find no record
// and duplicate the review that is already running.
//
// Only a publish that hands the PR to a reviewer pod records: a parked publish
// spawns none, so recording it would suppress a forced re-review while nothing
// is in flight.
func (p *taskPublisher) recordPublished(
	ctx context.Context,
	pr PullRequest,
	taskIDStr string,
	details PRDetails,
) {
	if p.recorder == nil {
		return
	}
	p.recorder.RecordPublish(ctx, RetryGuardPR{
		Owner:   pr.Owner,
		Repo:    pr.Repo,
		Number:  pr.Number,
		HeadSHA: details.HeadSHA,
	}, taskIDStr)
}

// ReviewIgnoreExclusion reads the repo's `.reviewignore` and computes what it
// excludes from a PR's size-gate counts. prURL is used only for log context.
//
// Every failure path returns the zero Exclusion — nothing excluded. That is
// the safe direction: an unreadable `.reviewignore` can then only park a PR
// that would otherwise review, never review a PR that should have parked.
//
// The per-file GitHub call is made only when the repo actually has patterns,
// so a repo that never opted in costs exactly one extra API call per PR (the
// contents lookup, which 404s) rather than two.
func ReviewIgnoreExclusion(
	ctx context.Context,
	ghClient GitHubClient,
	owner, repo string,
	number int,
	prURL string,
) Exclusion {
	if ghClient == nil {
		return Exclusion{}
	}
	matcher, err := ghClient.GetReviewIgnore(ctx, owner, repo)
	if err != nil {
		glog.Errorf("get %s failed pr=%s err=%v", reviewignore.Filename, prURL, err)
		return Exclusion{}
	}
	if matcher == nil || matcher.Empty() {
		return Exclusion{}
	}
	files, err := ghClient.ListPRFiles(ctx, owner, repo, number)
	if err != nil {
		glog.Errorf(
			"list pr files for %s failed pr=%s err=%v",
			reviewignore.Filename,
			prURL,
			err,
		)
		return Exclusion{}
	}
	exclusion := ComputeExclusion(files, matcher)
	glog.V(3).Infof(
		"%s excluded additions=%d files=%d pr=%s/%s#%d",
		reviewignore.Filename,
		exclusion.Additions,
		exclusion.Files,
		owner,
		repo,
		number,
	)
	return exclusion
}

// PublishOverride implements TaskPublisher. It emits a `pr-override` task only
// for trusted authors; an untrusted author is skipped (no task, no
// human_review routing) because untrusted PRs are never auto-reviewed and thus
// have no bot verdict to override.
func (p *taskPublisher) PublishOverride(
	ctx context.Context,
	pr PullRequest,
	taskIDStr string,
	details PRDetails,
) (handled, emitted bool) {
	trustResult, err := p.trustDecision.IsTrusted(ctx, trust.PR{
		AuthorLogin:      pr.AuthorLogin,
		HeadRepoFullName: details.HeadRepoFullName,
		BaseRepoFullName: details.BaseRepoFullName,
	})
	if err != nil {
		// Trust-check error: fall through to the review path (which hits the
		// same error and emits nothing), rather than silently swallowing the PR.
		glog.Errorf("override trust check failed pr=%s err=%v", pr.HTMLURL, err)
		p.metrics.IncPRPublished("error")
		return false, false
	}
	if !trustResult.Success() {
		glog.V(2).Infof("override skipped, untrusted author pr=%s", pr.HTMLURL)
		p.metrics.IncPRPublished("override_skipped")
		return false, false
	}

	cmd := BuildOverrideCommand(
		pr,
		details,
		taskIDStr,
		p.cfg.Stage,
		p.cfg.MaxSlugLen,
		p.cfg.MaxTitleLen,
		p.cfg.TaskSuffix,
		p.cfg.TargetVault,
	)

	if err := p.createSender.SendCommand(ctx, cmd); err != nil {
		// Trusted author: this IS an override case (handled), but the send
		// failed so nothing was emitted. Returning handled=true keeps the
		// caller from emitting a review task for this SHA; emitted=false leaves
		// the override untracked so it retries on the next poll.
		glog.Errorf("publish override task failed pr=%s err=%v", pr.HTMLURL, err)
		p.metrics.IncPRPublished("error")
		return true, false
	}
	glog.V(2).Infof("published override CreateTaskCommand pr=%s/%s#%d sha=%s taskID=%s",
		pr.Owner, pr.Repo, pr.Number, details.HeadSHA, taskIDStr)
	p.metrics.IncPRPublished("override")
	p.tracker.Record()
	p.recordOverride(ctx, pr, taskIDStr, details)
	return true, true
}

// PublishMechanicalOverride implements TaskPublisher. The watcher's mechanical
// gate has already evaluated every qualifying condition, so this method only
// builds and sends the command — there is no second trust check.
func (p *taskPublisher) PublishMechanicalOverride(
	ctx context.Context,
	pr PullRequest,
	taskIDStr string,
	details PRDetails,
) bool {
	cmd := BuildMechanicalOverrideCommand(
		pr,
		details,
		taskIDStr,
		p.cfg.Stage,
		p.cfg.MaxSlugLen,
		p.cfg.MaxTitleLen,
		p.cfg.TaskSuffix,
		p.cfg.TargetVault,
	)

	if err := p.createSender.SendCommand(ctx, cmd); err != nil {
		glog.Errorf("publish mechanical override task failed pr=%s err=%v", pr.HTMLURL, err)
		p.metrics.IncPRPublished("error")
		return false
	}
	// Deliberately not V-gated: the spec's post-deploy check greps for this
	// line, so it must be emitted at the default log level.
	glog.Infof("mechanical override pr=%s/%s#%d sha=%s rule=%s",
		pr.Owner, pr.Repo, pr.Number, details.HeadSHA, overrideReasonTrivialBotBump)
	p.metrics.IncPRPublished("override_mechanical")
	p.tracker.Record()
	p.recordOverride(ctx, pr, taskIDStr, details)
	return true
}

// suppressedByOverride reports whether a fresh override owns this head SHA, and
// records the refusal when it does.
//
// The poll loop already knows the answer — it is the producer that made the
// mechanical decision — but the unreviewed scanner and the trigger executor
// reach their publish paths without that knowledge, and a review published for
// an override-owned SHA spends exactly the reviewer pod the override exists to
// save. Observed twice in the first measured population: kafka-topic-reader#26
// (the executor, 44 s after the override) and alert#29 (the scanner, 30 min
// after it).
func (p *taskPublisher) suppressedByOverride(
	ctx context.Context,
	pr PullRequest,
	details PRDetails,
) bool {
	if p.overrideLedger == nil {
		return false
	}
	if !p.overrideLedger.Suppressed(ctx, RetryGuardPR{
		Owner: pr.Owner, Repo: pr.Repo, Number: pr.Number, HeadSHA: details.HeadSHA,
	}) {
		return false
	}
	glog.V(2).Infof(
		"review suppressed, override owns this sha pr=%s/%s#%d sha=%s",
		pr.Owner, pr.Repo, pr.Number, details.HeadSHA,
	)
	p.metrics.IncPRPublished("override_owns_sha")
	return true
}

// recordOverride notes the override against its head SHA so no producer
// publishes a review for it while the override is still in flight. It is a
// no-op when no ledger is configured.
func (p *taskPublisher) recordOverride(
	ctx context.Context,
	pr PullRequest,
	taskIDStr string,
	details PRDetails,
) {
	if p.overrideLedger == nil {
		return
	}
	p.overrideLedger.Record(ctx, RetryGuardPR{
		Owner: pr.Owner, Repo: pr.Repo, Number: pr.Number, HeadSHA: details.HeadSHA,
	}, taskIDStr)
}

// NewWatcher returns a Watcher that polls GitHub and publishes commands.
func NewWatcher(
	ghClient GitHubClient,
	publisher TaskPublisher,
	metrics Metrics,
	cursorPath string,
	startTime libtime.DateTime,
	scope string,
	taskCreationFilter filter.TaskCreationFilter,
	sideEffectFilter filter.TaskCreationFilter,
	overrideLabel string,
	autoMergeLabel string,
	trivialAutoMergeEnabled bool,
	mechanicalOverrideAuthors []string,
	trustDecision trust.Trust,
	unreviewedScanner UnreviewedScanner,
	coalescer coalesce.Coalescer,
	currentDateTime libtime.CurrentDateTimeGetter,
	opts ...WatcherOption,
) Watcher {
	w := &watcher{
		ghClient:                  ghClient,
		publisher:                 publisher,
		metrics:                   metrics,
		cursorPath:                cursorPath,
		startTime:                 startTime,
		scope:                     scope,
		taskCreationFilter:        taskCreationFilter,
		sideEffectFilter:          sideEffectFilter,
		overrideLabel:             overrideLabel,
		autoMergeLabel:            autoMergeLabel,
		trivialAutoMergeEnabled:   trivialAutoMergeEnabled,
		mechanicalOverrideAuthors: mechanicalOverrideAuthors,
		trustDecision:             trustDecision,
		unreviewedScanner:         unreviewedScanner,
		coalescer:                 coalescer,
		currentDateTime:           currentDateTime,
	}
	for _, opt := range opts {
		opt(w)
	}
	return w
}

type watcher struct {
	ghClient           GitHubClient
	publisher          TaskPublisher
	metrics            Metrics
	cursorPath         string
	startTime          libtime.DateTime
	scope              string
	taskCreationFilter filter.TaskCreationFilter
	// sideEffectFilter bounds the labeled side-effect pass (processLabeledPRs).
	// Deliberately narrower than taskCreationFilter: the draft and repo-allowlist
	// gates still apply — a dev watcher must not act on repos outside its
	// allowlist, whatever labels they carry — but the age, bot-author and
	// WIP-title gates do not, because those exist to bound review-task creation
	// and the whole point of the pass is to reach PRs the cursor window aged out.
	sideEffectFilter filter.TaskCreationFilter
	// overrideLabel is the PR label that triggers an override task. Empty
	// disables the override path entirely.
	overrideLabel string
	// autoMergeLabel is the PR label that opts the PR into GitHub-native
	// auto-merge. When present on a trusted author's PR, the watcher arms
	// auto-merge (EnableAutoMerge) so GitHub merges once checks + required
	// reviews are green. Empty disables the auto-merge path entirely.
	autoMergeLabel string
	// trivialAutoMergeEnabled turns on the automatic trivial-PR flow: when a
	// repo opts in via `.maintainer.yaml` `autoMerge.trivial` and the PR is
	// mechanically trivial (stage-1 allow-list; the LLM stage-2 fallback is a
	// follow-up), the watcher applies the auto-merge label itself instead of
	// waiting for the author to. Off by default; the flag is the fleet-wide
	// kill switch for the LABELLING path in addition to the per-repo
	// `.maintainer.yaml` gate. It does not govern the mechanical override:
	// that path labels and arms itself, and its only switch is an empty
	// MECHANICAL_OVERRIDE_AUTHORS list — an operator stopping mechanical
	// approvals in an incident must empty that list, not clear this flag.
	trivialAutoMergeEnabled bool
	// mechanicalOverrideAuthors is the exact, case-sensitive set of GitHub
	// logins that may be approved without an LLM review when the repo has
	// opted in. It is NOT BOT_ALLOWLIST (which means "skip entirely") and NOT
	// the trusted-authors list (which means "may be reviewed and may be
	// armed"). Empty means nobody qualifies — the off switch, with no
	// separate enable flag.
	mechanicalOverrideAuthors []string
	// trustDecision gates auto-merge arming to trusted authors (the label
	// alone is insufficient — an untrusted author must not be able to opt
	// any PR into auto-merge).
	trustDecision trust.Trust
	// unreviewedScanner reports open PRs still waiting for a reviewer-bot
	// review. It runs once per poll, after the cursor is saved, and never
	// fails the poll — see UnreviewedScanner.
	unreviewedScanner UnreviewedScanner
	// coalescer bounds how many review records a burst of pushes to one PR can
	// create. It is the same instance the webhook receiver consults, so the two
	// emit paths cannot each admit a record for the same burst.
	coalescer coalesce.Coalescer
	// currentDateTime is the injected clock the coalescer's hold window is
	// measured against.
	currentDateTime libtime.CurrentDateTimeGetter
	// escalator publishes auto-merge refusals to the operator. Nil means
	// refusals stay log-and-counter only, which is the pre-escalation
	// behaviour and what the watcher's own tests exercise by default.
	escalator escalate.Escalator
	// publishTracker is the shared count of successful publishes. Nil means no
	// liveness line is emitted, which is the pre-tracker behaviour.
	publishTracker *PublishTracker
	// idleCycles counts consecutive poll cycles that published nothing, so the
	// silence line carries how long the path has been quiet, not just that this
	// cycle was.
	idleCycles atomic.Int64
}

// WatcherOption configures optional watcher dependencies without widening the
// positional constructor every caller (and every test) has to restate.
type WatcherOption func(*watcher)

// WithEscalator wires the auto-merge refusal escalator. Without it, a refusal
// is logged and counted but never reaches the operator — the silent hold this
// change exists to remove.
func WithEscalator(escalator escalate.Escalator) WatcherOption {
	return func(w *watcher) {
		w.escalator = escalator
	}
}

// WithWatcherPublishTracker wires the tracker the publisher records on, so the
// watcher can log a cycle that published nothing for any PR. Without it no
// liveness line is emitted.
func WithWatcherPublishTracker(tracker *PublishTracker) WatcherOption {
	return func(w *watcher) {
		w.publishTracker = tracker
	}
}

// rateLimitRemainingForGauge returns the value to publish to the gauge at the
// end of a poll. Prefers the transport-captured remaining (updated by any
// core-API call during the cycle); when it is still 0 — a search-only cycle
// with no open PRs makes no core calls, so the gauge would otherwise sit at
// the "unpopulated" sentinel and falsely read as quota exhaustion — falls back
// to the GET /rate_limit core reading (one lightweight core call).
func (w *watcher) rateLimitRemainingForGauge(ctx context.Context) int {
	if remaining := w.ghClient.RateLimitRemaining(); remaining > 0 {
		return remaining
	}
	remaining, err := w.ghClient.GetRateLimitCoreRemaining(ctx)
	if err != nil {
		glog.V(2).Infof("rate-limit probe failed, gauge stays 0: %v", err)
		return 0
	}
	return remaining
}

func (w *watcher) Poll(ctx context.Context) error {
	publishedBefore, _ := w.publishTracker.Snapshot()
	// Runs on every exit path: a cycle that aborted still published nothing,
	// and the silence is the fact this line exists to report.
	defer func() { w.logPublishLiveness(publishedBefore) }()

	cursorState, err := LoadCursor(ctx, w.cursorPath, w.startTime)
	if err != nil {
		return errors.Wrapf(ctx, err, "load cursor")
	}
	// Publish the shared-token remaining quota on every exit path (success,
	// rate-limited abort, github-error abort) so the rate_limit_remaining
	// gauge tracks the last API response's X-RateLimit-Remaining — the alert
	// surface for quota exhaustion before the fleet-wide 403 stall.
	defer w.metrics.SetRateLimitRemaining(w.rateLimitRemainingForGauge(ctx))

	allPRs, abortReason := w.fetchAllPRs(ctx, cursorState.LastUpdatedAt)
	if abortReason != "" {
		w.metrics.IncPollCycle(abortReason)
		return nil
	}

	select {
	case <-ctx.Done():
		return nil
	default:
	}

	maxUpdatedAt, sideEffectsRun := w.processPRs(ctx, &cursorState, allPRs)

	// Side-effect pass, deliberately outside the cursor window above. That
	// window is `updated:>=cursor` and the cursor only ever advances, so a PR
	// that has stopped being updated — a stale branch, which is exactly the
	// population these side effects exist for — is never fetched by the main
	// loop again. Re-query by label so a labeled PR stays reachable however
	// old it is. PRs already handled above are skipped, not re-run.
	w.processLabeledPRs(ctx, sideEffectsRun)

	if maxUpdatedAt.After(cursorState.LastUpdatedAt) {
		cursorState.LastUpdatedAt = maxUpdatedAt
	}

	if err := SaveCursor(ctx, w.cursorPath, cursorState); err != nil {
		glog.Errorf("failed to save cursor err=%v", err)
	}
	// Unreviewed-PR scan runs after the cursor is persisted so a slow scan
	// never delays it, and before the cycle is counted successful so the
	// scan's outcome never changes the poll result. A scan skipped here (a
	// main-search abort returns earlier) is intended: the previous gauge
	// values stay in place.
	w.unreviewedScanner.Scan(ctx)
	w.metrics.IncPollCycle("success")
	return nil
}

// logPublishLiveness turns a cycle that published nothing into a statement
// rather than an absence.
//
// The publish path used to report only what it published, so a cycle that
// emitted nothing was indistinguishable from a watcher with no work: measured
// 2026-11-07, zero publishes for any PR across the 30 minutes to 17:52 while
// the unreviewed scanner kept listing bborbe/nuke#1104. The line carries the
// duration of the silence and the population that was owed a review, so
// "nothing to do" and "nothing happened" read differently.
//
// The population is the scanner's candidate count, NOT the raw search count: a
// PR sitting at the `updated:>=cursor` boundary is returned on every cycle and
// legitimately produces nothing (already published, filtered, or in flight), so
// keying the line on the search count would fire it every cycle on a healthy
// watcher and bury the signal it exists to carry.
func (w *watcher) logPublishLiveness(publishedBefore int64) {
	if w.publishTracker == nil {
		return
	}
	publishedAfter, last := w.publishTracker.Snapshot()
	if publishedAfter > publishedBefore {
		w.idleCycles.Store(0)
		return
	}
	idleCycles := w.idleCycles.Add(1)
	candidates := 0
	if w.unreviewedScanner != nil {
		candidates = w.unreviewedScanner.LastCandidates()
	}
	if candidates == 0 {
		return
	}
	idleFor := "never"
	if !last.IsZero() {
		idleFor = w.currentDateTime.Now().Sub(last).String()
	}
	glog.Infof(
		"publish path silent: 0 publishes this cycle candidates=%d last_publish=%s idle_cycles=%d",
		candidates, idleFor, idleCycles,
	)
}

// fetchAllPRs paginates GitHub search results. Returns (prs, "") on success,
// or (nil, reason) where reason is "github_error" or "rate_limited" if the caller should abort.
func (w *watcher) fetchAllPRs(
	ctx context.Context,
	since libtime.DateTime,
) ([]PullRequest, string) {
	page := 1
	var allPRs []PullRequest

	for {
		select {
		case <-ctx.Done():
			glog.V(2).Infof("fetchAllPRs cancelled before page search")
			return nil, ""
		default:
		}

		result, err := w.ghClient.SearchPRs(ctx, w.scope, since, page)
		if err != nil {
			glog.Errorf("github search failed err=%v", err)
			return nil, "github_error"
		}

		allPRs = append(allPRs, result.PullRequests...)

		if !result.HasNextPage {
			break
		}
		page = result.NextPage
	}
	return allPRs, ""
}

// processPRs iterates over fetched PRs, publishes commands, and returns the max updated-at seen
// plus the set of PRs whose side effects (update-branch, auto-merge, supersede) already ran this
// poll — processLabeledPRs skips those so no side effect executes twice in one cycle.
// It rebuilds HeadSHAs from only the current open-PR batch, pruning closed/merged PRs.
// Each (PR, SHA) pair produces at most one CreateTaskCommand across all poll cycles.
//
// Design note on cursor preservation for filter-skipped and details-fetch-error PRs:
//
// CRITICAL ASSUMPTION: the controller deduplicates incoming CreateTaskCommands by their
// task_identifier (UUID5). If the controller does NOT dedup, every transient filter toggle
// or transient GetPRDetails failure will produce a duplicate vault file on the next poll.
// VERIFY this assumption against the controller code before merging — search for the
// command consumer's idempotency check; if absent, this design must change to preserve
// per-PR cursor entries (which would require extending the cursor schema with the
// (owner, repo, number) tuple, since UUID5 is not reversible).
//
// Given the assumption holds, we accept that transient filter or fetch failures will cause
// the watcher to re-publish a CreateTaskCommand for the same (PR, SHA) on the next successful
// poll, and rely on controller dedup to make this a no-op. This matches the recovery path
// already documented in the spec failure-mode row "Watcher restart with empty cursor sees a
// PR whose head SHA already has a vault file" — same mechanism, slightly different trigger.
func (w *watcher) processPRs(
	ctx context.Context,
	cursorState *Cursor,
	allPRs []PullRequest,
) (libtime.DateTime, map[string]struct{}) {
	maxUpdatedAt := cursorState.LastUpdatedAt
	prDetailsCache := make(map[string]PRDetails)
	newHeadSHAs := make(map[string]string, len(allPRs))
	sideEffectsRun := make(map[string]struct{}, len(allPRs))
	var deferFloor libtime.DateTime
	deferFloorSet := false

	for _, pr := range allPRs {
		select {
		case <-ctx.Done():
			glog.V(2).Infof("poll cancelled during processPRs at pr %d", pr.Number)
			return maxUpdatedAt, sideEffectsRun
		default:
		}

		outcome := w.processPR(
			ctx, pr, cursorState, newHeadSHAs, prDetailsCache, sideEffectsRun,
		)
		if outcome.deferred {
			if !deferFloorSet || pr.UpdatedAt.Before(deferFloor) {
				deferFloor = pr.UpdatedAt
				deferFloorSet = true
			}
		}
		if outcome.handled && outcome.updatedAt.After(maxUpdatedAt) {
			maxUpdatedAt = outcome.updatedAt
		}
	}

	// A deferred PR is owed another attempt, and a deferral writes no cursor
	// entry, so the search window is the only thing that can bring it back. That
	// window is `updated:>=cursor` and inclusive, so clamping the cursor to the
	// earliest deferred PR keeps it in range. Without the clamp any other PR
	// updated later in this same batch would push the cursor past it and the PR
	// would never be fetched again — no review and no override, permanently,
	// because the unreviewed scanner that would otherwise notice is off unless
	// REVIEWER_BOT_LOGINS is configured.
	if deferFloorSet && maxUpdatedAt.After(deferFloor) {
		maxUpdatedAt = deferFloor
	}

	cursorState.HeadSHAs = newHeadSHAs
	return maxUpdatedAt, sideEffectsRun
}

// prKey identifies a PR for the cursor and side-effect bookkeeping.
func prKey(pr PullRequest) string {
	return fmt.Sprintf("%s/%s#%d", pr.Owner, pr.Repo, pr.Number)
}

// processLabeledPRs runs the side-effect half of processPR over every open PR
// carrying the auto-merge label, with no cursor bound.
//
// Why a separate pass: the main loop only sees PRs the search returns, and
// that search is `updated:>=cursor` against a cursor that only ever advances
// (see Poll). A branch goes stale precisely by not being touched, so its
// updated-at falls behind the cursor and the PR leaves the window for good —
// which makes update-branch, auto-merge and supersede unreachable for exactly
// the population they exist to serve. Querying by label has no such blind
// spot: a labeled PR stays reachable for as long as the label is present.
//
// sideEffectFilter — not taskCreationFilter — bounds this pass. The repo
// allowlist and draft gates still apply, because a dev watcher must not act on
// repos outside its allowlist however they are labeled; the age, bot-author and
// WIP-title gates do not, since those bound review-task creation and reaching
// cursor-aged PRs is the entire point. The trust gate inside each try* call
// remains the boundary that decides whether anything actually happens.
//
// skip holds PRs whose side effects already ran in the main loop this poll;
// they are not repeated. Failures never abort the poll.
func (w *watcher) processLabeledPRs(
	ctx context.Context,
	skip map[string]struct{},
) {
	if w.autoMergeLabel == "" {
		return
	}
	prs, reason := w.fetchLabeledPRs(ctx)
	if reason != "" {
		glog.Warningf("labeled pr fetch failed reason=%s", reason)
		return
	}
	prDetailsCache := make(map[string]PRDetails)
	for _, pr := range prs {
		select {
		case <-ctx.Done():
			return
		default:
		}
		if _, ok := skip[prKey(pr)]; ok {
			continue
		}
		if w.sideEffectFilter != nil && w.sideEffectFilter.Skip(filter.PR{
			AuthorLogin: pr.AuthorLogin,
			IsDraft:     pr.IsDraft,
			Title:       pr.Title,
			UpdatedAt:   pr.UpdatedAt,
			RepoKey:     pr.RepoKey(),
		}) {
			glog.V(3).Infof("labeled pass skipping pr=%s/%s#%d reason=filtered",
				pr.Owner, pr.Repo, pr.Number)
			continue
		}
		details, err := w.fetchPRDetails(ctx, pr, prDetailsCache)
		if err != nil {
			glog.Errorf(
				"get pr details failed pr=%s/%s#%d err=%v",
				pr.Owner,
				pr.Repo,
				pr.Number,
				err,
			)
			continue
		}
		if details.HeadSHA == "" {
			glog.Warningf(
				"missing head SHA for pr=%s/%s#%d, skipping",
				pr.Owner,
				pr.Repo,
				pr.Number,
			)
			continue
		}
		if w.trySupersedeDepBump(ctx, pr, details) {
			// Closed: the branch-freshness and arming steps below both target a
			// PR that no longer exists to act on.
			continue
		}
		w.tryUpdateBranch(ctx, pr, details)
		w.tryAutoMerge(ctx, pr, details)
	}
}

// fetchLabeledPRs paginates the labeled-PR search. Returns (prs, "") on
// success, or (nil, reason) mirroring fetchAllPRs.
func (w *watcher) fetchLabeledPRs(ctx context.Context) ([]PullRequest, string) {
	page := 1
	var allPRs []PullRequest

	for {
		select {
		case <-ctx.Done():
			glog.V(2).Infof("fetchLabeledPRs cancelled before page search")
			return nil, ""
		default:
		}

		result, err := w.ghClient.SearchLabeledPRs(ctx, w.scope, w.autoMergeLabel, page)
		if err != nil {
			glog.Errorf("github labeled search failed err=%v", err)
			return nil, "github_error"
		}

		allPRs = append(allPRs, result.PullRequests...)

		if !result.HasNextPage {
			break
		}
		page = result.NextPage
	}
	return allPRs, ""
}

// processPR processes a single PR: filter → fetch details → override-or-review.
// It returns handled when the PR was settled (override emitted, review deduped,
// or review published), and deferred when the mechanical-override gate could not
// be evaluated — nothing published, no cursor entry written, and the caller must
// keep the cursor from advancing past it. Anything else is unhandled and must
// not advance the cursor for its own sake. cursorState and newHeadSHAs are
// mutated in place.
func (w *watcher) processPR(
	ctx context.Context,
	pr PullRequest,
	cursorState *Cursor,
	newHeadSHAs map[string]string,
	prDetailsCache map[string]PRDetails,
	sideEffectsRun map[string]struct{},
) prOutcome {
	if w.taskCreationFilter.Skip(
		filter.PR{
			AuthorLogin: pr.AuthorLogin,
			IsDraft:     pr.IsDraft,
			Title:       pr.Title,
			UpdatedAt:   pr.UpdatedAt,
			RepoKey:     pr.RepoKey(),
		},
	) {
		glog.V(3).Infof("skipping pr=%s/%s#%d reason=filtered", pr.Owner, pr.Repo, pr.Number)
		w.metrics.IncPRPublished("skipped")
		// Filtered PRs do not contribute entries to newHeadSHAs. If the PR was previously
		// published, its SHA-based cursor entry is pruned here and will be re-created on
		// the next successful (non-filtered) poll — controller dedup prevents a duplicate file.
		return prOutcome{}
	}

	details, err := w.fetchPRDetails(ctx, pr, prDetailsCache)
	if err != nil {
		glog.Errorf("get pr details failed pr=%s/%s#%d err=%v", pr.Owner, pr.Repo, pr.Number, err)
		// Same rationale as filtered PRs: cannot preserve old SHA-based entry without
		// knowing the SHA. Transient error → re-publish on next poll → controller deduplicates.
		return prOutcome{}
	}

	// Fail-closed: if head SHA is absent, skip this PR on this poll.
	if details.HeadSHA == "" {
		glog.Warningf("missing head SHA for pr=%s/%s#%d, skipping", pr.Owner, pr.Repo, pr.Number)
		return prOutcome{}
	}

	// Automatic trivial flow: when the repo opted in via `.maintainer.yaml`
	// `autoMerge.trivial` and the PR is mechanically trivial, apply the
	// auto-merge label so the arming path below picks it up this poll. Never
	// merges directly — GitHub-native auto-merge on green executes the merge
	// (never-merge boundary held). The author-applied label is not needed.
	if w.trivialAutoMergeEnabled && !slices.Contains(pr.Labels, w.autoMergeLabel) &&
		w.maybeLabelTrivial(ctx, pr) {
		pr.Labels = append(pr.Labels, w.autoMergeLabel)
	}

	// The side effects below are recorded so processLabeledPRs — which runs
	// outside the cursor window and covers a superset of these PRs — does not
	// repeat them in the same poll.
	sideEffectsRun[prKey(pr)] = struct{}{}

	// Supersession: a dep-bump PR that has gone dirty is retired rather than
	// refreshed — see trySupersedeDepBump for why merging master in cannot
	// resolve it. Runs before the branch-freshness step so the abort path owns
	// the dirty-dep-bump case outright; tryUpdateBranch skips that same case.
	//
	// A successful close ends this PR's processing. Continuing would arm
	// auto-merge against a closed PR and then publish a mechanical override for
	// it — an APPROVE on something that can never merge, which is what
	// bborbe/agent-pi#36 measured two seconds after the close.
	if w.trySupersedeDepBump(ctx, pr, details) {
		taskIDStr := DerivePRTaskID(pr, details.HeadSHA).String()
		cursorState.HeadSHAs[taskIDStr] = details.HeadSHA
		newHeadSHAs[taskIDStr] = details.HeadSHA
		return prOutcome{updatedAt: pr.UpdatedAt, handled: true}
	}

	// Branch freshness: a labeled, trusted PR whose head branch has gone stale
	// against its base cannot be merged by GitHub-native auto-merge however
	// green it is — master moving strands it. Refresh the branch first, then
	// (re-)arm below; arming is idempotent, so ordering update-branch ahead of
	// it lets a single poll both refresh the branch and re-arm. Side effect
	// only; the review path continues unchanged.
	w.tryUpdateBranch(ctx, pr, details)

	// Auto-merge arming: a trusted author carrying the auto-merge label opts
	// the PR into GitHub-native auto-merge. Side effect only — the review path
	// continues unchanged below (the ruleset's required review must still
	// approve before GitHub merges).
	w.tryAutoMerge(ctx, pr, details)

	// Override path: a trusted author carrying the override label gets a
	// `pr-override` task INSTEAD of a review task for this SHA. Emitting both
	// would race — the review could post CHANGES_REQUESTED after the override's
	// APPROVE and re-block merge. tryOverride returns false (no label, untrusted
	// author, or send error) → fall through to the normal review path.
	if w.tryOverride(ctx, pr, details, cursorState.HeadSHAs, newHeadSHAs) {
		return prOutcome{updatedAt: pr.UpdatedAt, handled: true}
	}

	// Mechanical override: a qualifying trivial bot bump gets an approve instead
	// of a review for this SHA. Emitting both would race — a review could post
	// CHANGES_REQUESTED after the override's APPROVE and re-block merge.
	if outcome := w.mechanicalOverrideOutcome(
		ctx, pr, details, cursorState, newHeadSHAs,
	); outcome.handled {
		return outcome
	}

	taskIDStr := DerivePRTaskID(pr, details.HeadSHA).String()

	if _, exists := cursorState.HeadSHAs[taskIDStr]; exists {
		// Same (PR, SHA) already spawned — no-op.
		glog.V(3).Infof(
			"no change, skipping pr=%s/%s#%d sha=%s taskID=%s",
			pr.Owner, pr.Repo, pr.Number, details.HeadSHA, taskIDStr,
		)
		newHeadSHAs[taskIDStr] = details.HeadSHA
		return prOutcome{updatedAt: pr.UpdatedAt, handled: true}
	}

	if w.settledByMentionMode(ctx, pr, details, taskIDStr, cursorState, newHeadSHAs) {
		return prOutcome{updatedAt: pr.UpdatedAt, handled: true}
	}

	// New (PR, SHA) pair — publish a fresh CreateTaskCommand.
	return w.publishReviewOutcome(ctx, pr, details, taskIDStr, cursorState, newHeadSHAs)
}

// settledByMentionMode reports whether the automatic review of this new
// (PR, SHA) pair is withheld because the repo's `.maintainer.yaml` sets
// `prReviewer.triggerMode: mention`. Such a repo is reviewed only when a
// trusted author mentions the reviewer, which arrives through the webhook
// path, never through this loop.
//
// It sits at the last step before the review publish, on purpose. Everything
// above it in processPR has already run and is left alone: the trivial
// auto-merge label, the dep-bump supersede, update-branch, auto-merge arming,
// the override label and the mechanical override are each their own opt-in or
// their own explicit ask, none of them is an LLM review, and a repo that
// turned automatic reviews off did not thereby turn those off.
//
// The pair is recorded in the cursor exactly as a published one is. Settled is
// the honest state — nothing further is owed for this head by this loop — and
// without the entry a PR sitting at the inclusive cursor boundary would be
// re-read, re-logged and re-counted on every cycle. The consequence: a repo
// switched back to automatic gets poll-path reviews from the next push on; a
// head that waited through mention mode is picked up by the unreviewed scanner
// once the repo is automatic again.
//
// A config that cannot be read fails open inside MentionMode, so this returns
// false and the review is published as it always was.
func (w *watcher) settledByMentionMode(
	ctx context.Context,
	pr PullRequest,
	details PRDetails,
	taskIDStr string,
	cursorState *Cursor,
	newHeadSHAs map[string]string,
) bool {
	if !MentionMode(ctx, w.ghClient, pr.Owner, pr.Repo) {
		return false
	}
	glog.V(2).Infof(
		"mention mode, no automatic review pr=%s/%s#%d sha=%s",
		pr.Owner, pr.Repo, pr.Number, details.HeadSHA,
	)
	w.metrics.IncPRPublished("mention_mode")
	cursorState.HeadSHAs[taskIDStr] = details.HeadSHA
	newHeadSHAs[taskIDStr] = details.HeadSHA
	return true
}

// publishReviewOutcome applies the coalescer's decision for a new (PR, SHA) pair
// and publishes the review record when the decision allows it.
func (w *watcher) publishReviewOutcome(
	ctx context.Context,
	pr PullRequest,
	details PRDetails,
	taskIDStr string,
	cursorState *Cursor,
	newHeadSHAs map[string]string,
) prOutcome {
	switch decision := w.admitReview(pr, details); decision {
	case coalesce.Settled:
		// A record for this head was already published by the webhook path.
		// Nothing is owed, and the cursor MUST advance: mapping this to the
		// deferral outcome instead would pin the search window to this PR for
		// the process lifetime, re-fetching it and everything newer every poll.
		glog.V(2).Infof(
			"already emitted pr=%s/%s#%d sha=%s",
			pr.Owner, pr.Repo, pr.Number, details.HeadSHA,
		)
		cursorState.HeadSHAs[taskIDStr] = details.HeadSHA
		newHeadSHAs[taskIDStr] = details.HeadSHA
		return prOutcome{updatedAt: pr.UpdatedAt, handled: true}
	case coalesce.Hold:
		// Deferred, not handled: nothing was published and no cursor entry was
		// written, so the cursor must be clamped to this PR or the next search
		// window would never return it and the trailing review would be lost.
		glog.V(2).Infof(
			"coalesced pr=%s/%s#%d sha=%s", pr.Owner, pr.Repo, pr.Number, details.HeadSHA,
		)
		w.metrics.IncPRPublished("coalesced")
		return prOutcome{deferred: true}
	}
	if w.publisher.PublishCreate(ctx, pr, taskIDStr, details) {
		w.coalescer.MarkEmitted(
			coalesce.Key{Owner: pr.Owner, Repo: pr.Repo, Number: pr.Number},
			details.HeadSHA,
			w.currentDateTime.Now(),
		)
		// Update cursorState in-place so duplicate PR entries in the same poll batch
		// are deduplicated without a second create publish.
		cursorState.HeadSHAs[taskIDStr] = details.HeadSHA
		newHeadSHAs[taskIDStr] = details.HeadSHA
		return prOutcome{updatedAt: pr.UpdatedAt, handled: true}
	}

	return prOutcome{}
}

// admitReview asks the coalescer what to do with this head. Trailing coalesce:
// a push that lands while the PR is still moving is held for the trailing
// dispatch instead of becoming its own record. The same coalescer instance
// gates the webhook path, so a burst cannot gain a third record here after the
// webhook already emitted one.
func (w *watcher) admitReview(pr PullRequest, details PRDetails) coalesce.Decision {
	return w.coalescer.Admit(
		coalesce.Key{Owner: pr.Owner, Repo: pr.Repo, Number: pr.Number},
		details.HeadSHA,
		details.UpdatedAt,
		w.currentDateTime.Now(),
	)
}

// mechanicalOverrideOutcome runs the mechanical-override attempt and owns the
// deferral bookkeeping that goes with it.
//
// A deferral is the one outcome that must neither review nor advance the cursor:
// nothing was published, so the PR is still owed a decision, and the only thing
// that brings it back is the next search window — which is why processPRs holds
// the cursor at a deferred PR. The count is bounded so a gate that never becomes
// readable, a revoked token or a changed permission, cannot pin that window
// forever. On exhaustion the PR takes the review the pre-change code always gave
// it: a reviewer pod spent, but far better than a PR nobody looks at again.
func (w *watcher) mechanicalOverrideOutcome(
	ctx context.Context,
	pr PullRequest,
	details PRDetails,
	cursorState *Cursor,
	newHeadSHAs map[string]string,
) prOutcome {
	key := deferralKey(pr, details.HeadSHA)
	switch w.tryMechanicalOverride(ctx, pr, details, cursorState.HeadSHAs, newHeadSHAs) {
	case overrideHandled:
		delete(cursorState.Deferrals, key)
		return prOutcome{updatedAt: pr.UpdatedAt, handled: true}
	case overrideDeferred:
		cursorState.Deferrals[key]++
		if cursorState.Deferrals[key] <= maxDeferralAttempts {
			glog.Infof(
				"mechanical override: gate could not be evaluated, deferring pr=%s/%s#%d attempt=%d",
				pr.Owner,
				pr.Repo,
				pr.Number,
				cursorState.Deferrals[key],
			)
			return prOutcome{updatedAt: pr.UpdatedAt, handled: true, deferred: true}
		}
		glog.Warningf(
			"mechanical override: gate still unreadable after %d attempts, falling through to review pr=%s/%s#%d",
			maxDeferralAttempts,
			pr.Owner,
			pr.Repo,
			pr.Number,
		)
	}
	delete(cursorState.Deferrals, key)
	return prOutcome{}
}

// tryOverride handles the override path for one PR. It returns true when the PR
// was handled as an override (the caller then skips the review path for this
// SHA). It returns false — leaving the caller to fall through to the normal
// review path — when there is no override label, the label is absent, the
// author is untrusted, or publishing failed. On a successful (or already-seen)
// override it records the override task-id in both cursor maps so the override
// fires at most once per head SHA. cursorHeadSHAs and newHeadSHAs are maps
// (reference types); mutating them here updates the caller's cursor.
func (w *watcher) tryOverride(
	ctx context.Context,
	pr PullRequest,
	details PRDetails,
	cursorHeadSHAs map[string]string,
	newHeadSHAs map[string]string,
) bool {
	if w.overrideLabel == "" || !slices.Contains(pr.Labels, w.overrideLabel) {
		return false
	}
	overrideID := DerivePRTaskIDOverride(pr, details.HeadSHA).String()
	if _, exists := cursorHeadSHAs[overrideID]; exists {
		glog.V(3).Infof(
			"override already emitted, skipping pr=%s/%s#%d sha=%s",
			pr.Owner, pr.Repo, pr.Number, details.HeadSHA,
		)
		newHeadSHAs[overrideID] = details.HeadSHA
		return true
	}
	handled, emitted := w.publisher.PublishOverride(ctx, pr, overrideID, details)
	if emitted {
		// Record the override task-id only when it was actually sent, so a
		// send failure retries next poll instead of being deduped away.
		cursorHeadSHAs[overrideID] = details.HeadSHA
		newHeadSHAs[overrideID] = details.HeadSHA
	}
	return handled
}

// tryMechanicalOverride emits the mechanical override task for a qualifying
// trivial bot bump. It returns true when the PR is handled (override emitted,
// already emitted for this SHA, or the send failed) — the caller then skips the
// review path for this SHA, preserving the override-only invariant that avoids
// the APPROVE-vs-CHANGES_REQUESTED race. It returns overrideNotHandled when the
// PR does not qualify, so the caller falls through to the normal review.
//
// The override task-id is the same one tryOverride uses, so both override kinds
// share one dedupe entry per (PR, head SHA). A failed send records nothing, so
// the emission retries on the next poll.
//
// A qualifying PR is labelled with the auto-merge label and armed for
// GitHub-native auto-merge in the same poll that publishes the approve. A
// failed label write returns overrideNotHandled so the caller reviews the PR
// this poll instead — an approve never lands without its arming. A failed arming
// after a successful label write does not change the return value: the label is
// present, so the next poll's tryAutoMerge retries the arming.
func (w *watcher) tryMechanicalOverride(
	ctx context.Context,
	pr PullRequest,
	details PRDetails,
	cursorHeadSHAs map[string]string,
	newHeadSHAs map[string]string,
) overrideOutcome {
	overrideID := DerivePRTaskIDOverride(pr, details.HeadSHA).String()
	if _, exists := cursorHeadSHAs[overrideID]; exists {
		glog.V(3).Infof(
			"mechanical override already emitted, skipping pr=%s/%s#%d sha=%s",
			pr.Owner, pr.Repo, pr.Number, details.HeadSHA,
		)
		newHeadSHAs[overrideID] = details.HeadSHA
		return overrideHandled
	}
	// Dedupe is checked before the gate: the gate costs two uncached GitHub
	// reads, and a SHA that was already handled must not pay for them on every
	// poll. The only ordering the design needs is label-before-publish.
	//
	// A SHA that already carries a review task is never overridden afterwards:
	// a review and an override for the same commit race, and the review could
	// post CHANGES_REQUESTED after the approve. This is reachable through a
	// transient label-write failure on an earlier poll.
	if _, exists := cursorHeadSHAs[DerivePRTaskID(pr, details.HeadSHA).String()]; exists {
		glog.V(3).Infof(
			"mechanical override skipped, review already emitted pr=%s/%s#%d sha=%s",
			pr.Owner, pr.Repo, pr.Number, details.HeadSHA,
		)
		return overrideNotHandled
	}
	// A gate that could not be evaluated is NOT a rejection. Returning deferred
	// means "emit nothing for this PR this poll" — the caller skips the review
	// path AND holds the cursor back so the PR stays in the next search window.
	// Falling through to a review instead would write a review-task cursor entry
	// and permanently block the override for this SHA (see the
	// review-already-emitted guard above), so a single transient read failure
	// would cost a full LLM review forever.
	switch w.qualifiesForMechanicalOverride(ctx, pr, details) {
	case overrideIndeterminate:
		return overrideDeferred
	case overrideDoesNotQualify:
		return overrideNotHandled
	}
	// Label and arm before publishing the approve: an approve that can never
	// merge because nothing armed the PR is the stranded-approve failure this
	// feature exists to remove. The gate guarantees a non-empty auto-merge
	// label, so no second emptiness check is needed.
	//
	// A failed label write returns false so the caller falls through to a
	// normal review this poll — an approve must never land without its arming.
	// That fall-through cannot later become an override of the same SHA: the
	// review-task cursor entry makes tryMechanicalOverride skip it.
	// A failed arming after a successful label write is tolerated: the label is
	// now present, so the next poll's tryAutoMerge path retries and succeeds.
	// When the label is already present, tryAutoMerge already ran earlier in
	// this poll and armed the PR; re-arming is skipped here for the same reason.
	if !slices.Contains(pr.Labels, w.autoMergeLabel) {
		if err := w.ghClient.AddLabel(
			ctx, pr.Owner, pr.Repo, pr.Number, w.autoMergeLabel,
		); err != nil {
			glog.Errorf("mechanical override: add label failed pr=%s err=%v", pr.HTMLURL, err)
			w.metrics.IncPRPublished("error")
			return overrideNotHandled
		}
		// Arm through the one arming path, so the trust check, the log line and
		// the auto_merge counter stay in a single place. The label is present by
		// now, which is exactly what tryAutoMerge requires. A failure here is
		// tolerated: the label persists, so the next poll retries the arming.
		pr.Labels = append(pr.Labels, w.autoMergeLabel)
		w.tryAutoMerge(ctx, pr, details)
	}
	if w.publisher.PublishMechanicalOverride(ctx, pr, overrideID, details) {
		cursorHeadSHAs[overrideID] = details.HeadSHA
		newHeadSHAs[overrideID] = details.HeadSHA
	}
	// Handled whether or not the send succeeded: a failed send must not fall
	// through to a review for this SHA, and the unset cursor retries next poll.
	return overrideHandled
}

// MergeState is a GitHub REST merge-state value, typed so a state-name typo is
// caught by the compiler rather than silently never matching.
//
// The set below is deliberately partial: it names only the states the watcher
// reasons about, not GitHub's full vocabulary (`clean`, `blocked`, `unstable`,
// and `unknown` are all real values that simply never drive a decision here).
// An unrecognized value is never stale, which is the safe default.
type MergeState string

const (
	// MergeStateBehind is a head branch behind its base with no conflict —
	// the case update-branch resolves.
	MergeStateBehind MergeState = "behind"
	// MergeStateDirty is a PR whose merge commit cannot be created (a real
	// conflict). update-branch does not resolve it.
	MergeStateDirty MergeState = "dirty"
)

// AvailableMergeStates lists every merge state the watcher acts on.
var AvailableMergeStates = []MergeState{MergeStateBehind, MergeStateDirty}

// staleMergeState reports whether a merge state means the head branch is out
// of date against its base.
//
// Behind is the mechanical case update-branch resolves. Dirty is included
// because GitHub computes mergeability lazily and caches it, so a dirty
// reading can be stale; the attempt is cheap and a real conflict simply fails.
// Unknown is deliberately excluded — it means GitHub has not computed the
// state yet, so acting on it would fire an update-branch call on every poll
// until the state settles.
func staleMergeState(state MergeState) bool {
	return state == MergeStateBehind || state == MergeStateDirty
}

// tryUpdateBranch merges the base branch into the head branch of a labeled PR
// from a trusted author whose branch has gone stale against its base. Side
// effect only — the caller continues regardless.
//
// This closes the residue the arming path cannot: a PR that was APPROVED and
// green when opened turns `behind` (or `dirty`) as soon as master moves, and
// GitHub-native auto-merge cannot fire until the branch is current again. The
// watcher performs only the mechanical half — GitHub still executes the merge,
// holding the same never-merge boundary as tryAutoMerge.
//
// Gated on the same population as tryAutoMerge: the auto-merge label plus a
// trusted author. A PR already opted into auto-merge is exactly the PR whose
// staleness strands the loop, so no separate per-repo opt-in is required.
//
// `dirty` means a real conflict, which update-branch cannot resolve — it
// merges base into head, so a conflicting merge fails. A failure is logged and
// the caller continues normally; the conflicting-dep-bump case belongs to the
// update-go abort-and-reemit policy, not here.
//
// Failures never block the review path: like tryAutoMerge this is a side
// effect, and the caller continues regardless.
func (w *watcher) tryUpdateBranch(
	ctx context.Context,
	pr PullRequest,
	details PRDetails,
) {
	if w.autoMergeLabel == "" || !slices.Contains(pr.Labels, w.autoMergeLabel) {
		return
	}
	// A dirty dep-bump PR is the abort-and-reemit case, not a refresh case —
	// merging master in cannot resolve it (see isSupersededDepBump). Let the
	// abort path own that PR outright rather than attempting an update that
	// will 422.
	if isSupersededDepBump(pr, details) {
		return
	}
	if !staleMergeState(details.MergeableState) {
		return
	}
	trustResult, err := w.trustDecision.IsTrusted(ctx, trust.PR{
		AuthorLogin:      pr.AuthorLogin,
		HeadRepoFullName: details.HeadRepoFullName,
		BaseRepoFullName: details.BaseRepoFullName,
	})
	if err != nil {
		glog.Errorf("update-branch trust check failed pr=%s err=%v", pr.HTMLURL, err)
		w.metrics.IncPRPublished("error")
		return
	}
	if !trustResult.Success() {
		glog.V(2).Infof("update-branch skipped, untrusted author pr=%s", pr.HTMLURL)
		w.metrics.IncPRPublished("update_branch_skipped")
		return
	}
	if err := w.ghClient.UpdateBranch(ctx, pr.Owner, pr.Repo, pr.Number); err != nil {
		// Expected for a genuinely conflicting (`dirty`) PR — update-branch
		// resolves staleness, not conflicts. Logged, not fatal.
		glog.V(2).Infof("update branch failed pr=%s/%s#%d state=%s err=%v",
			pr.Owner, pr.Repo, pr.Number, details.MergeableState, err)
		w.metrics.IncPRPublished("update_branch_failed")
		return
	}
	glog.V(2).Infof("updated branch pr=%s/%s#%d state=%s",
		pr.Owner, pr.Repo, pr.Number, details.MergeableState)
	w.metrics.IncPRPublished("update_branch")
}

// updateGoBranchPrefix is the head-branch prefix the update-go agent gives its
// dep-bump PRs (`fix/update-go-<sha>`). Verified across five live PRs
// (go-skeleton #107/#104/#103, alert-controller #11, notification #1); the
// agent's non-dep-bump work uses ordinary prefixes like `feature/…`.
const updateGoBranchPrefix = "fix/update-go-"

// botLoginSuffix is how GitHub renders an App's login in the API
// (`ben-s-go-updater-dev[bot]`), as opposed to the `app/<slug>` form the web
// UI shows.
const botLoginSuffix = "[bot]"

// depBumpSupersededComment explains the close on the PR itself, so the
// supersession is legible to whoever finds it later rather than reading as an
// arbitrary closure.
const depBumpSupersededComment = "Closing as superseded: this dependency-bump PR conflicts with a release that " +
	"renamed `## Unreleased` in CHANGELOG.md. That conflict is structural — every bump edits the same region — " +
	"so the branch cannot be refreshed by merging master in.\n\n" +
	"A fresh bump off current master replaces it. The update-go watcher emits one task per repo HEAD ref, and " +
	"master moving is what put this PR in conflict."

// isSupersededDepBump reports whether pr is an update-go dep-bump PR that a
// conflicting merge has stranded — the case the abort-and-reemit policy exists
// for.
//
// Both identity conditions are required:
//   - the head branch carries the update-go prefix, and
//   - the author is an App (`<slug>[bot]`).
//
// The author check is what holds the task's Out-of-Scope boundary: a
// human-authored PR is never auto-closed, however it happens to be named.
//
// `dirty` is required because that is the state abort-and-reemit resolves and
// update-branch cannot — DIRTY means the merge commit cannot be created, so
// merging base into head fails. `behind` belongs to tryUpdateBranch, which is
// strictly cheaper: it keeps the PR and its review.
func isSupersededDepBump(pr PullRequest, details PRDetails) bool {
	if !strings.HasPrefix(details.HeadRef, updateGoBranchPrefix) {
		return false
	}
	if !strings.HasSuffix(pr.AuthorLogin, botLoginSuffix) {
		return false
	}
	return details.MergeableState == MergeStateDirty
}

// trySupersedeDepBump retires a dep-bump PR that a conflicting merge has
// stranded, so the update-go pipeline can replace it with a fresh one off
// current master.
//
// Why close rather than refresh: the CHANGELOG fold race. A release renames
// `## Unreleased`, and every open dep-bump PR edits that same region, so the
// conflict is structural — update-branch merges base into head and a
// conflicting merge fails. Regenerating off current master is the only
// resolution that does not require hand-editing a generated file.
//
// The successor arrives on its own: the update-go watcher emits one task per
// repo HEAD ref, and master having moved is precisely what made this PR dirty,
// so a fresh task (and PR) follows.
//
// Gated on the same trusted-author check as the rest of the watcher — an
// untrusted author's PR is left alone, never closed.
//
// Failures never block the review path: the caller continues regardless.
// It reports whether it closed the PR. A closed PR has nothing left to review,
// to arm or to override, so the caller must stop rather than continue into the
// override path — an override published for a PR the watcher itself just closed
// posts an APPROVE against something that can never merge (bborbe/agent-pi#36).
// Only a SUCCESSFUL close stops the caller: a failed close leaves the PR open,
// so the review path still runs and the documented "failures never block the
// review path" contract holds.
func (w *watcher) trySupersedeDepBump(
	ctx context.Context,
	pr PullRequest,
	details PRDetails,
) bool {
	if !isSupersededDepBump(pr, details) {
		return false
	}
	trustResult, err := w.trustDecision.IsTrusted(ctx, trust.PR{
		AuthorLogin:      pr.AuthorLogin,
		HeadRepoFullName: details.HeadRepoFullName,
		BaseRepoFullName: details.BaseRepoFullName,
	})
	if err != nil {
		glog.Errorf("abort-and-reemit trust check failed pr=%s err=%v", pr.HTMLURL, err)
		w.metrics.IncPRPublished("error")
		return false
	}
	if !trustResult.Success() {
		glog.V(2).Infof("abort-and-reemit skipped, untrusted author pr=%s", pr.HTMLURL)
		w.metrics.IncPRPublished("dep_bump_skipped")
		return false
	}
	if err := w.ghClient.ClosePR(
		ctx, pr.Owner, pr.Repo, pr.Number, depBumpSupersededComment,
	); err != nil {
		glog.Errorf("close superseded dep-bump pr failed pr=%s/%s#%d err=%v",
			pr.Owner, pr.Repo, pr.Number, err)
		w.metrics.IncPRPublished("error")
		return false
	}
	glog.V(2).Infof("closed superseded dep-bump pr=%s/%s#%d", pr.Owner, pr.Repo, pr.Number)
	w.metrics.IncPRPublished("dep_bump_superseded")
	return true
}

// tryAutoMerge arms GitHub-native auto-merge for a labeled PR from a trusted
// author. It does nothing — leaving the caller to continue normally — when the
// auto-merge path is disabled (empty label), the label is absent, the author
// is untrusted, or arming failed.
//
// Arming is independent of the review path: it does NOT skip review. The PR
// still flows through the normal review (the ruleset requires an approving
// review before GitHub auto-merges), and GitHub's auto-merge fires only when
// both required checks and required reviews are green. Arming is idempotent
// at the GitHub API level, so re-arming an already-armed PR on a later poll
// is a success no-op; EnableAutoMerge errors are logged and the review path
// continues.
func (w *watcher) tryAutoMerge(
	ctx context.Context,
	pr PullRequest,
	details PRDetails,
) {
	if w.autoMergeLabel == "" || !slices.Contains(pr.Labels, w.autoMergeLabel) {
		return
	}
	trustResult, err := w.trustDecision.IsTrusted(ctx, trust.PR{
		AuthorLogin:      pr.AuthorLogin,
		HeadRepoFullName: details.HeadRepoFullName,
		BaseRepoFullName: details.BaseRepoFullName,
	})
	if err != nil {
		glog.Errorf("auto-merge trust check failed pr=%s err=%v", pr.HTMLURL, err)
		w.metrics.IncPRPublished("error")
		w.escalateRefusal(ctx, pr, details, escalate.ClassTrustCheckError, err.Error())
		return
	}
	if !trustResult.Success() {
		glog.V(2).Infof("auto-merge skipped, untrusted author pr=%s", pr.HTMLURL)
		w.metrics.IncPRPublished("auto_merge_skipped")
		w.escalateRefusal(
			ctx,
			pr,
			details,
			escalate.ClassUntrustedAuthor,
			"author is outside the trust gate",
		)
		return
	}
	if err := w.ghClient.EnableAutoMerge(ctx, pr.Owner, pr.Repo, pr.Number); err != nil {
		glog.Errorf("enable auto-merge failed pr=%s/%s#%d err=%v",
			pr.Owner, pr.Repo, pr.Number, err)
		w.metrics.IncPRPublished("error")
		// Arming an already-mergeable PR is refused by GitHub, not a
		// refusal to report: nothing is blocking it. Escalating it would
		// break the negative control (a green, approved PR must emit zero
		// escalations).
		if !isAlreadyCleanAutoMergeError(err) {
			w.escalateRefusal(
				ctx,
				pr,
				details,
				escalate.ClassEnableAutoMergeError,
				err.Error(),
			)
		}
		return
	}
	glog.V(2).Infof("armed auto-merge pr=%s/%s#%d", pr.Owner, pr.Repo, pr.Number)
	w.metrics.IncPRPublished("auto_merge")
	// Armed successfully: GitHub holds the PR from here, so this is the only
	// place the watcher can see that the hold is not clearing. The counter is
	// NOT reset here — this path runs on every poll, and resetting it would
	// make the threshold unreachable. It is cleared only when the checks go
	// green (see observeHeldPR).
	w.observeHeldPR(ctx, pr, details)
}

// escalationFor builds the escalation payload for one PR and refusal class.
func escalationFor(
	pr PullRequest,
	details PRDetails,
	class escalate.Class,
	detail string,
) escalate.Escalation {
	return escalate.Escalation{
		PRURL:   pr.HTMLURL,
		Repo:    pr.Owner + "/" + pr.Repo,
		Number:  pr.Number,
		HeadSHA: details.HeadSHA,
		Class:   class,
		Detail:  detail,
	}
}

// escalateRefusal publishes one refusal, deduped per (PR, head SHA, class), and
// records the outcome. A nil escalator keeps the pre-escalation behaviour.
func (w *watcher) escalateRefusal(
	ctx context.Context,
	pr PullRequest,
	details PRDetails,
	class escalate.Class,
	detail string,
) {
	if w.escalator == nil {
		return
	}
	published, err := w.escalator.Escalate(
		ctx,
		escalationFor(pr, details, class, detail),
	)
	if err != nil {
		glog.Errorf(
			"escalate auto-merge refusal failed pr=%s class=%s err=%v",
			pr.HTMLURL,
			class,
			err,
		)
		w.metrics.IncEscalation(string(class), "error")
		return
	}
	if published {
		w.metrics.IncEscalation(string(class), "published")
		return
	}
	w.metrics.IncEscalation(string(class), "duplicate")
}

func (w *watcher) resetNotGreen(ctx context.Context, pr PullRequest) {
	if w.escalator == nil {
		return
	}
	w.escalator.Reset(ctx, pr.Owner+"/"+pr.Repo, pr.Number)
}

// observeHeldPR reports a labelled PR that GitHub is holding after the watcher
// armed it. Two refusal classes live here, and neither has a branch in the
// arming path — GitHub holds the PR, so the watcher has to go and look.
func (w *watcher) observeHeldPR(ctx context.Context, pr PullRequest, details PRDetails) {
	if w.escalator == nil {
		return
	}
	// Evaluate both refusal classes independently. A held PR frequently has BOTH
	// a failing check and a change request; returning after the review would
	// suppress checks-not-green for exactly the PRs it exists for. The episode
	// keys are per class, so each fires at most once.
	w.escalateReviewRequestChanges(ctx, pr, details)
	state, err := w.ghClient.GetCommitState(
		ctx,
		pr.Owner,
		pr.Repo,
		details.HeadSHA,
	)
	if err != nil {
		// Warning, not V(2): a failed read means the checks-not-green class
		// cannot fire this cycle, and silence would read as "all green".
		glog.Warningf("commit state read failed pr=%s err=%v", pr.HTMLURL, err)
		return
	}
	if state == string(CommitStateSuccess) {
		w.resetNotGreen(ctx, pr)
		return
	}
	published, err := w.escalator.ObserveNotGreen(
		ctx,
		escalationFor(
			pr,
			details,
			escalate.ClassChecksNotGreen,
			"combined status "+state,
		),
	)
	if err != nil {
		glog.Errorf("escalate checks-not-green failed pr=%s err=%v", pr.HTMLURL, err)
		w.metrics.IncEscalation(string(escalate.ClassChecksNotGreen), "error")
		return
	}
	if published {
		w.metrics.IncEscalation(string(escalate.ClassChecksNotGreen), "published")
		return
	}
	// A below-threshold observation and an episode duplicate both land here, so
	// this class reports "observed" rather than "duplicate": every call is one
	// poll-cycle observation of a still-non-green PR.
	w.metrics.IncEscalation(string(escalate.ClassChecksNotGreen), "observed")
}

// escalateReviewRequestChanges escalates when a reviewer's latest review on the
// current head SHA asks for changes. GitHub never merges such a PR, and without
// this the hold is invisible. It returns true when it handled the PR, so the
// caller does not also report the PR as non-green — the review is the cause.
func (w *watcher) escalateReviewRequestChanges(
	ctx context.Context,
	pr PullRequest,
	details PRDetails,
) bool {
	reviews, err := w.ghClient.ListReviews(ctx, pr.Owner, pr.Repo, pr.Number)
	if err != nil {
		glog.Warningf("list reviews failed pr=%s err=%v", pr.HTMLURL, err)
		return false
	}
	// reviewDecision is latest-verdict-per-reviewer, across ALL commits — NOT
	// per head SHA. GitHub keeps a CHANGES_REQUESTED blocking until the same
	// reviewer approves or the review is dismissed; a push does not clear it.
	// Filtering on CommitID == head would therefore skip exactly the case this
	// class exists for: reviewer asks for changes on SHA A, the author pushes
	// SHA B, the reviewer has not re-reviewed — GitHub still blocks the merge
	// and the PR would be escalated never.
	//
	// ListReviews returns reviews oldest-first, so the last write per reviewer
	// is their current verdict.
	//
	// COMMENTED and PENDING are not verdicts. Letting them overwrite would mask
	// a CHANGES_REQUESTED whenever the reviewer leaves a follow-up comment —
	// GitHub keeps the review blocking in exactly that case.
	latest := map[string]ReviewState{}
	for _, review := range reviews {
		switch review.State {
		case ReviewStateApproved, ReviewStateChangesRequested, ReviewStateDismissed:
			latest[review.AuthorLogin] = review.State
		default:
			// COMMENTED / PENDING do not change the verdict.
		}
	}
	authors := make([]string, 0, len(latest))
	for author := range latest {
		authors = append(authors, author)
	}
	slices.Sort(authors)
	for _, author := range authors {
		if latest[author] != ReviewStateChangesRequested {
			continue
		}
		w.escalateRefusal(
			ctx,
			pr,
			details,
			escalate.ClassReviewRequestChanges,
			"review by "+author+" requests changes",
		)
		return true
	}
	return false
}

// isAlreadyCleanAutoMergeError reports the one arming error that is not a
// refusal: GitHub refuses to arm a PR that is already mergeable ("Pull request
// is in clean status"), which means nothing is blocking it.
func isAlreadyCleanAutoMergeError(err error) bool {
	return strings.Contains(strings.ToLower(err.Error()), "clean status")
}

// maybeLabelTrivial applies the auto-merge label to a mechanically trivial PR
// when the repo opted in via `.maintainer.yaml` `autoMerge.trivial`. It returns
// true when the label was applied, false otherwise (not opted in, not trivial,
// or a transient error). This is the automatic counterpart to the author-applied
// label — the watcher decides triviality itself. It never merges directly: the
// label only feeds the arming path (tryAutoMerge), which delegates the merge to
// GitHub-native auto-merge on green. Callers must have already confirmed the
// label is absent.
func (w *watcher) maybeLabelTrivial(ctx context.Context, pr PullRequest) bool {
	cfg, err := w.ghClient.GetMaintainerConfig(ctx, pr.Owner, pr.Repo)
	if err != nil {
		glog.Errorf(
			"trivial auto-merge: get maintainer config failed pr=%s err=%v",
			pr.HTMLURL,
			err,
		)
		w.metrics.IncPRPublished("error")
		return false
	}
	if !cfg.AutoMerge.Trivial {
		glog.V(3).Infof("trivial auto-merge: repo not opted in pr=%s/%s", pr.Owner, pr.Repo)
		return false
	}
	files, err := w.ghClient.ListPRFiles(ctx, pr.Owner, pr.Repo, pr.Number)
	if err != nil {
		glog.Errorf("trivial auto-merge: list pr files failed pr=%s err=%v", pr.HTMLURL, err)
		w.metrics.IncPRPublished("error")
		return false
	}
	if !ClassifyTrivial(files) {
		glog.V(3).Infof("trivial auto-merge: not trivial pr=%s/%s#%d", pr.Owner, pr.Repo, pr.Number)
		w.metrics.IncPRPublished("auto_merge_not_trivial")
		return false
	}
	if err := w.ghClient.AddLabel(ctx, pr.Owner, pr.Repo, pr.Number, w.autoMergeLabel); err != nil {
		glog.Errorf("trivial auto-merge: add label failed pr=%s err=%v", pr.HTMLURL, err)
		w.metrics.IncPRPublished("error")
		return false
	}
	glog.V(2).Infof("trivial auto-merge: labeled pr=%s/%s#%d", pr.Owner, pr.Repo, pr.Number)
	w.metrics.IncPRPublished("auto_merge_labeled")
	return true
}

// overrideQualification is the three-valued answer to "may this PR be approved
// without an LLM review?". It is deliberately not a bool: "no" and "I could not
// tell" demand opposite responses from the caller, and treating them alike is
// what turned a transient read failure into a permanently spent review.
type overrideQualification int

const (
	// overrideIndeterminate means a gate could not be evaluated because a
	// GitHub read failed. The caller must publish nothing for this PR this
	// poll and retry on the next one.
	overrideIndeterminate overrideQualification = iota
	// overrideDoesNotQualify means a gate evaluated and rejected the PR. The
	// caller falls through to the normal review path.
	overrideDoesNotQualify
	// overrideQualifies means every gate passed.
	overrideQualifies
)

// overrideOutcome is what the mechanical-override path decided for one PR. It is
// three-valued for the same reason the qualification is: "handled" skips the
// review, "not handled" runs it, and "deferred" must do neither while also
// holding the cursor back so the PR is fetched again.
type overrideOutcome int

const (
	// overrideNotHandled — no override applies; the caller runs the review path.
	overrideNotHandled overrideOutcome = iota
	// overrideHandled — an override was published, or already existed for this SHA.
	overrideHandled
	// overrideDeferred — the gate could not be evaluated. Nothing was published
	// and no cursor entry was written, so the PR is owed another attempt.
	overrideDeferred
)

// maxDeferralAttempts bounds how many consecutive polls a PR may be deferred
// before it falls through to a review after all. Deferring is only safe because
// the cursor is held back, and holding it back re-fetches everything newer than
// the deferred PR on every poll — so an unreadable gate must not be able to pin
// the window indefinitely. On exhaustion the PR gets the review the pre-change
// code always gave it: worse for one pod than an override, far better than a PR
// that is never looked at again.
const maxDeferralAttempts = 3

// deferralKey identifies one (PR, head SHA) across polls for the deferral count.
// The SHA is part of the key so a push starts a fresh budget.
func deferralKey(pr PullRequest, headSHA string) string {
	return prKey(pr) + "@" + headSHA
}

// prOutcome is what processPR did with one PR, and in particular whether the
// cursor may advance past it.
type prOutcome struct {
	// updatedAt is the PR's updated-at, valid only when handled.
	updatedAt libtime.DateTime
	// handled means the PR was settled this poll: a review or override was
	// published, or already existed for this SHA.
	handled bool
	// deferred means the override gate could not be evaluated: nothing was
	// published and no cursor entry written, so the cursor must not advance past
	// this PR or the next search would never return it again.
	deferred bool
}

// qualifiesForMechanicalOverride reports whether pr is a trivial bot bump the
// operator has explicitly allowed to be approved without an LLM review.
//
// Every condition must hold, evaluated in this order with short-circuiting:
//  1. the auto-merge label is configured — an approve that cannot be armed is
//     the stranded-approve failure this feature exists to remove;
//  2. the author is on the mechanical-override list (exact, case-sensitive);
//  3. the author is trusted;
//  4. the repo opted in via both `.maintainer.yaml` flags
//     (`autoMerge.trivial` and `prReviewer.autoApprove`);
//  5. every changed file is mechanical per ClassifyTrivial.
//
// Conditions 1 and 2 precede every GitHub read, so a PR whose author is not on
// the list costs no extra API call. The function never mutates pr, writes to
// GitHub, or publishes a command.
//
// A gate that REJECTS the PR and a gate that FAILS to evaluate it are different
// answers, which is why this returns overrideQualification rather than a bool.
// A rejection is settled — the caller falls through to a normal review. A failed
// read is transient — the caller must emit nothing and retry on the next poll.
//
// Collapsing the two was a defect. A review emitted for a SHA that would later
// have qualified writes a review-task cursor entry, and the
// review-already-emitted guard then blocks the override for that SHA
// *permanently*, so one failed read cost a full LLM review forever. Observed
// 2026-10-25 on bborbe/errors#22: deferred by the webhook at 21:13:37, reviewed
// by the poll path at 21:15:39 — two minutes after the PR was created, which is
// precisely when a file listing or maintainer-config read is most likely to be
// incomplete. The PR then merged on that LLM review, spending the reviewer pod
// this feature exists to save.
func (w *watcher) qualifiesForMechanicalOverride(
	ctx context.Context,
	pr PullRequest,
	details PRDetails,
) overrideQualification {
	if w.autoMergeLabel == "" {
		return overrideDoesNotQualify
	}
	if !slices.Contains(w.mechanicalOverrideAuthors, pr.AuthorLogin) {
		glog.V(3).Infof(
			"mechanical override: author not listed pr=%s/%s#%d login=%s",
			pr.Owner, pr.Repo, pr.Number, pr.AuthorLogin,
		)
		return overrideDoesNotQualify
	}
	trustResult, err := w.trustDecision.IsTrusted(ctx, trust.PR{
		AuthorLogin:      pr.AuthorLogin,
		HeadRepoFullName: details.HeadRepoFullName,
		BaseRepoFullName: details.BaseRepoFullName,
	})
	if err != nil {
		glog.Errorf("mechanical override trust check failed pr=%s err=%v", pr.HTMLURL, err)
		return overrideIndeterminate
	}
	if !trustResult.Success() {
		glog.V(2).Infof("mechanical override skipped, untrusted author pr=%s", pr.HTMLURL)
		return overrideDoesNotQualify
	}
	cfg, err := w.ghClient.GetMaintainerConfig(ctx, pr.Owner, pr.Repo)
	if err != nil {
		glog.Errorf("mechanical override: get maintainer config failed pr=%s err=%v",
			pr.HTMLURL, err)
		w.metrics.IncPRPublished("error")
		return overrideIndeterminate
	}
	if !cfg.AutoMerge.Trivial || !cfg.PrReviewer.AutoApprove {
		glog.V(3).Infof(
			"mechanical override: repo not opted in pr=%s/%s",
			pr.Owner, pr.Repo,
		)
		return overrideDoesNotQualify
	}
	files, err := w.ghClient.ListPRFiles(ctx, pr.Owner, pr.Repo, pr.Number)
	if err != nil {
		glog.Errorf("mechanical override: list pr files failed pr=%s err=%v", pr.HTMLURL, err)
		w.metrics.IncPRPublished("error")
		return overrideIndeterminate
	}
	if !ClassifyTrivial(files) {
		glog.V(3).Infof(
			"mechanical override: not trivial pr=%s/%s#%d",
			pr.Owner, pr.Repo, pr.Number,
		)
		return overrideDoesNotQualify
	}
	return overrideQualifies
}

// createCommandTitle derives the vault title for a review record. The same call
// is repeated across BuildCreateCommand's three branches; inlined it pushed the
// function past the funlen ceiling.
func createCommandTitle(
	pr PullRequest,
	details PRDetails,
	maxSlugLen, maxTitleLen int,
	taskSuffix, retryToken string,
) string {
	return computePRTitle(
		pr.Provider(),
		pr.Owner,
		pr.Repo,
		pr.Number,
		details.HeadSHA,
		pr.Title,
		maxSlugLen,
		maxTitleLen,
		taskSuffix,
		retryToken,
	)
}

// BuildCreateCommand builds a CreateTaskCommand for a PR given its details and trust result.
// It is used by both the poll path (via PublishCreate) and the single-PR trigger handler.
//
// forced marks an operator-requested re-review (trigger with force=true). The caller has
// already salted taskIDStr via DeriveTaskIDForce; forced makes the TITLE differ too, which
// is what actually matters — the agent controller dedupes on title path, so a salted
// task_identifier alone lands on the existing review task's filename and is silently
// rejected with ErrTaskAlreadyExists (confirmed in prod, bborbe/coding#90, 2026-08-09).
func BuildCreateCommand(
	pr PullRequest,
	details PRDetails,
	taskIDStr string,
	stage string,
	maxSlugLen int,
	maxTitleLen int,
	taskSuffix string,
	targetVault string,
	trustResult trust.Result,
	forced bool,
	maxAdditions int,
	maxChangedFiles int,
	exclusion Exclusion,
	opts ...CreateCommandOption,
) task.CreateCommand {
	var options createCommandOptions
	for _, opt := range opts {
		opt(&options)
	}
	retryToken := retryTokenFor(taskIDStr, forced)
	if trustResult.Success() {
		// Park oversized PRs at human_review instead of spawning a review pod:
		// a diff past the thresholds overflows the reviewer's context window
		// (claude CLI failed: Prompt is too long → compact_error: too_few_groups),
		// so the pod would die before posting any verdict — deterministic waste.
		// The parked task needs operator reassignment to proceed. A forced
		// re-review bypasses the park: the operator explicitly requested it.
		if !forced && oversized(details, exclusion, maxAdditions, maxChangedFiles) {
			return task.CreateCommand{
				Title:          createCommandTitle(pr, details, maxSlugLen, maxTitleLen, taskSuffix, retryToken),
				TargetVault:    targetVault,
				TaskIdentifier: agentlib.TaskIdentifier(taskIDStr),
				Frontmatter: buildHumanReviewFrontmatter(
					pr,
					taskIDStr,
					stage,
					details,
					options.humanReviewOwner,
				),
				Body: buildParkedBody(pr, details, exclusion,
					maxAdditions, maxChangedFiles),
			}
		}
		return task.CreateCommand{
			Title:          createCommandTitle(pr, details, maxSlugLen, maxTitleLen, taskSuffix, retryToken),
			TargetVault:    targetVault,
			TaskIdentifier: agentlib.TaskIdentifier(taskIDStr),
			Frontmatter:    buildFrontmatter(pr, taskIDStr, stage, details),
			Body:           buildTaskBody(pr, exclusion),
		}
	}
	author := pr.AuthorLogin
	if author == "" {
		author = "(unknown)"
	}
	return task.CreateCommand{
		Title:          createCommandTitle(pr, details, maxSlugLen, maxTitleLen, taskSuffix, retryToken),
		TargetVault:    targetVault,
		TaskIdentifier: agentlib.TaskIdentifier(taskIDStr),
		Frontmatter: buildHumanReviewFrontmatter(
			pr,
			taskIDStr,
			stage,
			details,
			options.humanReviewOwner,
		),
		Body: buildUntrustedBody(author, trustResult.Description()),
	}
}

// retryTokenFor derives the title-level retry marker for a forced re-review.
// It reuses the first 8 characters of the already-salted taskIDStr so the vault
// filename points straight at its own task_identifier, and matches the 8-char
// short-SHA segment already in the title. Returns "" when not forced, keeping
// every non-forced title byte-identical to what shipped before.
func retryTokenFor(taskIDStr string, forced bool) string {
	if !forced {
		return ""
	}
	if len(taskIDStr) > 8 {
		return taskIDStr[:8]
	}
	return taskIDStr
}

// BuildOverrideCommand builds a `pr-override` CreateTaskCommand for a labeled,
// trusted-author PR. The caller (PublishOverride) guarantees trust, so there is
// no untrusted branch here. The title uses the "Override" kind so it never
// collides with the review task's vault file for the same (PR, SHA).
func BuildOverrideCommand(
	pr PullRequest,
	details PRDetails,
	taskIDStr string,
	stage string,
	maxSlugLen int,
	maxTitleLen int,
	taskSuffix string,
	targetVault string,
) task.CreateCommand {
	return task.CreateCommand{
		Title: computeTaskTitle(
			"Override",
			pr.Provider(),
			pr.Owner,
			pr.Repo,
			pr.Number,
			details.HeadSHA,
			pr.Title,
			maxSlugLen,
			maxTitleLen,
			taskSuffix,
		),
		TargetVault:    targetVault,
		TaskIdentifier: agentlib.TaskIdentifier(taskIDStr),
		Frontmatter:    buildOverrideFrontmatter(pr, taskIDStr, stage, details),
		Body:           buildOverrideBody(pr),
	}
}

// BuildMechanicalOverrideCommand builds the `pr-override` CreateTaskCommand for
// a qualifying mechanical override. It reuses BuildOverrideCommand for the
// title, task identifier, phase and clone fields — so the task path stays
// identical to the label override and the controller's title-path dedupe
// collapses the two — then stamps the reason and replaces the body.
func BuildMechanicalOverrideCommand(
	pr PullRequest,
	details PRDetails,
	taskIDStr string,
	stage string,
	maxSlugLen int,
	maxTitleLen int,
	taskSuffix string,
	targetVault string,
) task.CreateCommand {
	cmd := BuildOverrideCommand(
		pr, details, taskIDStr, stage, maxSlugLen, maxTitleLen, taskSuffix, targetVault,
	)
	cmd.Frontmatter["override_reason"] = overrideReasonTrivialBotBump
	cmd.Body = buildMechanicalOverrideBody(pr)
	return cmd
}

func (w *watcher) fetchPRDetails(
	ctx context.Context,
	pr PullRequest,
	cache map[string]PRDetails,
) (PRDetails, error) {
	cacheKey := fmt.Sprintf("%s/%s#%d", pr.Owner, pr.Repo, pr.Number)
	if details, ok := cache[cacheKey]; ok {
		return details, nil
	}
	details, err := w.ghClient.GetPRDetails(ctx, pr.Owner, pr.Repo, pr.Number)
	if err != nil {
		return PRDetails{}, errors.Wrapf(
			ctx,
			err,
			"get pr details pr=%s/%s#%d",
			pr.Owner,
			pr.Repo,
			pr.Number,
		)
	}
	cache[cacheKey] = details
	return details, nil
}

func buildTaskBody(pr PullRequest, exclusion Exclusion) string {
	repoLink := pr.RepoURL()
	return fmt.Sprintf(
		"# PR Review: %s\n\n%s\n\n**Repo:** [%s/%s](%s)\n%s",
		pr.Title,
		pr.HTMLURL,
		pr.Owner,
		pr.Repo,
		repoLink,
		buildExclusionNote(exclusion),
	)
}

func buildFrontmatter(
	pr PullRequest,
	taskIDStr, stage string,
	details PRDetails,
) agentlib.TaskFrontmatter {
	return agentlib.TaskFrontmatter{
		"task_type":       "pr-review",
		"assignee":        "pr-reviewer-agent",
		"phase":           "planning",
		"status":          "in_progress",
		"stage":           stage,
		"task_identifier": taskIDStr,
		"title":           pr.Title,
		"clone_url":       details.CloneURL,
		"ref":             details.HeadSHA,
		"base_ref":        details.BaseRef,
	}
}

func buildHumanReviewFrontmatter(
	pr PullRequest,
	taskIDStr, stage string,
	details PRDetails,
	humanReviewOwner string,
) agentlib.TaskFrontmatter {
	return agentlib.TaskFrontmatter{
		"task_type":       "pr-review",
		"assignee":        humanReviewOwner,
		"phase":           "human_review",
		"status":          "todo",
		"stage":           stage,
		"task_identifier": taskIDStr,
		"title":           pr.Title,
		"clone_url":       details.CloneURL,
		"ref":             details.HeadSHA,
		"base_ref":        details.BaseRef,
	}
}

// Exclusion is a computed result, not a constructed dependency, so the
// functions producing it (ComputeExclusion, ReviewIgnoreExclusion) are named
// for the computation rather than carrying a `New` constructor prefix.
//
// Exclusion is what a repo's `.reviewignore` removed from the size-gate
// counts. The zero value means nothing was excluded — the state for a repo
// with no `.reviewignore`, and the safe default on any fetch error, so a
// failure to read the file can only ever park more, never less.
type Exclusion struct {
	// Additions is the sum of added lines across matched files.
	Additions int
	// Files is the number of matched files.
	Files int
	// TotalAdditions is the sum of added lines across EVERY file in the PR's
	// file list, and TotalFiles is that list's length. They exist so the
	// reviewable size is derived from the same source as the exclusion:
	// GitHub's PR-level totals and its per-file list are fetched in separate
	// calls and can disagree, and subtracting a per-file sum from a larger
	// PR-level total leaves a residue that no exclusion can remove.
	TotalAdditions int
	TotalFiles     int
}

// Empty reports whether the exclusion removed nothing, so callers can skip
// reporting a line that would read "0 additions across 0 files excluded".
func (e Exclusion) Empty() bool {
	return e.Additions == 0 && e.Files == 0
}

// ComputeExclusion sums the additions and file count that matcher excludes
// across the PR's changed files. `.reviewignore` can never match itself (the
// guard lives in reviewignore.Parse), so the file's own edits always count
// toward the gate and never appear here.
func ComputeExclusion(files []PRFile, matcher reviewignore.Matcher) Exclusion {
	if matcher == nil {
		return Exclusion{}
	}
	var e Exclusion
	for _, f := range files {
		e.TotalAdditions += f.Additions
		e.TotalFiles++
		if matcher.Match(f.Filename) {
			e.Additions += f.Additions
			e.Files++
		}
	}
	return e
}

// ParksAtHumanReview reports whether a publish parks the PR at
// phase human_review instead of creating a review task a reviewer pod claims.
// It mirrors BuildCreateCommand's decision exactly — the park needs a trusted
// author, an unforced publish and an oversized reviewable diff — and exists so
// every caller that records an in-flight review can tell a parked publish
// (which spawns no pod) from a real one.
func ParksAtHumanReview(
	details PRDetails,
	exclusion Exclusion,
	maxAdditions, maxChangedFiles int,
	trustSuccess, forced bool,
) bool {
	return !forced && trustSuccess &&
		oversized(details, exclusion, maxAdditions, maxChangedFiles)
}

// oversized reports whether a PR's REVIEWABLE diff exceeds the park
// thresholds. Reviewable means net of exclusion: whatever a repo's
// `.reviewignore` matched is subtracted first, so non-reviewable content
// (vendored deps, generated mocks, dark-factory pipeline state) cannot park a
// small code change. A threshold of 0 disables that dimension (never parks on
// it). Park when either dimension is STRICTLY over its limit — a PR exactly at
// the limit still reviews normally. The check is deliberately per-dimension
// disabled rather than treat-0-as-limit, so an unset env var cannot silently
// park every PR.
func oversized(
	details PRDetails,
	exclusion Exclusion,
	maxAdditions, maxChangedFiles int,
) bool {
	additions, changedFiles := effectiveSize(details, exclusion)
	if maxAdditions > 0 && additions > maxAdditions {
		return true
	}
	if maxChangedFiles > 0 && changedFiles > maxChangedFiles {
		return true
	}
	return false
}

// effectiveSize returns the PR's reviewable added-line and changed-file counts
// after subtracting the exclusion. Both are clamped at 0: a negative count would
// silently disable the gate.
//
// When the exclusion was computed it carries the file list's own totals, and
// those win over the PR-level ones. The two sources are fetched in separate
// calls and can disagree — measured on bborbe/trading-core-backtest-agent#7,
// where the PR reported 119524 additions while its 1132 files summed to 111659
// — and subtracting a per-file sum from the larger PR-level total left 7871
// added lines on a PR whose every file was excluded, parking it forever. One
// source for the total and the exclusion is the only arithmetic that can reach
// zero.
func effectiveSize(details PRDetails, exclusion Exclusion) (int, int) {
	totalAdditions, totalFiles := details.Additions, details.ChangedFiles
	if exclusion.TotalFiles > 0 {
		totalAdditions, totalFiles = exclusion.TotalAdditions, exclusion.TotalFiles
	}
	additions := max(totalAdditions-exclusion.Additions, 0)
	changedFiles := max(totalFiles-exclusion.Files, 0)
	return additions, changedFiles
}

// buildParkedBody explains why a PR was parked at human_review and how the
// operator proceeds. Only dimensions with an enabled threshold are listed,
// so a disabled dimension never appears as a confusing "limit 0".
//
// The PR URL is stamped on its own line because the remedy this body
// recommends — a forced `/trigger?url=…` re-review — needs exactly that URL.
// Withholding it made the remedy unconstructible from the record that
// recommends it. Stamping it is safe: the park is enforced by frontmatter
// (phase human_review, no assignee), not by the body's contents, so the
// record is never dispatched to a review pod.
func buildParkedBody(
	pr PullRequest,
	details PRDetails,
	exclusion Exclusion,
	maxAdditions, maxChangedFiles int,
) string {
	additions, changedFiles := effectiveSize(details, exclusion)
	var reasons []string
	if maxAdditions > 0 {
		reasons = append(
			reasons,
			fmt.Sprintf("%d added lines (limit %d)", additions, maxAdditions),
		)
	}
	if maxChangedFiles > 0 {
		reasons = append(
			reasons,
			fmt.Sprintf("%d changed files (limit %d)", changedFiles, maxChangedFiles),
		)
	}
	return fmt.Sprintf(
		"## Oversized PR — parked for human review\n\n%s\n\nThis PR has %s, which exceeds the auto-reviewer's context budget. Spawning a review pod would overflow its context window (`claude CLI failed: Prompt is too long`) and die before posting a verdict.\n%s\nTo review anyway, request a forced re-review on github-pr-watcher: `/trigger?url=<the PR URL at the top of this record>&force=true` (the endpoint needs no token). The forced run skips only the oversized park and composes a fresh, reviewable record; a parked publish records nothing as in flight, so the forced run is not suppressed.\n\nTo dismiss, set `status: aborted`.\n",
		pr.HTMLURL,
		strings.Join(reasons, " and "),
		buildExclusionNote(exclusion),
	)
}

// buildExclusionNote renders the `.reviewignore` audit line that makes an
// exclusion visible rather than silent. It is deliberately present on BOTH the
// park body and the normal review body: reporting it only on parks would hide
// it on exactly the PRs the exclusion rescued from parking, which is the case
// the visibility control exists for. Returns an empty string when nothing was
// excluded, so repos without a `.reviewignore` see no change.
func buildExclusionNote(exclusion Exclusion) string {
	if exclusion.Empty() {
		return ""
	}
	return fmt.Sprintf(
		"\n%d additions across %d files excluded by `%s` (not counted toward the size gate, not sent to the reviewer).\n",
		exclusion.Additions,
		exclusion.Files,
		reviewignore.Filename,
	)
}

// buildOverrideFrontmatter builds the frontmatter for a `pr-override` task.
// task_type `pr-override` is what routes the task to the code-only override
// agent (which posts an APPROVE at head SHA). The phase is `execution` — a
// valid domain.TaskPhase (the vault-cli frontmatter validator rejects unknown
// phase literals); the override agent names its single phase `execution` to
// match. clone_url/ref/base_ref mirror the review task — the override agent
// needs `ref` (head SHA) to post at the right commit; the others are harmless.
func buildOverrideFrontmatter(
	pr PullRequest,
	taskIDStr, stage string,
	details PRDetails,
) agentlib.TaskFrontmatter {
	return agentlib.TaskFrontmatter{
		"task_type":       "pr-override",
		"assignee":        "pr-reviewer-agent",
		"phase":           "execution",
		"status":          "in_progress",
		"stage":           stage,
		"task_identifier": taskIDStr,
		"title":           pr.Title,
		"clone_url":       details.CloneURL,
		"ref":             details.HeadSHA,
		"base_ref":        details.BaseRef,
	}
}

func buildOverrideBody(pr PullRequest) string {
	repoLink := pr.RepoURL()
	return fmt.Sprintf(
		"# PR Override: %s\n\n%s\n\nA trusted author applied the override label. "+
			"The agent will post an APPROVE at head SHA so the false-positive review no longer blocks merge.\n\n"+
			"**Repo:** [%s/%s](%s)\n",
		pr.Title,
		pr.HTMLURL,
		pr.Owner,
		pr.Repo,
		repoLink,
	)
}

// overrideReasonTrivialBotBump is the frontmatter `override_reason` value that
// tells the review agent this override is mechanical: no LLM review ran, and
// the body names the rule. It is the only reason the watcher emits today.
const overrideReasonTrivialBotBump = "trivial-bot-bump"

// buildMechanicalOverrideBody renders the body for a mechanical override. It
// deliberately never mentions the override label: no human applied it, so
// reusing the label wording would misreport why the approve was posted.
func buildMechanicalOverrideBody(pr PullRequest) string {
	repoLink := pr.RepoURL()
	return fmt.Sprintf(
		"# PR Override: %s\n\n%s\n\nMechanical approve: this PR qualifies as a "+
			"`trivial-bot-bump` — a bot dependency bump whose changed files are all "+
			"mechanical. No LLM review ran. The watcher applied the auto-merge label "+
			"and armed GitHub-native auto-merge; GitHub merges once required checks "+
			"are green.\n\n**Repo:** [%s/%s](%s)\n",
		pr.Title,
		pr.HTMLURL,
		pr.Owner,
		pr.Repo,
		repoLink,
	)
}

func buildUntrustedBody(author, reasons string) string {
	return fmt.Sprintf(
		"## Untrusted author\n\nThis PR is by GitHub user **%s** which did not pass the trust check:\n\n- %s\n\nThis record cannot be made reviewable from here. Editing the frontmatter fails, because this body carries no PR URL. A forced re-trigger also fails, because force skips only the oversized park and not the trust check.\n\nTo have this author's PRs reviewed, add the login to the watcher's `TRUSTED_AUTHORS` list and restart the watcher — the list is read at startup, so the change takes effect only after a restart. After that, the next push (new SHA), or a forced `/trigger`, creates a reviewable record — but a forced run within an hour of this record being composed is suppressed as in-flight, because the parked publish counts as an in-flight review and this SHA carries no verdict; wait out that hour, or restart the watcher again, before forcing. A plain `/trigger` for this same SHA does not create anything: it composes the same title as this record, so the controller's create-if-not-exists dedupes it. If this PR is also oversized, a new push parks again, so only the forced `/trigger` path applies.\n\nTo dismiss, set `status: aborted`.\n",
		author,
		reasons,
	)
}
