// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

// Command maintainer-watcher-github-pr polls GitHub for open pull requests in
// configured repos and publishes a CreateTaskCommand to Kafka per new
// PR so the existing pr-reviewer agent picks it up automatically.
package main

import (
	"context"
	"net/http"
	"os"
	"regexp"
	"strconv"
	"time"

	task "github.com/bborbe/agent/command/task"
	"github.com/bborbe/cqrs/base"
	"github.com/bborbe/errors"
	"github.com/bborbe/github-pr-watcher/pkg"
	"github.com/bborbe/github-pr-watcher/pkg/coalesce"
	"github.com/bborbe/github-pr-watcher/pkg/factory"
	"github.com/bborbe/github-pr-watcher/pkg/filter"
	"github.com/bborbe/github-pr-watcher/pkg/forgejo"
	"github.com/bborbe/github-pr-watcher/pkg/trust"
	libhttp "github.com/bborbe/http"
	libkafka "github.com/bborbe/kafka"
	"github.com/bborbe/log"
	"github.com/bborbe/run"
	libsentry "github.com/bborbe/sentry"
	"github.com/bborbe/service"
	libtime "github.com/bborbe/time"
	"github.com/golang/glog"
	"github.com/gorilla/mux"
	"github.com/prometheus/client_golang/prometheus/promhttp"

	lib "github.com/bborbe/maintainer"
	repoallowlist "github.com/bborbe/maintainer/repoallowlist"
)

var repoScopePattern = regexp.MustCompile(`^[a-zA-Z0-9_.-]+$`)

func validateLengthCaps(ctx context.Context, maxSlugLen, maxTitleLen int) error {
	if maxSlugLen <= 0 {
		return errors.Errorf(ctx, "MAX_SLUG_LEN must be > 0; got %d", maxSlugLen)
	}
	if maxTitleLen <= 0 {
		return errors.Errorf(ctx, "MAX_TITLE_LEN must be > 0; got %d", maxTitleLen)
	}
	if maxSlugLen >= maxTitleLen {
		return errors.Errorf(
			ctx,
			"MAX_SLUG_LEN (%d) must be < MAX_TITLE_LEN (%d)",
			maxSlugLen,
			maxTitleLen,
		)
	}
	return nil
}

func validateRepoScope(ctx context.Context, scope string) error {
	if !repoScopePattern.MatchString(scope) {
		return errors.Errorf(ctx, "repo scope %q must match ^[a-zA-Z0-9_.-]+$", scope)
	}
	return nil
}

// parseMaxPRAge parses raw as a libtime.Duration. Empty string returns 0 (disabled).
// Negative values are rejected.
func parseMaxPRAge(ctx context.Context, raw string) (libtime.Duration, error) {
	if raw == "" {
		return 0, nil
	}
	parsed, err := libtime.ParseDuration(ctx, raw)
	if err != nil {
		return 0, errors.Wrapf(ctx, err, "parse MAX_PR_AGE")
	}
	if parsed != nil && *parsed < 0 {
		return 0, errors.Errorf(ctx, "MAX_PR_AGE must not be negative, got %s", *parsed)
	}
	if parsed == nil {
		return 0, nil
	}
	return *parsed, nil
}

// parseBackfillDuration parses raw as a libtime.Duration. Empty string returns 0 (disabled).
// Negative values are rejected.
func parseBackfillDuration(ctx context.Context, raw string) (libtime.Duration, error) {
	if raw == "" {
		return 0, nil
	}
	parsed, err := libtime.ParseDuration(ctx, raw)
	if err != nil {
		return 0, errors.Wrapf(ctx, err, "parse BACKFILL_DURATION")
	}
	if parsed != nil && *parsed < 0 {
		return 0, errors.Errorf(ctx, "BACKFILL_DURATION must not be negative, got %s", *parsed)
	}
	if parsed == nil {
		return 0, nil
	}
	return *parsed, nil
}

func getEnvInt(name string) int64 {
	v, err := strconv.ParseInt(os.Getenv(name), 10, 64)
	if err != nil {
		return 0
	}
	return v
}

func main() {
	app := &application{}
	os.Exit(service.Main(context.Background(), app, &app.SentryDSN, &app.SentryProxy))
}

