// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg_test

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"time"

	taskmocks "github.com/bborbe/agent/mocks"
	"github.com/bborbe/github-pr-watcher/mocks"
	"github.com/bborbe/github-pr-watcher/pkg"
	"github.com/bborbe/github-pr-watcher/pkg/filter"
	"github.com/bborbe/github-pr-watcher/pkg/trust"
	libtime "github.com/bborbe/time"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/bborbe/maintainer/maintainerconfig"
)

// mentionModeConfig is the `.maintainer.yaml` of a repo reviewed only on a
// mention.
func mentionModeConfig() maintainerconfig.MaintainerConfig {
	return maintainerconfig.MaintainerConfig{
		PrReviewer: maintainerconfig.PrReviewerConfig{
			TriggerMode: maintainerconfig.MentionTriggerMode,
		},
	}
}

// publishedCommands returns the labels IncPRPublished was called with.
func publishedCommands(fakeMetrics *mocks.Metrics) []string {
	labels := make([]string, 0, fakeMetrics.IncPRPublishedCallCount())
	for i := 0; i < fakeMetrics.IncPRPublishedCallCount(); i++ {
		labels = append(labels, fakeMetrics.IncPRPublishedArgsForCall(i))
	}
	return labels
}

var _ = Describe("MentionMode", func() {
	var (
		ctx      context.Context
		ghClient *mocks.GitHubClient
	)

	BeforeEach(func() {
		ctx = context.Background()
		ghClient = new(mocks.GitHubClient)
	})

	It("reads the repo's own maintainer config", func() {
		pkg.MentionMode(ctx, ghClient, "bborbe", "repo")
		Expect(ghClient.GetMaintainerConfigCallCount()).To(Equal(1))
		_, owner, repo := ghClient.GetMaintainerConfigArgsForCall(0)
		Expect(owner).To(Equal("bborbe"))
		Expect(repo).To(Equal("repo"))
	})

	DescribeTable("mode by triggerMode value",
		func(mode maintainerconfig.TriggerMode, expected bool) {
			ghClient.GetMaintainerConfigReturns(maintainerconfig.MaintainerConfig{
				PrReviewer: maintainerconfig.PrReviewerConfig{TriggerMode: mode},
			}, nil)
			Expect(pkg.MentionMode(ctx, ghClient, "bborbe", "repo")).To(Equal(expected))
		},
		Entry("absent key is automatic", maintainerconfig.TriggerMode(""), false),
		Entry("automatic is automatic", maintainerconfig.AutomaticTriggerMode, false),
		Entry("mention is mention", maintainerconfig.MentionTriggerMode, true),
		Entry("an unknown value is automatic", maintainerconfig.TriggerMode("mentoin"), false),
	)

	It("fails open to automatic when the config cannot be read", func() {
		// The returned config says mention on purpose: the error must win, or a
		// client that returns a stale value next to its error would switch
		// reviews off on a failed read.
		ghClient.GetMaintainerConfigReturns(mentionModeConfig(), errors.New("github 502"))
		Expect(pkg.MentionMode(ctx, ghClient, "bborbe", "repo")).To(BeFalse())
	})
})