type application struct {
	SentryDSN   string `required:"false" arg:"sentry-dsn"   env:"SENTRY_DSN"   usage:"SentryDSN"    display:"length"`
	SentryProxy string `required:"false" arg:"sentry-proxy" env:"SENTRY_PROXY" usage:"Sentry Proxy"`

	Listen                    string           `required:"false" arg:"listen"                      env:"LISTEN"                      usage:"HTTP listen address (healthz/readiness/metrics)"                                                                                                                                                                                                                                                                       default:":9090"`
	AppID                     int64            `required:"false" arg:"app-id"                      env:"APP_ID"                      usage:"GitHub App ID (numeric); requires InstallationID + PEMKey to be set for App auth"`
	InstallationID            int64            `required:"false" arg:"installation-id"             env:"INSTALLATION_ID"             usage:"GitHub App Installation ID (numeric)"`
	PEMKey                    string           `required:"false" arg:"pem-key"                     env:"PEM_KEY"                     usage:"GitHub App private key (PEM content from k8s Secret envFrom)"                                                                                                                                                                                                                                                                                                  display:"length"`
	KafkaBrokers              libkafka.Brokers `required:"true"  arg:"kafka-brokers"               env:"KAFKA_BROKERS"               usage:"Comma-separated Kafka broker list"`
	Stage                     string           `required:"true"  arg:"stage"                       env:"STAGE"                       usage:"Deployment stage (dev|prod)"`
	Cluster                   string           `required:"false" arg:"cluster"                     env:"CLUSTER"                     usage:"Cluster name stamped on the github_api_* counters' cluster label"                                                                                                                                                                                                                                                      default:"nuke"`
	PollInterval              string           `required:"false" arg:"poll-interval"               env:"POLL_INTERVAL"               usage:"Poll interval (Go duration)"                                                                                                                                                                                                                                                                                           default:"5m"`
	CoalesceHold              string           `required:"false" arg:"coalesce-hold"               env:"COALESCE_HOLD"               usage:"Trailing-coalesce hold window: how long one PR must stay quiet before its trailing review is dispatched (Go duration)"                                                                                                                                                                                                 default:"3m"`
	RepoScope                 string           `required:"false" arg:"repo-scope"                  env:"REPO_SCOPE"                  usage:"GitHub user/org scope"                                                                                                                                                                                                                                                                                                 default:"bborbe"`
	BotAllowlist              string           `required:"false" arg:"bot-allowlist"               env:"BOT_ALLOWLIST"               usage:"Comma-separated bot author allowlist"                                                                                                                                                                                                                                                                                  default:"dependabot[bot],renovate[bot]"`
	TrustedAuthors            string           `required:"false" arg:"trusted-authors"             env:"TRUSTED_AUTHORS"             usage:"Comma-separated trusted GitHub author logins (required; empty list refuses startup)"`
	MaxPRAge                  string           `required:"false" arg:"max-pr-age"                  env:"MAX_PR_AGE"                  usage:"Skip PRs older than this (Go duration; empty disables)"                                                                                                                                                                                                                                                                default:"2160h"`
	BackfillDuration          string           `required:"false" arg:"backfill-duration"           env:"BACKFILL_DURATION"           usage:"On cold start, backdate the initial cursor by this duration (Go duration; empty disables)"                                                                                                                                                                                                                             default:"720h"`
	RepoAllowlist             string           `required:"false" arg:"repo-allowlist"              env:"REPO_ALLOWLIST"              usage:"Comma-separated host-qualified repo allowlist (host/owner/repo format); empty means allow-all"`
	MaxSlugLen                int              `required:"false" arg:"max-slug-len"                env:"MAX_SLUG_LEN"                usage:"Max length of slugified PR-title segment in vault filenames"                                                                                                                                                                                                                                                           default:"80"`
	MaxTitleLen               int              `required:"false" arg:"max-title-len"               env:"MAX_TITLE_LEN"               usage:"Max length of vault task filename (whole title; safety cap)"                                                                                                                                                                                                                                                           default:"200"`
	MaxAdditions              int              `required:"false" arg:"max-additions"               env:"MAX_ADDITIONS"               usage:"Park PRs with more added lines than this at human_review instead of spawning a review pod (diff overflows the reviewer's context window); 0 disables"`
	MaxChangedFiles           int              `required:"false" arg:"max-changed-files"           env:"MAX_CHANGED_FILES"           usage:"Park PRs touching more files than this at human_review instead of spawning a review pod; 0 disables"`
	TaskSuffix                string           `required:"false" arg:"task-suffix"                 env:"TASK_SUFFIX"                 usage:"Optional suffix appended to PR task filenames as ' - suffix'; empty = no suffix. Use distinct values per stage to prevent task-file collisions when both watchers poll the same repo into the same vault."`
	TargetVault               string           `required:"false" arg:"target-vault"                env:"TARGET_VAULT"                usage:"Vault slug stamped on every CreateTaskCommand (matched verbatim against the controller's VAULT_NAME). Empty leaves it unset so the controller's legacy default-vault fallback applies — set this when the target vault is not the controller's legacy default (e.g. 'agent')."`
	HumanReviewOwner          string           `required:"false" arg:"human-review-owner"          env:"HUMAN_REVIEW_OWNER"          usage:"GitHub login stamped as the assignee on every record parked at human_review (oversized PR, untrusted author). Empty leaves the assignee unset — the pre-change behaviour. Must also appear in the consuming controller's HUMAN_ASSIGNEES or its chokepoint clears it."`
	OverrideLabel             string           `required:"false" arg:"override-label"              env:"OVERRIDE_REVIEW_LABEL"       usage:"PR label that triggers a pr-override task for trusted authors (bot posts APPROVE at head SHA so a false-positive review no longer blocks merge). Empty disables the override path."                                                                                                                                    default:"override-review"`
	AutoMergeLabel            string           `required:"false" arg:"auto-merge-label"            env:"AUTO_MERGE_LABEL"            usage:"PR label that opts the PR into GitHub-native auto-merge for trusted authors (watcher arms EnableAutoMerge; GitHub merges once checks + required reviews are green). Empty disables the auto-merge path. Requires the watcher GitHub App to hold Pull requests: Write."                                                 default:"auto-merge"`
	TrivialAutoMerge          bool             `required:"false" arg:"trivial-auto-merge"          env:"TRIVIAL_AUTO_MERGE"          usage:"Automatically apply the auto-merge label to mechanically trivial PRs (go.mod / Dockerfile / CHANGELOG / workflow bumps) on repos opted in via .maintainer.yaml autoMerge.trivial. Stage-1 allow-list; the LLM stage-2 fallback is a follow-up. Off by default; the per-repo .maintainer.yaml flag is the kill switch."`
	MechanicalOverrideAuthors string           `required:"false" arg:"mechanical-override-authors" env:"MECHANICAL_OVERRIDE_AUTHORS" usage:"Comma-separated GitHub logins that may be approved without an LLM review on a repo opted in via .maintainer.yaml autoMerge.trivial + prReviewer.autoApprove. Empty disables the mechanical override path."`
	ReviewerBotLogins         string           `required:"false" arg:"reviewer-bot-logins"         env:"REVIEWER_BOT_LOGINS"         usage:"Comma-separated GitHub logins of the reviewer bots; a publishable PR whose head SHA has no review from one of them is reported on the github_pr_watcher_unreviewed_prs gauge. Required: the retry guard's verdict check shares it, so an empty value fails startup."`
	UnreviewedThreshold       string           `required:"false" arg:"unreviewed-threshold"        env:"UNREVIEWED_THRESHOLD"        usage:"How long a PR must wait without a reviewer-bot review before it is reported (Go duration; must be positive). Ignored (and not validated) when REVIEWER_BOT_LOGINS is empty"                                                                                                                                            default:"30m"`
	UnreviewedRetryMax        int              `required:"false" arg:"unreviewed-retry-max"        env:"UNREVIEWED_RETRY_MAX"        usage:"How many times the scan re-publishes the original review task for a still-unreviewed PR, one threshold apart, before marking it retries_exhausted; 0 disables retrying"                                                                                                                                                default:"3"`
	ParkLedgerPath            string           `required:"false" arg:"park-ledger-path"            env:"PARK_LEDGER_PATH"            usage:"Path to the JSON ledger the watcher writes parked-PR start times to (mounted on a PersistentVolumeClaim at /data)"                                                                                                                                                                                                     default:"/data/park-ledger.json"`

	// TopicPrefix selects the Kafka topic prefix used for CQRS topic construction
	// (e.g. "develop" / "master"); independent of Stage, which remains the
	// deployment-stage identifier used for image tags, task-suffix disambiguation,
	// and other non-topic purposes. Empty means unprefixed topics.
	TopicPrefix base.TopicPrefix `required:"false" arg:"topic-prefix" env:"TOPIC_PREFIX" usage:"Kafka topic prefix for CQRS topic construction"`

	TriggerHandler http.Handler
	WebhookSecret  string `required:"false" arg:"webhook-secret" env:"WEBHOOK_SECRET" usage:"GitHub webhook secret for HMAC verification of /webhook/github-pr"                                                                                                                                                    display:"length"`
	WebhookHandler http.Handler
	// MentionHandle is a match string, not a GitHub account: GitHub neither
	// autocompletes nor notifies it. Matching is case-insensitive and on the
	// whole token.
	MentionHandle string `required:"false" arg:"mention-handle" env:"MENTION_HANDLE" usage:"Handle a trusted author writes into a PR body or comment to ask for a review; the only thing that starts a review on a repo with .maintainer.yaml prReviewer.triggerMode: mention. Empty disables mention detection."                  default:"@ben-pr-review-agent"`

	// Forgejo source. All three of FORGEJO_API_BASE_URL, FORGEJO_TOKEN and
	// FORGEJO_REPOS must be set to poll Forgejo; with none of them set the
	// watcher polls GitHub only, which is the pre-change behaviour.
	ForgejoAPIBaseURL string `required:"false" arg:"forgejo-api-base-url" env:"FORGEJO_API_BASE_URL" usage:"Forgejo base URL (e.g. https://forgejo.seibert.tools). Set together with FORGEJO_TOKEN and FORGEJO_REPOS to poll Forgejo as well as GitHub; leave all three empty for GitHub only."`
	ForgejoToken      string `required:"false" arg:"forgejo-token"        env:"FORGEJO_TOKEN"        usage:"Forgejo access token, sent as 'Authorization: token <token>'"                                                                                                                       display:"length"`
	ForgejoRepos      string `required:"false" arg:"forgejo-repos"        env:"FORGEJO_REPOS"        usage:"Comma-separated Forgejo repos to poll, as owner/repo"`
	ForgejoCursorPath string `required:"false" arg:"forgejo-cursor-path"  env:"FORGEJO_CURSOR_PATH"  usage:"Cursor file for the Forgejo poll loop. Must differ from the GitHub cursor: each loop advances its own updated-at window"                                                                             default:"/data/cursor-forgejo.json"`
}

// resolveAuth determines the GitHub auth mode from environment variables and returns
// an authenticated *http.Client. App auth requires APP_ID + INSTALLATION_ID + PEM_KEY
// all set.
func (a *application) resolveAuth(ctx context.Context) (*http.Client, error) {
	appID := getEnvInt("APP_ID")
	installationID := getEnvInt("INSTALLATION_ID")
	pemKey := []byte(os.Getenv("PEM_KEY"))

	appPartial := (appID != 0) || (installationID != 0) || (len(pemKey) != 0)
	appComplete := (appID != 0) && (installationID != 0) && (len(pemKey) != 0)
	if appPartial && !appComplete {
		var missing []string
		if appID == 0 {
			missing = append(missing, "APP_ID")
		}
		if installationID == 0 {
			missing = append(missing, "INSTALLATION_ID")
		}
		if len(pemKey) == 0 {
			missing = append(missing, "PEM_KEY")
		}
		return nil, errors.Errorf(
			ctx,
			"watcher auth: partial GitHub App config — missing %v; set all three or none",
			missing,
		)
	}

	if !appComplete {
		return nil, errors.Errorf(
			ctx,
			"watcher auth: GitHub App credentials not configured — set APP_ID, INSTALLATION_ID, and PEM_KEY",
		)
	}
	glog.Infof(
		"watcher auth mode=github-app app_id=%d installation_id=%d",
		appID,
		installationID,
	)
	return factory.CreateGitHubAppClient(ctx, appID, installationID, pemKey)
}