var _ = Describe("Watcher poll loop in mention mode", func() {
	var (
		ctx          context.Context
		ghClient     *mocks.GitHubClient
		createSender *taskmocks.TaskCreateCommandSender
		fakeMetrics  *mocks.Metrics
		tmpDir       string
		cursorPath   string
		startTime    libtime.DateTime
		pr           pkg.PullRequest
	)

	BeforeEach(func() {
		ctx = context.Background()
		ghClient = new(mocks.GitHubClient)
		createSender = new(taskmocks.TaskCreateCommandSender)
		fakeMetrics = new(mocks.Metrics)
		startTime = libtime.DateTime(time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC))
		var err error
		tmpDir, err = os.MkdirTemp("", "watcher-mention-test-*")
		Expect(err).NotTo(HaveOccurred())
		cursorPath = filepath.Join(tmpDir, "cursor.json")

		pr = pkg.PullRequest{
			Number:      42,
			Owner:       "bborbe",
			Repo:        "repo",
			Title:       "feat: new feature",
			HTMLURL:     "https://github.com/bborbe/repo/pull/42",
			AuthorLogin: "alice",
			UpdatedAt:   libtime.DateTime(time.Date(2026, 2, 1, 0, 0, 0, 0, time.UTC)),
		}
		ghClient.SearchPRsReturns(pkg.SearchResult{
			PullRequests:  []pkg.PullRequest{pr},
			RateRemaining: 100,
		}, nil)
		ghClient.GetPRDetailsReturns(pkg.PRDetails{
			HeadSHA:  "abc123",
			CloneURL: "https://github.com/bborbe/repo.git",
			BaseRef:  "master",
		}, nil)
	})

	AfterEach(func() {
		_ = os.RemoveAll(tmpDir) // #nosec G104 -- best-effort temp dir cleanup
	})

	poll := func() {
		w := newTestWatcher(
			ghClient,
			createSender,
			cursorPath,
			startTime,
			fakeMetrics,
			trust.NewAuthorAllowlist([]string{"alice"}),
		)
		Expect(w.Poll(ctx)).NotTo(HaveOccurred())
	}

	It("publishes the review on an automatic repo", func() {
		poll()

		Expect(createSender.SendCommandCallCount()).To(Equal(1))
		Expect(publishedCommands(fakeMetrics)).NotTo(ContainElement("mention_mode"))
	})

	It("publishes no review on a mention-mode repo", func() {
		ghClient.GetMaintainerConfigReturns(mentionModeConfig(), nil)

		poll()

		Expect(createSender.SendCommandCallCount()).To(Equal(0))
		Expect(publishedCommands(fakeMetrics)).To(ContainElement("mention_mode"))
		_, owner, repo := ghClient.GetMaintainerConfigArgsForCall(0)
		Expect(owner).To(Equal("bborbe"))
		Expect(repo).To(Equal("repo"))
	})

	It("advances the cursor past a mention-mode PR and settles its head", func() {
		ghClient.GetMaintainerConfigReturns(mentionModeConfig(), nil)

		poll()

		cursor, err := pkg.LoadCursor(ctx, cursorPath, startTime)
		Expect(err).NotTo(HaveOccurred())
		Expect(cursor.LastUpdatedAt).To(Equal(pr.UpdatedAt))
		taskID := pkg.DeriveTaskID("bborbe", "repo", 42, "abc123").String()
		Expect(cursor.HeadSHAs).To(HaveKeyWithValue(taskID, "abc123"))
	})

	It("does not re-count the same head on the next cycle", func() {
		ghClient.GetMaintainerConfigReturns(mentionModeConfig(), nil)

		poll()
		poll()

		Expect(createSender.SendCommandCallCount()).To(Equal(0))
		Expect(publishedCommands(fakeMetrics)).To(HaveExactElements("mention_mode"))
	})

	It("still reviews a new head once the repo is automatic again", func() {
		ghClient.GetMaintainerConfigReturns(mentionModeConfig(), nil)
		poll()
		Expect(createSender.SendCommandCallCount()).To(Equal(0))

		ghClient.GetMaintainerConfigReturns(maintainerconfig.MaintainerConfig{}, nil)
		ghClient.GetPRDetailsReturns(pkg.PRDetails{
			HeadSHA:  "def456",
			CloneURL: "https://github.com/bborbe/repo.git",
			BaseRef:  "master",
		}, nil)
		poll()

		Expect(createSender.SendCommandCallCount()).To(Equal(1))
	})

	It("fails open and publishes the review when the config read fails", func() {
		ghClient.GetMaintainerConfigReturns(mentionModeConfig(), errors.New("github 502"))

		poll()

		Expect(createSender.SendCommandCallCount()).To(Equal(1))
		Expect(publishedCommands(fakeMetrics)).NotTo(ContainElement("mention_mode"))
	})

	It("keeps the override label working on a mention-mode repo", func() {
		// The override label is an explicit ask of its own, not an automatic
		// review, so mention mode must not swallow it.
		ghClient.GetMaintainerConfigReturns(mentionModeConfig(), nil)
		pr.Labels = []string{"override-review"}
		ghClient.SearchPRsReturns(pkg.SearchResult{
			PullRequests:  []pkg.PullRequest{pr},
			RateRemaining: 100,
		}, nil)

		w := newTestWatcherWithOverride(
			ghClient,
			createSender,
			cursorPath,
			startTime,
			fakeMetrics,
			trust.NewAuthorAllowlist([]string{"alice"}),
			"override-review",
		)
		Expect(w.Poll(ctx)).NotTo(HaveOccurred())

		Expect(createSender.SendCommandCallCount()).To(Equal(1))
		_, cmd := createSender.SendCommandArgsForCall(0)
		Expect(cmd.Frontmatter["task_type"]).To(Equal("pr-override"))
	})
})