func (a *application) validateConfig(ctx context.Context) error {
	if err := validateRepoScope(ctx, a.RepoScope); err != nil {
		return errors.Wrap(ctx, err, "validate repo scope")
	}
	if err := validateLengthCaps(ctx, a.MaxSlugLen, a.MaxTitleLen); err != nil {
		return errors.Wrap(ctx, err, "validate length caps")
	}
	return nil
}

//nolint:funlen,maintidx // wires Run from validated config — extracting any chunk hurts readability without reducing complexity. 180 lines, 100 over the 80-line cap, and the added wiring pushes the maintainability index to 19; the body is linear composition, not branching logic.
func (a *application) Run(ctx context.Context, _ libsentry.Client) error {
	if err := a.validateConfig(ctx); err != nil {
		return errors.Wrap(ctx, err, "validate config")
	}

	pollInterval, err := time.ParseDuration(a.PollInterval)
	if err != nil {
		return errors.Wrapf(ctx, err, "parse poll interval %q", a.PollInterval)
	}

	coalesceHold, err := time.ParseDuration(a.CoalesceHold)
	if err != nil {
		return errors.Wrapf(ctx, err, "parse coalesce hold %q", a.CoalesceHold)
	}
	if err := coalesce.ValidateHold(ctx, coalesceHold); err != nil {
		return errors.Wrap(ctx, err, "validate coalesce hold")
	}

	botAllowlist := pkg.ParseBotAllowlist(a.BotAllowlist)
	currentDateTime := libtime.NewCurrentDateTime()
	startTime := currentDateTime.Now()

	maxAge, err := parseMaxPRAge(ctx, a.MaxPRAge)
	if err != nil {
		return errors.Wrap(ctx, err, "parse max PR age")
	}

	backfillDuration, err := parseBackfillDuration(ctx, a.BackfillDuration)
	if err != nil {
		return errors.Wrap(ctx, err, "parse backfill duration")
	}

	unreviewedConfig, err := pkg.ParseUnreviewedConfig(
		ctx,
		a.ReviewerBotLogins,
		a.UnreviewedThreshold,
		a.UnreviewedRetryMax,
	)
	if err != nil {
		return errors.Wrap(ctx, err, "parse unreviewed config")
	}
	if backfillDuration > 0 {
		startTime = startTime.Add(-backfillDuration)
		glog.V(2).
			Infof("cursor cold-start backfilled by %s; initial=%s", backfillDuration, startTime)
	}

	repoAllowlist, err := filter.ParseRepoAllowlist(ctx, a.RepoAllowlist)
	if err != nil {
		return errors.Wrap(ctx, err, "parse repo allowlist")
	}
	if validationErr := repoallowlist.Validate(ctx, repoAllowlist); validationErr != nil {
		glog.Warningf("repo-allowlist: malformed entries ignored at match time: %v", validationErr)
	}
	if len(repoAllowlist) == 0 {
		glog.V(2).Infof("repo-allowlist count=0 (allow-all)")
	} else {
		glog.V(2).Infof("repo-allowlist count=%d", len(repoAllowlist))
	}
	taskCreationFilter := filter.TaskCreationFilters{
		filter.NewDraftFilter(),
		filter.NewBotAuthorFilter(botAllowlist),
		filter.NewWIPTitleFilter(),
		filter.NewAgeFilter(maxAge, startTime),
		filter.NewRepoAllowlistFilter(repoAllowlist),
	}

	// mentionFilter is the chain a mention-triggered review command is
	// evaluated against. A mention is the author saying "review this now", which
	// is exactly what the draft and WIP-title gates wait for, so those two are
	// dropped. The bot-author, age and repo-allowlist gates stay: a mention
	// must not pull in a repo outside this watcher's allowlist or a PR the
	// watcher would never review.
	mentionFilter := filter.TaskCreationFilters{
		filter.NewBotAuthorFilter(botAllowlist),
		filter.NewAgeFilter(maxAge, startTime),
		filter.NewRepoAllowlistFilter(repoAllowlist),
	}

	// sideEffectFilter bounds the labeled side-effect pass (update-branch,
	// auto-merge, supersede). It keeps the repo-allowlist and draft gates — a
	// dev watcher must not act on repos outside its allowlist, whatever labels
	// they carry — and drops the age, bot-author and WIP-title gates, which
	// exist to bound review-task creation. The age gate especially: a stale
	// branch is stale precisely by not being updated, so an age bound would
	// hide exactly the PRs the side effects are for.
	sideEffectFilter := filter.TaskCreationFilters{
		filter.NewDraftFilter(),
		filter.NewRepoAllowlistFilter(repoAllowlist),
	}

	trustedAuthors := pkg.ParseTrustedAuthors(a.TrustedAuthors)
	if len(trustedAuthors) == 0 {
		return errors.Errorf(
			ctx,
			"no trusted authors configured: set TRUSTED_AUTHORS to a comma-separated list of GitHub logins",
		)
	}
	glog.V(2).Infof("trusted-authors count=%d", len(trustedAuthors))

	syncProducer, err := libkafka.NewSyncProducerWithName(
		ctx,
		a.KafkaBrokers,
		"maintainer-watcher-github-pr",
	)
	if err != nil {
		return errors.Wrap(ctx, err, "create sync producer")
	}
	defer func() {
		if err := syncProducer.Close(); err != nil {
			glog.Warningf("close kafka sync producer: %v", err)
		}
	}()
	createSender := factory.CreateKafkaSender(syncProducer, a.TopicPrefix)

	trustDecision := trust.And{trust.NewAuthorAllowlist(trustedAuthors), trust.NewSameRepo()}

	httpClient, err := a.resolveAuth(ctx)
	if err != nil {
		return errors.Wrap(ctx, err, "resolve auth")
	}

	// Shared instances — both the poll-loop watcher and the command consumer use them.
	// The credential label is the numeric App id only — never a token or PEM key.
	githubAPIMetrics := pkg.NewGitHubAPIMetrics(strconv.FormatInt(a.AppID, 10), a.Cluster)
	ghClient := pkg.NewGitHubClient(httpClient, githubAPIMetrics)
	metrics := pkg.NewMetrics()

	// The retry guard's verdict check reads reviews authored by the configured
	// reviewer logins. With no logins it can never find a verdict, so every
	// fresh ledger record suppresses for the full staleness bound and an
	// operator loses the ability to re-run a review that already finished.
	// Refuse to start rather than ship a guard whose escape hatch is silently
	// disabled.
	if len(unreviewedConfig.Logins) == 0 {
		return errors.Errorf(
			ctx,
			"REVIEWER_BOT_LOGINS must name at least one reviewer login: without it the retry guard cannot tell a completed review from an in-flight one",
		)
	}

	db := pkg.NewMemDB()
	// Process-wide in-flight guard: suppresses a forced re-review whose review
	// for the same head SHA is still running. Uses the same reviewer-login set
	// as the unreviewed-PR scanner, and is written by both the command executor
	// and every TaskPublisher publish (poll loop and unreviewed scanner).
	retryGuard := pkg.NewRetryGuard(ghClient, metrics, unreviewedConfig.Logins, currentDateTime)
	// Process-wide record of which head SHAs already carry a published
	// pr-override. It is the ONE state every review producer consults, so a
	// producer that does not own the mechanical decision cannot publish a review
	// for a SHA an override owns — the failure that spent a reviewer pod on
	// kafka-topic-reader#26 and alert#29. Written by every TaskPublisher
	// override publish, read by the poll loop, the unreviewed scanner and the
	// in-pod command executor.
	overrideLedger := pkg.NewOverrideLedger(db, currentDateTime)

	// The re-drive ledger carries the original record a re-drive superseded from
	// the publish to the reviewer verdict that proves the re-drive actually ran.
	// The original is closed only on that verdict — closing it at publish time
	// would drain the queue whether or not the sibling ever produced a review.
	// In-memory, like the retry guard and the override ledger: a restart between
	// the two leaves the original open, which is a stuck record rather than a
	// false clean one.
	redriveLedger := pkg.NewRedriveLedger(db, currentDateTime)
	completeSender := factory.CreateCompleteSender(syncProducer, a.TopicPrefix)

	// HTTP-side sender backs the /trigger handler.
	triggerPRReviewSender := factory.CreateTriggerPRReviewCommandSender(
		ctx,
		syncProducer,
		a.TopicPrefix,
	)
	triggerHandler := factory.CreateSinglePRTriggerHandler(triggerPRReviewSender)
	a.TriggerHandler = libhttp.NewJSONErrorHandler(triggerHandler)

	// Coalescer: one instance shared by the poll loop and the webhook receiver,
	// so a burst of pushes to one PR produces at most two review records — a
	// leading one dispatched at once and a single trailing one. A gate on
	// either path alone still lets the other emit a third.
	coalescer := coalesce.NewCoalescer(
		ctx,
		coalesceHold,
		coalesce.NewTimerScheduler(),
		factory.CreateWebhookDispatcher(triggerPRReviewSender, metrics),
		currentDateTime,
	)
	defer coalescer.Close()

	// One ledger shared by the scanner and the task-event consumer: the consumer
	// marks a task id when it sees the executor's spawn notification, and the
	// scanner counts the publishes it never saw dispatched.
	dispatchLedger := pkg.NewDispatchLedger()

	parkLedger := pkg.NewParkLedger(a.ParkLedgerPath)

	// One publish recorder for both poll loops: it writes the retry guard's
	// ledger, and the ledger is keyed by (PR, head SHA) regardless of source.
	publishRecorder := pkg.NewPublishRecorder(db, retryGuard)

	w := factory.CreateWatcher(
		ghClient,
		createSender,
		completeSender,
		redriveLedger,
		pkg.DefaultCursorPath,
		startTime,
		a.RepoScope,
		taskCreationFilter,
		sideEffectFilter,
		a.Stage,
		metrics,
		dispatchLedger,
		parkLedger,
		trustDecision,
		a.MaxSlugLen,
		a.MaxTitleLen,
		a.TaskSuffix,
		a.TargetVault,
		a.HumanReviewOwner,
		a.MaxAdditions,
		a.MaxChangedFiles,
		a.OverrideLabel,
		a.AutoMergeLabel,
		a.TrivialAutoMerge,
		pkg.ParseMechanicalOverrideAuthors(a.MechanicalOverrideAuthors),
		unreviewedConfig,
		publishRecorder,
		overrideLedger,
		currentDateTime,
		coalescer,
		factory.CreateEscalator(ctx, syncProducer, a.TopicPrefix),
	)

	// Forgejo source: a second poll loop over a Forgejo client, sharing this
	// loop's publisher, filters and trust gate. Off unless the three FORGEJO_*
	// values are set — see buildForgejoWatcher.
	forgejoWatcher, err := a.buildForgejoWatcher(ctx, forgejoDeps{
		createSender:       createSender,
		completeSender:     completeSender,
		redriveLedger:      redriveLedger,
		startTime:          startTime,
		taskCreationFilter: taskCreationFilter,
		sideEffectFilter:   sideEffectFilter,
		metrics:            metrics,
		dispatchLedger:     dispatchLedger,
		trustDecision:      trustDecision,
		publishRecorder:    publishRecorder,
		overrideLedger:     overrideLedger,
		currentDateTime:    currentDateTime,
	})
	if err != nil {
		return err
	}

	// Webhook receiver reuses the same sender: every signature-verified
	// pull_request delivery publishes a TriggerPRReviewCommand, so the in-pod
	// consumer (fetch → filter → trust → CreateTaskCommand) applies unchanged.
	// The gate and status senders are further commands on the same topic trio:
	// the receiver posts the do-not-merge commit status where the App holds
	// the permission, the CHANGES_REQUESTED review that actually holds the PR,
	// and the task-link commit status the rulesets require.
	//
	// The mention trigger is gated on the author allowlist alone, not on
	// trustDecision: that chain also compares head and base repo, which a
	// comment delivery does not carry. The executor still runs the full chain
	// against the PR author before anything is published.
	webhookHandler := factory.CreateWebhookHandler(
		triggerPRReviewSender,
		factory.CreateSetDoNotMergeStatusCommandSender(ctx, syncProducer, a.TopicPrefix),
		factory.CreateSetDoNotMergeReviewCommandSender(ctx, syncProducer, a.TopicPrefix),
		factory.CreateSetTaskLinkStatusCommandSender(ctx, syncProducer, a.TopicPrefix),
		coalescer,
		a.WebhookSecret,
		a.MentionHandle,
		trust.NewAuthorAllowlist(trustedAuthors),
		metrics,
		currentDateTime,
	)
	a.WebhookHandler = libhttp.NewJSONErrorHandler(webhookHandler)

	// In-pod command consumer: one of four run.Funcs alongside poll, HTTP and
	// the retry-guard outcome consumer.
	// session-scoped offset store — replays the request topic from OffsetOldest
	// on pod restart; safe because the downstream CreateTaskCommand is idempotent
	// via the derived task_id.
	saramaClientProvider := libkafka.NewSaramaClientProviderNew(a.KafkaBrokers)
	commandConsumer := factory.CreateCommandConsumer(
		saramaClientProvider,
		syncProducer,
		db,
		ghClient, // shared with the watcher
		createSender,
		taskCreationFilter,
		mentionFilter,
		trustDecision,
		pkg.ParseMechanicalOverrideAuthors(a.MechanicalOverrideAuthors),
		a.Stage,
		a.MaxSlugLen,
		a.MaxTitleLen,
		a.TaskSuffix,
		a.TargetVault,
		a.HumanReviewOwner,
		a.MaxAdditions,
		a.MaxChangedFiles,
		metrics, // shared with the watcher
		retryGuard,
		overrideLedger,
		coalescer,
		a.TopicPrefix,
		currentDateTime, // spec 067: time-injected clock for Force=true nonce
	)

	// Fourth run.Func: consumes task lifecycle events and clears the retry
	// guard record for a task that reached a terminal status, so a failed
	// review releases its suppression immediately instead of waiting out the
	// staleness bound.
	retryGuardOutcomeConsumer := pkg.NewRetryGuardOutcomeConsumer(
		saramaClientProvider,
		db,
		a.TopicPrefix,
		retryGuard,
		dispatchLedger,
	)

	glog.V(2).
		Infof("maintainer-watcher-github-pr starting stage=%s scope=%s interval=%s listen=%s schema=%s", a.Stage, a.RepoScope, a.PollInterval, a.Listen, lib.GithubPRReviewV1SchemaID)

	pollOnce := a.pollOnce(w)

	runFuncs := []run.Func{
		a.runPollLoop(pollOnce, pollInterval),
		a.createHTTPServer(pollOnce),
		commandConsumer,
		retryGuardOutcomeConsumer,
	}
	// The Forgejo poll loop runs beside the GitHub one, each on its own cursor.
	if forgejoWatcher != nil {
		runFuncs = append(runFuncs, a.runPollLoop(a.pollOnce(forgejoWatcher), pollInterval))
	}

	// Order: poll → HTTP → command consumer → retry-guard outcome consumer
	// (spec 066 AC 9: four run.Funcs), plus the Forgejo poll loop when enabled.
	return run.CancelOnFirstFinish(ctx, runFuncs...)
}

// forgejoDeps are the process-wide dependencies the Forgejo poll loop shares
// with the GitHub one. They are grouped in a struct rather than passed
// positionally because every field is an instance the GitHub loop already
// holds: both sources publish through one pipeline, and a positional signature
// this long is unreadable at the call site.
type forgejoDeps struct {
	createSender       task.CreateCommandSender
	completeSender     task.CompleteCommandSender
	redriveLedger      pkg.RedriveLedger
	startTime          libtime.DateTime
	taskCreationFilter filter.TaskCreationFilter
	sideEffectFilter   filter.TaskCreationFilter
	metrics            pkg.Metrics
	dispatchLedger     pkg.DispatchLedger
	trustDecision      trust.Trust
	publishRecorder    pkg.PublishRecorder
	overrideLedger     pkg.OverrideLedger
	currentDateTime    libtime.CurrentDateTimeGetter
}

// buildForgejoWatcher returns the Forgejo poll loop's watcher, or nil when
// FORGEJO_API_BASE_URL, FORGEJO_TOKEN and FORGEJO_REPOS are all unset.
//
// It builds the same watcher, publisher, filter chain and trust gate the GitHub
// loop uses, over a Forgejo client instead of the GitHub one. It is deliberately
// wired without the GitHub-only side effects — no override label, no auto-merge
// label, no mechanical-override authors, no escalator (every escalation class is
// an auto-merge refusal) and no unreviewed scan (its gauges are one GitHub-wide
// set, so a second scanner would replace them every cycle). What remains is
// exactly the review-task publish this source exists for.
func (a *application) buildForgejoWatcher(
	ctx context.Context,
	deps forgejoDeps,
) (pkg.Watcher, error) {
	cfg, enabled, err := forgejo.ParseConfig(
		ctx,
		a.ForgejoAPIBaseURL,
		a.ForgejoToken,
		a.ForgejoRepos,
	)
	if err != nil {
		return nil, errors.Wrap(ctx, err, "parse forgejo config")
	}
	if !enabled {
		return nil, nil
	}
	client, err := forgejo.NewClient(ctx, cfg)
	if err != nil {
		return nil, errors.Wrap(ctx, err, "create forgejo client")
	}
	glog.V(2).Infof(
		"forgejo polling enabled base=%s repos=%d cursor=%s",
		cfg.BaseURL,
		len(cfg.Repos),
		a.ForgejoCursorPath,
	)
	return factory.CreateWatcher(
		client,
		deps.createSender,
		deps.completeSender,
		deps.redriveLedger,
		a.ForgejoCursorPath,
		deps.startTime,
		"", // the Forgejo client polls FORGEJO_REPOS; it has no user/org scope
		deps.taskCreationFilter,
		deps.sideEffectFilter,
		a.Stage,
		factory.CreateForgejoMetrics(deps.metrics),
		deps.dispatchLedger,
		nil, // park ledger: the unreviewed scan is off for Forgejo
		deps.trustDecision,
		a.MaxSlugLen,
		a.MaxTitleLen,
		a.TaskSuffix,
		a.TargetVault,
		a.HumanReviewOwner,
		a.MaxAdditions,
		a.MaxChangedFiles,
		"",    // override label: a GitHub label mechanism
		"",    // auto-merge label: a GitHub-native mechanism
		false, // trivial auto-merge: GitHub-only
		nil,   // mechanical override authors: GitHub-only
		pkg.UnreviewedConfig{},
		deps.publishRecorder,
		deps.overrideLedger,
		deps.currentDateTime,
		coalesce.NewPassthrough(),
		nil,
	), nil
}