var _ = Describe("UnreviewedScanner in mention mode", func() {
	var (
		ctx         context.Context
		ghClient    *mocks.GitHubClient
		publisher   *mocks.TaskPublisher
		fakeMetrics *mocks.Metrics
		now         libtime.DateTime
		scanner     pkg.UnreviewedScanner
	)

	BeforeEach(func() {
		ctx = context.Background()
		ghClient = new(mocks.GitHubClient)
		publisher = new(mocks.TaskPublisher)
		publisher.PublishCreateReturns(true)
		publisher.PublishRedriveReturns(true)
		fakeMetrics = new(mocks.Metrics)
		now = libtime.DateTime(time.Date(2026, 3, 1, 12, 0, 0, 0, time.UTC))

		// One PR past the threshold with no review at its head: a candidate on
		// an automatic repo.
		ghClient.SearchOpenPRsReturns(pkg.SearchResult{
			PullRequests: []pkg.PullRequest{{
				Number:      42,
				Owner:       "bborbe",
				Repo:        "repo",
				Title:       "feat: something",
				HTMLURL:     "https://github.com/bborbe/repo/pull/42",
				AuthorLogin: "alice",
				UpdatedAt:   now.Add(-libtime.Hour),
			}},
			RateRemaining: 100,
		}, nil)
		ghClient.GetPRDetailsReturns(pkg.PRDetails{
			HeadSHA:  "sha-head",
			CloneURL: "https://github.com/bborbe/repo.git",
			BaseRef:  "master",
		}, nil)
		ghClient.ListReviewsReturns(nil, nil)

		scanner = pkg.NewUnreviewedScanner(
			ghClient, publisher, pkg.NewDispatchLedger(), fakeMetrics,
			libtime.CurrentDateTimeGetterFunc(func() libtime.DateTime { return now }),
			"bborbe",
			filter.TaskCreationFilters{filter.NewDraftFilter()},
			trust.NewAuthorAllowlist([]string{"alice"}),
			"override-review", 0, 0,
			pkg.UnreviewedConfig{
				Logins:    []string{"octopus-pr-reviewer"},
				Threshold: 30 * libtime.Minute,
				RetryMax:  3,
			},
		)
	})

	It("counts and re-publishes the PR on an automatic repo", func() {
		scanner.Scan(ctx)

		prs, _ := fakeMetrics.SetUnreviewedPRsArgsForCall(0)
		Expect(prs).To(Equal([]pkg.UnreviewedPR{{Repo: "bborbe/repo", Number: 42}}))
		Expect(publisher.PublishCreateCallCount()).To(Equal(1))
		Expect(scanner.LastCandidates()).To(Equal(1))
	})

	It("neither counts nor re-publishes a PR of a mention-mode repo", func() {
		ghClient.GetMaintainerConfigReturns(mentionModeConfig(), nil)

		scanner.Scan(ctx)

		// The scan still completes and publishes its (empty) gauge.
		Expect(fakeMetrics.SetUnreviewedPRsCallCount()).To(Equal(1))
		prs, _ := fakeMetrics.SetUnreviewedPRsArgsForCall(0)
		Expect(prs).To(BeEmpty())
		Expect(publisher.PublishCreateCallCount()).To(Equal(0))
		Expect(publisher.PublishRedriveCallCount()).To(Equal(0))
		Expect(scanner.LastCandidates()).To(Equal(0))
		// Excluded before the details fetch it would otherwise pay for.
		Expect(ghClient.GetPRDetailsCallCount()).To(Equal(0))
		Expect(ghClient.ListReviewsCallCount()).To(Equal(0))
	})

	It("fails open and counts the PR when the config read fails", func() {
		ghClient.GetMaintainerConfigReturns(mentionModeConfig(), errors.New("github 502"))

		scanner.Scan(ctx)

		// Not an abort: the gauge is published, with the PR on it.
		Expect(fakeMetrics.SetUnreviewedPRsCallCount()).To(Equal(1))
		prs, _ := fakeMetrics.SetUnreviewedPRsArgsForCall(0)
		Expect(prs).To(Equal([]pkg.UnreviewedPR{{Repo: "bborbe/repo", Number: 42}}))
		Expect(publisher.PublishCreateCallCount()).To(Equal(1))
	})

	It("does not read the config for a PR the precheck already dropped", func() {
		ghClient.SearchOpenPRsReturns(pkg.SearchResult{
			PullRequests: []pkg.PullRequest{{
				Number:      43,
				Owner:       "bborbe",
				Repo:        "repo",
				AuthorLogin: "alice",
				UpdatedAt:   now.Add(-libtime.Minute),
			}},
			RateRemaining: 100,
		}, nil)

		scanner.Scan(ctx)

		Expect(ghClient.GetMaintainerConfigCallCount()).To(Equal(0))
	})
})