func (a *application) pollOnce(w pkg.Watcher) run.Func {
	return func(ctx context.Context) error {
		glog.V(2).Infof("poll cycle start stage=%s", a.Stage)
		return w.Poll(ctx)
	}
}

func (a *application) runPollLoop(poll run.Func, interval time.Duration) run.Func {
	return func(ctx context.Context) error {
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				glog.V(2).Infof("poll loop: context cancelled, exiting cleanly")
				return nil
			case <-ticker.C:
				if err := poll(ctx); err != nil {
					glog.Errorf("poll cycle error: %v", err)
				}
			}
		}
	}
}

func (a *application) createHTTPServer(poll run.Func) run.Func {
	return func(ctx context.Context) error {
		router := mux.NewRouter()
		router.Path("/healthz").Handler(libhttp.NewPrintHandler("OK"))
		router.Path("/readiness").Handler(libhttp.NewPrintHandler("OK"))
		router.Path("/metrics").Handler(promhttp.Handler())
		router.Path("/setloglevel/{level}").
			Handler(log.NewSetLoglevelHandler(ctx, log.NewLogLevelSetter(2, 5*time.Minute)))
		router.Path("/gc").Handler(libhttp.NewGarbageCollectorHandler())
		router.Path("/check").Handler(libhttp.NewBackgroundRunHandler(ctx, poll))
		router.Path("/trigger").Handler(a.TriggerHandler)
		router.Path("/webhook/github-pr").Handler(a.WebhookHandler)
		glog.V(2).Infof("http server listening on %s", a.Listen)
		return libhttp.NewServer(a.Listen, router).Run(ctx)
	}
}
