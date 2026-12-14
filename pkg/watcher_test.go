// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg_test

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"time"

	task "github.com/bborbe/agent/command/task"
	taskmocks "github.com/bborbe/agent/mocks"
	"github.com/bborbe/github-pr-watcher/mocks"
	"github.com/bborbe/github-pr-watcher/pkg"
	"github.com/bborbe/github-pr-watcher/pkg/coalesce"
	"github.com/bborbe/github-pr-watcher/pkg/escalate"
	"github.com/bborbe/github-pr-watcher/pkg/filter"
	"github.com/bborbe/github-pr-watcher/pkg/reviewignore"
	"github.com/bborbe/github-pr-watcher/pkg/trust"
	libkv "github.com/bborbe/kv"
	libtime "github.com/bborbe/time"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/bborbe/maintainer/maintainerconfig"
)

// noOpCoalescer admits every head. A zero hold window makes the coalescer
// decide "leading" on every observation, which is the pre-coalesce behaviour
// these tests were written against.
func noOpCoalescer() coalesce.Coalescer {
	return coalesce.NewCoalescer(
		context.Background(),
		0,
		coalesce.NewTimerScheduler(),
		nil,
		libtime.NewCurrentDateTime(),
	)
}

func newTestWatcher(
	ghClient pkg.GitHubClient,
	createSender task.CreateCommandSender,
	cursorPath string,
	startTime libtime.DateTime,
	fakeMetrics *mocks.Metrics,
	trustDecision trust.Trust,
) pkg.Watcher {
	publisher := pkg.NewTaskPublisher(
		createSender,
		trustDecision,
		fakeMetrics,
		pkg.TaskConfig{
			Stage:       "dev",
			MaxSlugLen:  pkg.DefaultMaxSlugLen,
			MaxTitleLen: pkg.DefaultMaxTitleLen,
			TaskSuffix:  "",
		},
		ghClient,
	)
	return pkg.NewWatcher(
		ghClient,
		publisher,
		fakeMetrics,
		cursorPath,
		startTime,
		"bborbe",
		filter.TaskCreationFilters{
			filter.NewDraftFilter(),
			filter.NewBotAuthorFilter([]string{"dependabot[bot]"}),
		},
		filter.TaskCreationFilters{
			filter.NewDraftFilter(),
		},
		"",
		"",
		false,
		nil,
		trustDecision,
		newDisabledUnreviewedScanner(),
		noOpCoalescer(),
		libtime.NewCurrentDateTime(),
	)
}

// newTestWatcherWithTracker mirrors newTestWatcher and wires one PublishTracker
// into both the publisher and the watcher, so a cycle's publish count can be
// asserted.
func newTestWatcherWithTracker(
	ghClient pkg.GitHubClient,
	createSender task.CreateCommandSender,
	cursorPath string,
	startTime libtime.DateTime,
	fakeMetrics *mocks.Metrics,
	trustDecision trust.Trust,
	tracker *pkg.PublishTracker,
) pkg.Watcher {
	publisher := pkg.NewTaskPublisher(
		createSender,
		trustDecision,
		fakeMetrics,
		pkg.TaskConfig{
			Stage:       "dev",
			MaxSlugLen:  pkg.DefaultMaxSlugLen,
			MaxTitleLen: pkg.DefaultMaxTitleLen,
			TaskSuffix:  "",
		},
		ghClient,
		pkg.WithPublishTracker(tracker),
	)
	return pkg.NewWatcher(
		ghClient,
		publisher,
		fakeMetrics,
		cursorPath,
		startTime,
		"bborbe",
		filter.TaskCreationFilters{
			filter.NewDraftFilter(),
			filter.NewBotAuthorFilter([]string{"dependabot[bot]"}),
		},
		filter.TaskCreationFilters{
			filter.NewDraftFilter(),
		},
		"",
		"",
		false,
		nil,
		trustDecision,
		newDisabledUnreviewedScanner(),
		noOpCoalescer(),
		libtime.NewCurrentDateTime(),
		pkg.WithWatcherPublishTracker(tracker),
	)
}

func newTestWatcherWithOverride(
	ghClient pkg.GitHubClient,
	createSender task.CreateCommandSender,
	cursorPath string,
	startTime libtime.DateTime,
	fakeMetrics *mocks.Metrics,
	trustDecision trust.Trust,
	overrideLabel string,
) pkg.Watcher {
	publisher := pkg.NewTaskPublisher(
		createSender,
		trustDecision,
		fakeMetrics,
		pkg.TaskConfig{
			Stage:       "dev",
			MaxSlugLen:  pkg.DefaultMaxSlugLen,
			MaxTitleLen: pkg.DefaultMaxTitleLen,
			TaskSuffix:  "",
		},
		ghClient,
	)
	return pkg.NewWatcher(
		ghClient,
		publisher,
		fakeMetrics,
		cursorPath,
		startTime,
		"bborbe",
		filter.TaskCreationFilters{
			filter.NewDraftFilter(),
			filter.NewBotAuthorFilter([]string{"dependabot[bot]"}),
		},
		filter.TaskCreationFilters{
			filter.NewDraftFilter(),
		},
		overrideLabel,
		"",
		false,
		nil,
		trustDecision,
		newDisabledUnreviewedScanner(),
		noOpCoalescer(),
		libtime.NewCurrentDateTime(),
	)
}

func newTestWatcherWithAutoMerge(
	ghClient pkg.GitHubClient,
	createSender task.CreateCommandSender,
	cursorPath string,
	startTime libtime.DateTime,
	fakeMetrics *mocks.Metrics,
	trustDecision trust.Trust,
	autoMergeLabel string,
	opts ...pkg.WatcherOption,
) pkg.Watcher {
	publisher := pkg.NewTaskPublisher(
		createSender,
		trustDecision,
		fakeMetrics,
		pkg.TaskConfig{
			Stage:       "dev",
			MaxSlugLen:  pkg.DefaultMaxSlugLen,
			MaxTitleLen: pkg.DefaultMaxTitleLen,
			TaskSuffix:  "",
		},
		ghClient,
	)
	return pkg.NewWatcher(
		ghClient,
		publisher,
		fakeMetrics,
		cursorPath,
		startTime,
		"bborbe",
		filter.TaskCreationFilters{
			filter.NewDraftFilter(),
			filter.NewBotAuthorFilter([]string{"dependabot[bot]"}),
		},
		filter.TaskCreationFilters{
			filter.NewDraftFilter(),
		},
		"",
		autoMergeLabel,
		false,
		nil,
		trustDecision,
		newDisabledUnreviewedScanner(),
		noOpCoalescer(),
		libtime.NewCurrentDateTime(),
		opts...,
	)
}

func newTestWatcherWithTrivialAutoMerge(
	ghClient pkg.GitHubClient,
	createSender task.CreateCommandSender,
	cursorPath string,
	startTime libtime.DateTime,
	fakeMetrics *mocks.Metrics,
	trustDecision trust.Trust,
	autoMergeLabel string,
) pkg.Watcher {
	publisher := pkg.NewTaskPublisher(
		createSender,
		trustDecision,
		fakeMetrics,
		pkg.TaskConfig{
			Stage:       "dev",
			MaxSlugLen:  pkg.DefaultMaxSlugLen,
			MaxTitleLen: pkg.DefaultMaxTitleLen,
			TaskSuffix:  "",
		},
		ghClient,
	)
	return pkg.NewWatcher(
		ghClient,
		publisher,
		fakeMetrics,
		cursorPath,
		startTime,
		"bborbe",
		filter.TaskCreationFilters{
			filter.NewDraftFilter(),
			filter.NewBotAuthorFilter([]string{"dependabot[bot]"}),
		},
		filter.TaskCreationFilters{
			filter.NewDraftFilter(),
		},
		"",
		autoMergeLabel,
		true,
		nil,
		trustDecision,
		newDisabledUnreviewedScanner(),
		noOpCoalescer(),
		libtime.NewCurrentDateTime(),
	)
}

func newTestWatcherWithMechanicalOverride(
	ghClient pkg.GitHubClient,
	createSender task.CreateCommandSender,
	cursorPath string,
	startTime libtime.DateTime,
	fakeMetrics *mocks.Metrics,
	trustDecision trust.Trust,
	autoMergeLabel string,
	mechanicalOverrideAuthors []string,
	overrideLabel string,
	opts ...pkg.WatcherOption,
) pkg.Watcher {
	publisher := pkg.NewTaskPublisher(
		createSender,
		trustDecision,
		fakeMetrics,
		pkg.TaskConfig{
			Stage:       "dev",
			MaxSlugLen:  pkg.DefaultMaxSlugLen,
			MaxTitleLen: pkg.DefaultMaxTitleLen,
			TaskSuffix:  "",
		},
		ghClient,
	)
	return pkg.NewWatcher(
		ghClient,
		publisher,
		fakeMetrics,
		cursorPath,
		startTime,
		"bborbe",
		filter.TaskCreationFilters{
			filter.NewDraftFilter(),
			filter.NewBotAuthorFilter([]string{"dependabot[bot]"}),
		},
		filter.TaskCreationFilters{
			filter.NewDraftFilter(),
		},
		overrideLabel,
		autoMergeLabel,
		false,
		mechanicalOverrideAuthors,
		trustDecision,
		newDisabledUnreviewedScanner(),
		noOpCoalescer(),
		libtime.NewCurrentDateTime(),
		opts...,
	)
}

// newDisabledUnreviewedScanner returns a real scanner with no configured
// logins, so Scan is a no-op. Existing poll assertions keep their GitHub-call
// counts unchanged.
func newDisabledUnreviewedScanner() pkg.UnreviewedScanner {
	return pkg.NewUnreviewedScanner(
		new(mocks.GitHubClient),
		new(mocks.TaskPublisher),
		pkg.NewDispatchLedger(),
		new(mocks.Metrics),
		libtime.CurrentDateTimeGetterFunc(func() libtime.DateTime {
			return libtime.DateTime(time.Time{})
		}),
		"bborbe",
		filter.TaskCreationFilters{},
		trust.NewAuthorAllowlist(nil),
		"",
		0,
		0,
		pkg.UnreviewedConfig{},
	)
}

var _ = Describe("pkg.Watcher", func() {
	var (
		ctx          context.Context
		cancel       context.CancelFunc
		ghClient     *mocks.GitHubClient
		createSender *taskmocks.TaskCreateCommandSender
		fakeMetrics  *mocks.Metrics
		tmpDir       string
		cursorPath   string
		startTime    libtime.DateTime
	)

	BeforeEach(func() {
		ctx, cancel = context.WithCancel(context.Background())
		ghClient = new(mocks.GitHubClient)
		createSender = new(taskmocks.TaskCreateCommandSender)
		fakeMetrics = new(mocks.Metrics)
		startTime = libtime.DateTime(time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC))
		var err error
		tmpDir, err = os.MkdirTemp("", "watcher-test-*")
		Expect(err).NotTo(HaveOccurred())
		cursorPath = filepath.Join(tmpDir, "cursor.json")
	})

	AfterEach(func() {
		cancel()
		_ = os.RemoveAll(tmpDir) // #nosec G104 -- best-effort temp dir cleanup
	})

	Describe("No PRs returned", func() {
		It("returns nil, cursor saved", func() {
			ghClient.SearchPRsReturns(pkg.SearchResult{
				PullRequests:  nil,
				HasNextPage:   false,
				RateRemaining: 100,
			}, nil)

			w := newTestWatcher(
				ghClient,
				createSender,
				cursorPath,
				startTime,
				fakeMetrics,
				trust.NewAuthorAllowlist([]string{"alice"}),
			)
			err := w.Poll(ctx)
			Expect(err).NotTo(HaveOccurred())
			Expect(createSender.SendCommandCallCount()).To(Equal(0))
			_, err = os.Stat(cursorPath)
			Expect(err).NotTo(HaveOccurred())
			Expect(fakeMetrics.IncPollCycleCallCount()).To(Equal(1))
			result := fakeMetrics.IncPollCycleArgsForCall(0)
			Expect(result).To(Equal("success"))
		})

		It("populates the gauge from /rate_limit when the cycle makes no core call", func() {
			// Search-only cycle (no open PRs) leaves the transport-captured
			// remaining at 0; the gauge must fall back to the /rate_limit
			// core reading so it never sits at the unpopulated 0 sentinel
			// (which would falsely read as quota exhaustion).
			ghClient.RateLimitRemainingReturns(0)
			ghClient.GetRateLimitCoreRemainingReturns(4994, nil)
			ghClient.SearchPRsReturns(pkg.SearchResult{
				PullRequests:  nil,
				HasNextPage:   false,
				RateRemaining: 29, // search bucket — must NOT be published
			}, nil)

			w := newTestWatcher(
				ghClient,
				createSender,
				cursorPath,
				startTime,
				fakeMetrics,
				trust.NewAuthorAllowlist([]string{"alice"}),
			)
			err := w.Poll(ctx)
			Expect(err).NotTo(HaveOccurred())
			Expect(ghClient.GetRateLimitCoreRemainingCallCount()).To(Equal(1))
			Expect(fakeMetrics.SetRateLimitRemainingCallCount()).To(Equal(1))
			Expect(fakeMetrics.SetRateLimitRemainingArgsForCall(0)).To(Equal(4994))
		})
	})

	Describe("New PR (no existing cursor entry)", func() {
		It("publishes CreateTaskCommand", func() {
			pr := pkg.PullRequest{
				Number:      42,
				Owner:       "bborbe",
				Repo:        "code-reviewer",
				Title:       "feat: new feature",
				HTMLURL:     "https://github.com/bborbe/maintainer/pull/42",
				AuthorLogin: "alice",
				IsDraft:     false,
				UpdatedAt:   libtime.DateTime(time.Date(2026, 2, 1, 0, 0, 0, 0, time.UTC)),
			}
			ghClient.SearchPRsReturns(pkg.SearchResult{
				PullRequests:  []pkg.PullRequest{pr},
				HasNextPage:   false,
				RateRemaining: 100,
			}, nil)
			ghClient.GetPRDetailsReturns(
				pkg.PRDetails{
					HeadSHA:  "abc123",
					CloneURL: "https://github.com/owner/repo.git",
					BaseRef:  "master",
				},
				nil,
			)
			createSender.SendCommandReturns(nil)

			w := newTestWatcher(
				ghClient,
				createSender,
				cursorPath,
				startTime,
				fakeMetrics,
				trust.NewAuthorAllowlist([]string{"alice"}),
			)
			err := w.Poll(ctx)
			Expect(err).NotTo(HaveOccurred())

			Expect(createSender.SendCommandCallCount()).To(Equal(1))

			_, cmd := createSender.SendCommandArgsForCall(0)
			Expect(string(cmd.TaskIdentifier)).NotTo(BeEmpty())
			Expect(cmd.Frontmatter["assignee"]).To(Equal("pr-reviewer-agent"))
			Expect(cmd.Frontmatter["task_type"]).To(Equal("pr-review"))
			Expect(
				cmd.Title,
			).To(Equal("PR Review github - bborbe-code-reviewer - 42 - abc123 - feat-new-feature"))
			Expect(fakeMetrics.IncPRPublishedCallCount()).To(Equal(1))
			command := fakeMetrics.IncPRPublishedArgsForCall(0)
			Expect(command).To(Equal("create"))
		})

		It("records the publish on the tracker", func() {
			ghClient.SearchPRsReturns(pkg.SearchResult{
				PullRequests: []pkg.PullRequest{{
					Number:      42,
					Owner:       "bborbe",
					Repo:        "code-reviewer",
					Title:       "feat: new feature",
					HTMLURL:     "https://github.com/bborbe/maintainer/pull/42",
					AuthorLogin: "alice",
					UpdatedAt:   libtime.DateTime(time.Date(2026, 2, 1, 0, 0, 0, 0, time.UTC)),
				}},
				HasNextPage:   false,
				RateRemaining: 100,
			}, nil)
			ghClient.GetPRDetailsReturns(
				pkg.PRDetails{
					HeadSHA:  "abc123",
					CloneURL: "https://github.com/owner/repo.git",
					BaseRef:  "master",
				},
				nil,
			)
			createSender.SendCommandReturns(nil)

			tracker := pkg.NewPublishTracker(libtime.CurrentDateTimeGetterFunc(
				func() libtime.DateTime { return startTime },
			))
			w := newTestWatcherWithTracker(
				ghClient,
				createSender,
				cursorPath,
				startTime,
				fakeMetrics,
				trust.NewAuthorAllowlist([]string{"alice"}),
				tracker,
			)
			Expect(w.Poll(ctx)).NotTo(HaveOccurred())

			count, last := tracker.Snapshot()
			Expect(count).To(Equal(int64(1)))
			Expect(last.IsZero()).To(BeFalse())
		})

		It("records nothing when the cycle published nothing", func() {
			ghClient.SearchPRsReturns(pkg.SearchResult{
				PullRequests:  nil,
				HasNextPage:   false,
				RateRemaining: 100,
			}, nil)

			tracker := pkg.NewPublishTracker(libtime.CurrentDateTimeGetterFunc(
				func() libtime.DateTime { return startTime },
			))
			w := newTestWatcherWithTracker(
				ghClient,
				createSender,
				cursorPath,
				startTime,
				fakeMetrics,
				trust.NewAuthorAllowlist([]string{"alice"}),
				tracker,
			)
			Expect(w.Poll(ctx)).NotTo(HaveOccurred())

			count, _ := tracker.Snapshot()
			Expect(count).To(Equal(int64(0)))
		})
	})

	Describe("Existing PR, same SHA", func() {
		It("publishes nothing", func() {
			pr := pkg.PullRequest{
				Number:      42,
				Owner:       "bborbe",
				Repo:        "code-reviewer",
				Title:       "existing pr",
				AuthorLogin: "alice",
				UpdatedAt:   libtime.DateTime(time.Date(2026, 2, 1, 0, 0, 0, 0, time.UTC)),
			}
			ghClient.SearchPRsReturns(pkg.SearchResult{
				PullRequests:  []pkg.PullRequest{pr},
				HasNextPage:   false,
				RateRemaining: 100,
			}, nil)
			ghClient.GetPRDetailsReturns(
				pkg.PRDetails{
					HeadSHA:  "sha-existing",
					CloneURL: "https://github.com/owner/repo.git",
					BaseRef:  "master",
				},
				nil,
			)

			// Pre-populate cursor with the same SHA
			w := newTestWatcher(
				ghClient,
				createSender,
				cursorPath,
				startTime,
				fakeMetrics,
				trust.NewAuthorAllowlist([]string{"alice"}),
			)
			// First poll: creates the entry
			createSender.SendCommandReturns(nil)
			Expect(w.Poll(ctx)).NotTo(HaveOccurred())
			Expect(createSender.SendCommandCallCount()).To(Equal(1))

			// Second poll: same SHA, no publish
			createSender = new(taskmocks.TaskCreateCommandSender)
			w = newTestWatcher(
				ghClient,
				createSender,
				cursorPath,
				startTime,
				fakeMetrics,
				trust.NewAuthorAllowlist([]string{"alice"}),
			)
			Expect(w.Poll(ctx)).NotTo(HaveOccurred())
			Expect(createSender.SendCommandCallCount()).To(Equal(0))
		})
	})

	Describe("New commit on existing PR (different SHA) — per-SHA spawn", func() {
		It("publishes a new CreateTaskCommand for the new SHA", func() {
			pr := pkg.PullRequest{
				Number:      42,
				Owner:       "bborbe",
				Repo:        "code-reviewer",
				Title:       "force pushed pr",
				AuthorLogin: "alice",
				UpdatedAt:   libtime.DateTime(time.Date(2026, 2, 1, 0, 0, 0, 0, time.UTC)),
			}

			// First poll: SHA=old-sha → CreateTaskCommand published
			ghClient.SearchPRsReturns(pkg.SearchResult{
				PullRequests:  []pkg.PullRequest{pr},
				HasNextPage:   false,
				RateRemaining: 100,
			}, nil)
			ghClient.GetPRDetailsReturns(
				pkg.PRDetails{
					HeadSHA:  "old-sha",
					CloneURL: "https://github.com/owner/repo.git",
					BaseRef:  "master",
				},
				nil,
			)
			createSender.SendCommandReturns(nil)

			w := newTestWatcher(
				ghClient,
				createSender,
				cursorPath,
				startTime,
				fakeMetrics,
				trust.NewAuthorAllowlist([]string{"alice"}),
			)
			Expect(w.Poll(ctx)).NotTo(HaveOccurred())
			Expect(createSender.SendCommandCallCount()).To(Equal(1))

			// Second poll: SHA=new-sha → new CreateTaskCommand
			createSender2 := new(taskmocks.TaskCreateCommandSender)
			ghClient.GetPRDetailsReturns(
				pkg.PRDetails{
					HeadSHA:  "new-sha",
					CloneURL: "https://github.com/owner/repo.git",
					BaseRef:  "master",
				},
				nil,
			)
			createSender2.SendCommandReturns(nil)

			w2 := newTestWatcher(
				ghClient,
				createSender2,
				cursorPath,
				startTime,
				fakeMetrics,
				trust.NewAuthorAllowlist([]string{"alice"}),
			)
			Expect(w2.Poll(ctx)).NotTo(HaveOccurred())

			// New SHA → new CreateTaskCommand published
			Expect(createSender2.SendCommandCallCount()).To(Equal(1))
			_, cmd := createSender2.SendCommandArgsForCall(0)
			Expect(cmd.Title).To(ContainSubstring("new-sha"))
			// Old task identifier (old-sha) must differ from new task identifier (new-sha)
			_, cmd1 := createSender.SendCommandArgsForCall(0)
			Expect(string(cmd.TaskIdentifier)).NotTo(Equal(string(cmd1.TaskIdentifier)))
		})
	})

	Describe("Draft PR", func() {
		It("is skipped, no publish calls", func() {
			pr := pkg.PullRequest{
				Number:      1,
				Owner:       "bborbe",
				Repo:        "repo",
				AuthorLogin: "alice",
				IsDraft:     true,
				UpdatedAt:   libtime.DateTime(fixedNow),
			}
			ghClient.SearchPRsReturns(pkg.SearchResult{
				PullRequests:  []pkg.PullRequest{pr},
				HasNextPage:   false,
				RateRemaining: 100,
			}, nil)

			w := newTestWatcher(
				ghClient,
				createSender,
				cursorPath,
				startTime,
				fakeMetrics,
				trust.NewAuthorAllowlist([]string{"alice"}),
			)
			Expect(w.Poll(ctx)).NotTo(HaveOccurred())
			Expect(createSender.SendCommandCallCount()).To(Equal(0))
		})
	})

	Describe("Bot-authored PR", func() {
		It("is skipped, no publish calls", func() {
			pr := pkg.PullRequest{
				Number:      2,
				Owner:       "bborbe",
				Repo:        "repo",
				AuthorLogin: "dependabot[bot]",
				IsDraft:     false,
				UpdatedAt:   libtime.DateTime(fixedNow),
			}
			ghClient.SearchPRsReturns(pkg.SearchResult{
				PullRequests:  []pkg.PullRequest{pr},
				HasNextPage:   false,
				RateRemaining: 100,
			}, nil)

			w := newTestWatcher(
				ghClient,
				createSender,
				cursorPath,
				startTime,
				fakeMetrics,
				trust.NewAuthorAllowlist([]string{"alice"}),
			)
			Expect(w.Poll(ctx)).NotTo(HaveOccurred())
			Expect(createSender.SendCommandCallCount()).To(Equal(0))
		})
	})

	Describe("GitHub error", func() {
		It("Poll returns nil, cursor unchanged, no publish calls", func() {
			ghClient.SearchPRsReturns(pkg.SearchResult{}, errors.New("network timeout"))

			w := newTestWatcher(
				ghClient,
				createSender,
				cursorPath,
				startTime,
				fakeMetrics,
				trust.NewAuthorAllowlist([]string{"alice"}),
			)
			err := w.Poll(ctx)
			Expect(err).NotTo(HaveOccurred())
			Expect(createSender.SendCommandCallCount()).To(Equal(0))
			// pkg.Cursor file should not exist (no save after error)
			_, statErr := os.Stat(cursorPath)
			Expect(os.IsNotExist(statErr)).To(BeTrue())
			Expect(fakeMetrics.IncPollCycleCallCount()).To(Equal(1))
			result := fakeMetrics.IncPollCycleArgsForCall(0)
			Expect(result).To(Equal("github_error"))
		})
	})

	Describe("Kafka publish fails (CreateTaskCommand)", func() {
		It("Poll returns nil, cursor not updated for that PR", func() {
			pr := pkg.PullRequest{
				Number:      99,
				Owner:       "bborbe",
				Repo:        "repo",
				AuthorLogin: "alice",
				UpdatedAt:   libtime.DateTime(time.Date(2026, 3, 1, 0, 0, 0, 0, time.UTC)),
			}
			ghClient.SearchPRsReturns(pkg.SearchResult{
				PullRequests:  []pkg.PullRequest{pr},
				HasNextPage:   false,
				RateRemaining: 100,
			}, nil)
			ghClient.GetPRDetailsReturns(
				pkg.PRDetails{
					HeadSHA:  "sha123",
					CloneURL: "https://github.com/owner/repo.git",
					BaseRef:  "master",
				},
				nil,
			)
			createSender.SendCommandReturns(errors.New("kafka unavailable"))

			w := newTestWatcher(
				ghClient,
				createSender,
				cursorPath,
				startTime,
				fakeMetrics,
				trust.NewAuthorAllowlist([]string{"alice"}),
			)
			err := w.Poll(ctx)
			Expect(err).NotTo(HaveOccurred())

			// HeadSHAs should not include this PR since publish failed
			// Verify by doing a second poll and checking SendCommand is called again
			createSender2 := new(taskmocks.TaskCreateCommandSender)
			createSender2.SendCommandReturns(nil)
			w2 := newTestWatcher(
				ghClient,
				createSender2,
				cursorPath,
				startTime,
				fakeMetrics,
				trust.NewAuthorAllowlist([]string{"alice"}),
			)
			Expect(w2.Poll(ctx)).NotTo(HaveOccurred())
			Expect(createSender2.SendCommandCallCount()).To(Equal(1))
		})
	})

	Describe("Context cancellation between pages", func() {
		It("Poll returns nil cleanly", func() {
			cancelCtx, cancelFn := context.WithCancel(context.Background())

			callCount := 0
			ghClient.SearchPRsStub = func(c context.Context, scope string, since libtime.DateTime, page int) (pkg.SearchResult, error) {
				callCount++
				if callCount == 1 {
					cancelFn() // cancel context after first page
					return pkg.SearchResult{
						PullRequests:  nil,
						HasNextPage:   true,
						NextPage:      2,
						RateRemaining: 100,
					}, nil
				}
				return pkg.SearchResult{}, nil
			}

			w := newTestWatcher(
				ghClient,
				createSender,
				cursorPath,
				startTime,
				fakeMetrics,
				trust.NewAuthorAllowlist([]string{"alice"}),
			)
			err := w.Poll(cancelCtx)
			Expect(err).NotTo(HaveOccurred())
		})
	})

	Describe("pkg.Cursor file missing on first poll", func() {
		It("uses startTime as since, calls SearchPRs correctly", func() {
			ghClient.SearchPRsReturns(pkg.SearchResult{
				HasNextPage:   false,
				RateRemaining: 100,
			}, nil)

			w := newTestWatcher(
				ghClient,
				createSender,
				cursorPath,
				startTime,
				fakeMetrics,
				trust.NewAuthorAllowlist([]string{"alice"}),
			)
			Expect(w.Poll(ctx)).NotTo(HaveOccurred())

			Expect(ghClient.SearchPRsCallCount()).To(Equal(1))
			_, _, since, _ := ghClient.SearchPRsArgsForCall(0)
			Expect(since).To(Equal(startTime))
		})
	})

	Describe("LoadCursor error (unreadable cursor file)", func() {
		It("Poll returns a non-nil error", func() {
			if os.Getuid() == 0 {
				Skip("running as root, skipping permission test")
			}
			Expect(os.WriteFile(cursorPath, []byte("{}"), 0600)).To(Succeed())
			Expect(os.Chmod(cursorPath, 0000)).To(Succeed())
			defer func() { _ = os.Chmod(cursorPath, 0600) }()

			w := newTestWatcher(
				ghClient,
				createSender,
				cursorPath,
				startTime,
				fakeMetrics,
				trust.NewAuthorAllowlist([]string{"alice"}),
			)
			err := w.Poll(ctx)
			Expect(err).To(HaveOccurred())
		})
	})

	Describe("Closed PR pruned from cursor after poll", func() {
		It("removes closed PR's task ID from HeadSHAs after second poll", func() {
			prA := pkg.PullRequest{
				Number:      42,
				Owner:       "bborbe",
				Repo:        "code-reviewer",
				Title:       "pr A",
				AuthorLogin: "alice",
				UpdatedAt:   libtime.DateTime(time.Date(2026, 2, 1, 0, 0, 0, 0, time.UTC)),
			}
			prB := pkg.PullRequest{
				Number:      43,
				Owner:       "bborbe",
				Repo:        "code-reviewer",
				Title:       "pr B",
				AuthorLogin: "alice",
				UpdatedAt:   libtime.DateTime(time.Date(2026, 2, 1, 0, 0, 0, 0, time.UTC)),
			}

			// First poll: both PRs open
			ghClient.SearchPRsReturns(pkg.SearchResult{
				PullRequests:  []pkg.PullRequest{prA, prB},
				HasNextPage:   false,
				RateRemaining: 100,
			}, nil)
			ghClient.GetPRDetailsReturns(
				pkg.PRDetails{
					HeadSHA:  "sha-initial",
					CloneURL: "https://github.com/owner/repo.git",
					BaseRef:  "master",
				},
				nil,
			)
			createSender.SendCommandReturns(nil)

			w := newTestWatcher(
				ghClient,
				createSender,
				cursorPath,
				startTime,
				fakeMetrics,
				trust.NewAuthorAllowlist([]string{"alice"}),
			)
			Expect(w.Poll(ctx)).NotTo(HaveOccurred())
			Expect(createSender.SendCommandCallCount()).To(Equal(2))

			// Second poll: only PR A returned (PR B closed/merged)
			ghClient.SearchPRsReturns(pkg.SearchResult{
				PullRequests:  []pkg.PullRequest{prA},
				HasNextPage:   false,
				RateRemaining: 100,
			}, nil)
			createSender2 := new(taskmocks.TaskCreateCommandSender)
			createSender2.SendCommandReturns(nil)
			w2 := newTestWatcher(
				ghClient,
				createSender2,
				cursorPath,
				startTime,
				fakeMetrics,
				trust.NewAuthorAllowlist([]string{"alice"}),
			)
			Expect(w2.Poll(ctx)).NotTo(HaveOccurred())

			cursor, err := pkg.LoadCursor(ctx, cursorPath, startTime)
			Expect(err).NotTo(HaveOccurred())

			taskIDA := pkg.DeriveTaskID(prA.Owner, prA.Repo, prA.Number, "sha-initial").String()
			taskIDB := pkg.DeriveTaskID(prB.Owner, prB.Repo, prB.Number, "sha-initial").String()
			Expect(cursor.HeadSHAs).To(HaveKey(taskIDA))
			Expect(cursor.HeadSHAs).NotTo(HaveKey(taskIDB))
		})
	})

	Describe("New SHA create Kafka error — cursor does not advance to new SHA", func() {
		It("does not add new SHA's task ID to cursor when publish fails, Poll returns nil", func() {
			pr := pkg.PullRequest{
				Number:      55,
				Owner:       "bborbe",
				Repo:        "repo",
				AuthorLogin: "alice",
				UpdatedAt:   libtime.DateTime(time.Date(2026, 2, 1, 0, 0, 0, 0, time.UTC)),
			}

			// Poll 1: SHA=sha-v1 → create succeeds
			ghClient.SearchPRsReturns(pkg.SearchResult{
				PullRequests:  []pkg.PullRequest{pr},
				HasNextPage:   false,
				RateRemaining: 100,
			}, nil)
			ghClient.GetPRDetailsReturns(
				pkg.PRDetails{
					HeadSHA:  "sha-v1",
					CloneURL: "https://github.com/owner/repo.git",
					BaseRef:  "master",
				},
				nil,
			)
			createSender.SendCommandReturns(nil)

			w := newTestWatcher(ghClient, createSender, cursorPath, startTime, fakeMetrics,
				trust.NewAuthorAllowlist([]string{"alice"}))
			Expect(w.Poll(ctx)).NotTo(HaveOccurred())
			Expect(createSender.SendCommandCallCount()).To(Equal(1))

			// Poll 2: SHA=sha-v2 → create FAILS
			ghClient.GetPRDetailsReturns(
				pkg.PRDetails{
					HeadSHA:  "sha-v2",
					CloneURL: "https://github.com/owner/repo.git",
					BaseRef:  "master",
				},
				nil,
			)
			createSender2 := new(taskmocks.TaskCreateCommandSender)
			createSender2.SendCommandReturns(errors.New("kafka unavailable"))
			w2 := newTestWatcher(ghClient, createSender2, cursorPath, startTime, fakeMetrics,
				trust.NewAuthorAllowlist([]string{"alice"}))
			Expect(w2.Poll(ctx)).NotTo(HaveOccurred())
			Expect(createSender2.SendCommandCallCount()).To(Equal(1))

			// SHA-v2 task ID must NOT be in cursor after failed publish
			taskIDv2 := pkg.DeriveTaskID(pr.Owner, pr.Repo, pr.Number, "sha-v2").String()
			cursor, err := pkg.LoadCursor(ctx, cursorPath, startTime)
			Expect(err).NotTo(HaveOccurred())
			Expect(cursor.HeadSHAs).NotTo(HaveKey(taskIDv2))
		})
	})

	Describe("fetchHeadSHA returns an error", func() {
		It("Poll returns nil, SendCommand never called", func() {
			pr := pkg.PullRequest{
				Number:      77,
				Owner:       "bborbe",
				Repo:        "repo",
				AuthorLogin: "alice",
				UpdatedAt:   libtime.DateTime(time.Date(2026, 2, 1, 0, 0, 0, 0, time.UTC)),
			}
			ghClient.SearchPRsReturns(pkg.SearchResult{
				PullRequests:  []pkg.PullRequest{pr},
				HasNextPage:   false,
				RateRemaining: 100,
			}, nil)
			ghClient.GetPRDetailsReturns(pkg.PRDetails{}, errors.New("github api error"))

			w := newTestWatcher(
				ghClient,
				createSender,
				cursorPath,
				startTime,
				fakeMetrics,
				trust.NewAuthorAllowlist([]string{"alice"}),
			)
			Expect(w.Poll(ctx)).NotTo(HaveOccurred())
			Expect(createSender.SendCommandCallCount()).To(Equal(0))

			// Cursor LastUpdatedAt should not advance past startTime
			cursor, err := pkg.LoadCursor(ctx, cursorPath, startTime)
			Expect(err).NotTo(HaveOccurred())
			Expect(cursor.LastUpdatedAt).To(Equal(startTime))
		})
	})

	Describe("fetchHeadSHA cache hit with duplicate task ID", func() {
		It("calls GetPRDetails once and SendCommand once for same PR twice in results", func() {
			pr1 := pkg.PullRequest{
				Number:      10,
				Owner:       "bborbe",
				Repo:        "repo",
				AuthorLogin: "alice",
				UpdatedAt:   libtime.DateTime(time.Date(2026, 2, 1, 0, 0, 0, 0, time.UTC)),
			}
			// Identical Owner/Repo/Number → same task ID
			pr2 := pr1

			ghClient.SearchPRsReturns(pkg.SearchResult{
				PullRequests:  []pkg.PullRequest{pr1, pr2},
				HasNextPage:   false,
				RateRemaining: 100,
			}, nil)
			ghClient.GetPRDetailsReturns(
				pkg.PRDetails{
					HeadSHA:  "sha-dedup",
					CloneURL: "https://github.com/owner/repo.git",
					BaseRef:  "master",
				},
				nil,
			)
			createSender.SendCommandReturns(nil)

			w := newTestWatcher(
				ghClient,
				createSender,
				cursorPath,
				startTime,
				fakeMetrics,
				trust.NewAuthorAllowlist([]string{"alice"}),
			)
			Expect(w.Poll(ctx)).NotTo(HaveOccurred())

			Expect(ghClient.GetPRDetailsCallCount()).To(Equal(1))
			Expect(createSender.SendCommandCallCount()).To(Equal(1))
		})
	})

	Describe("pkg.Cursor save fails", func() {
		It("Poll returns nil (non-crash)", func() {
			ghClient.SearchPRsReturns(pkg.SearchResult{
				HasNextPage:   false,
				RateRemaining: 100,
			}, nil)

			// Use an unwritable path
			w := newTestWatcher(
				ghClient,
				createSender,
				"/nonexistent/path/cursor.json",
				startTime,
				fakeMetrics,
				trust.NewAuthorAllowlist([]string{"alice"}),
			)
			err := w.Poll(ctx)
			Expect(err).NotTo(HaveOccurred())
		})
	})

	Describe("GetPRDetails caches result", func() {
		It("calls GetPRDetails once per unique PR", func() {
			prs := []pkg.PullRequest{
				{
					Number:      1,
					Owner:       "bborbe",
					Repo:        "repo",
					AuthorLogin: "alice",
					UpdatedAt:   libtime.DateTime(fixedNow),
				},
			}
			ghClient.SearchPRsReturns(pkg.SearchResult{
				PullRequests:  prs,
				HasNextPage:   false,
				RateRemaining: 100,
			}, nil)
			ghClient.GetPRDetailsReturns(
				pkg.PRDetails{
					HeadSHA:  "sha1",
					CloneURL: "https://github.com/owner/repo.git",
					BaseRef:  "master",
				},
				nil,
			)
			createSender.SendCommandReturns(nil)

			w := newTestWatcher(
				ghClient,
				createSender,
				cursorPath,
				startTime,
				fakeMetrics,
				trust.NewAuthorAllowlist([]string{"alice"}),
			)
			Expect(w.Poll(ctx)).NotTo(HaveOccurred())
			Expect(ghClient.GetPRDetailsCallCount()).To(Equal(1))
		})
	})

	Describe("buildFrontmatter fields", func() {
		It("includes required keys", func() {
			pr := pkg.PullRequest{
				Number:      5,
				Owner:       "bborbe",
				Repo:        "repo",
				Title:       "my title",
				AuthorLogin: "alice",
				UpdatedAt:   libtime.DateTime(fixedNow),
			}
			ghClient.SearchPRsReturns(pkg.SearchResult{
				PullRequests:  []pkg.PullRequest{pr},
				HasNextPage:   false,
				RateRemaining: 100,
			}, nil)
			ghClient.GetPRDetailsReturns(
				pkg.PRDetails{
					HeadSHA:  "sha1",
					CloneURL: "https://github.com/owner/repo.git",
					BaseRef:  "master",
				},
				nil,
			)
			createSender.SendCommandReturns(nil)

			w := newTestWatcher(
				ghClient,
				createSender,
				cursorPath,
				startTime,
				fakeMetrics,
				trust.NewAuthorAllowlist([]string{"alice"}),
			)
			Expect(w.Poll(ctx)).NotTo(HaveOccurred())

			Expect(createSender.SendCommandCallCount()).To(Equal(1))
			_, cmd := createSender.SendCommandArgsForCall(0)
			Expect(cmd.Frontmatter["task_type"]).To(Equal("pr-review"))
			Expect(cmd.Frontmatter["assignee"]).To(Equal("pr-reviewer-agent"))
			Expect(cmd.Frontmatter["phase"]).To(Equal("planning"))
			Expect(cmd.Frontmatter["status"]).To(Equal("in_progress"))
			Expect(cmd.Frontmatter["stage"]).To(Equal("dev"))
			Expect(cmd.Frontmatter["title"]).To(Equal("my title"))
			Expect(cmd.Frontmatter["task_identifier"]).NotTo(BeEmpty())
			Expect(cmd.Title).To(Equal("PR Review github - bborbe-repo - 5 - sha1 - my-title"))
		})
	})

	Describe("New commit (per-SHA spawn) — title contains SHA segment", func() {
		It("CreateTaskCommand title contains sha[:8] between PR number and slug", func() {
			pr := pkg.PullRequest{
				Number:      7,
				Owner:       "bborbe",
				Repo:        "repo",
				AuthorLogin: "alice",
				UpdatedAt:   libtime.DateTime(time.Date(2026, 2, 1, 0, 0, 0, 0, time.UTC)),
			}

			// Poll 1: SHA=sha-v1xx
			ghClient.SearchPRsReturns(pkg.SearchResult{
				PullRequests:  []pkg.PullRequest{pr},
				HasNextPage:   false,
				RateRemaining: 100,
			}, nil)
			ghClient.GetPRDetailsReturns(
				pkg.PRDetails{
					HeadSHA:  "sha-v1xx",
					CloneURL: "https://github.com/owner/repo.git",
					BaseRef:  "master",
				},
				nil,
			)
			createSender.SendCommandReturns(nil)
			w := newTestWatcher(ghClient, createSender, cursorPath, startTime, fakeMetrics,
				trust.NewAuthorAllowlist([]string{"alice"}))
			Expect(w.Poll(ctx)).NotTo(HaveOccurred())

			// Poll 2: SHA=sha-v2xx — new CreateTaskCommand, title contains "sha-v2xx"
			createSender2 := new(taskmocks.TaskCreateCommandSender)
			ghClient.GetPRDetailsReturns(
				pkg.PRDetails{
					HeadSHA:  "sha-v2xx",
					CloneURL: "https://github.com/owner/repo.git",
					BaseRef:  "master",
				},
				nil,
			)
			createSender2.SendCommandReturns(nil)
			w2 := newTestWatcher(ghClient, createSender2, cursorPath, startTime, fakeMetrics,
				trust.NewAuthorAllowlist([]string{"alice"}))
			Expect(w2.Poll(ctx)).NotTo(HaveOccurred())

			Expect(createSender2.SendCommandCallCount()).To(Equal(1))
			_, cmd := createSender2.SendCommandArgsForCall(0)
			Expect(cmd.Title).To(ContainSubstring("sha-v2xx"))
			Expect(cmd.Frontmatter["ref"]).To(Equal("sha-v2xx"))
			Expect(cmd.Frontmatter["task_type"]).To(Equal("pr-review"))
		})
	})

	Describe("Fail-closed on empty head SHA", func() {
		It("skips PR when HeadSHA is empty, no create published", func() {
			pr := pkg.PullRequest{
				Number:      88,
				Owner:       "bborbe",
				Repo:        "repo",
				AuthorLogin: "alice",
				UpdatedAt:   libtime.DateTime(time.Date(2026, 2, 1, 0, 0, 0, 0, time.UTC)),
			}
			ghClient.SearchPRsReturns(pkg.SearchResult{
				PullRequests:  []pkg.PullRequest{pr},
				HasNextPage:   false,
				RateRemaining: 100,
			}, nil)
			ghClient.GetPRDetailsReturns(
				pkg.PRDetails{
					HeadSHA:  "",
					CloneURL: "https://github.com/owner/repo.git",
					BaseRef:  "master",
				},
				nil,
			)

			w := newTestWatcher(
				ghClient,
				createSender,
				cursorPath,
				startTime,
				fakeMetrics,
				trust.NewAuthorAllowlist([]string{"alice"}),
			)
			Expect(w.Poll(ctx)).NotTo(HaveOccurred())
			Expect(createSender.SendCommandCallCount()).To(Equal(0))
		})
	})

	Describe("Trust decisions", func() {
		var (
			pr pkg.PullRequest
		)

		BeforeEach(func() {
			pr = pkg.PullRequest{
				Number:      10,
				Owner:       "bborbe",
				Repo:        "repo",
				Title:       "some PR",
				HTMLURL:     "https://github.com/bborbe/repo/pull/10",
				AuthorLogin: "alice",
				UpdatedAt:   libtime.DateTime(time.Date(2026, 3, 1, 0, 0, 0, 0, time.UTC)),
			}
			ghClient.SearchPRsReturns(pkg.SearchResult{
				PullRequests:  []pkg.PullRequest{pr},
				HasNextPage:   false,
				RateRemaining: 100,
			}, nil)
			ghClient.GetPRDetailsReturns(
				pkg.PRDetails{
					HeadSHA:  "sha1",
					CloneURL: "https://github.com/owner/repo.git",
					BaseRef:  "master",
				},
				nil,
			)
		})

		Describe("Trusted-author new PR", func() {
			It("publishes CreateTaskCommand with planning/in_progress frontmatter", func() {
				createSender.SendCommandReturns(nil)
				w := newTestWatcher(
					ghClient,
					createSender,
					cursorPath,
					startTime,
					fakeMetrics,
					trust.NewAuthorAllowlist([]string{"alice"}),
				)
				Expect(w.Poll(ctx)).NotTo(HaveOccurred())
				Expect(createSender.SendCommandCallCount()).To(Equal(1))
				_, cmd := createSender.SendCommandArgsForCall(0)
				Expect(cmd.Frontmatter["task_type"]).To(Equal("pr-review"))
				Expect(cmd.Frontmatter["assignee"]).To(Equal("pr-reviewer-agent"))
				Expect(cmd.Frontmatter["phase"]).To(Equal("planning"))
				Expect(cmd.Frontmatter["status"]).To(Equal("in_progress"))
				Expect(cmd.Title).To(Equal("PR Review github - bborbe-repo - 10 - sha1 - some-pr"))
			})
		})

		Describe("Untrusted-author new PR", func() {
			It(
				"publishes CreateTaskCommand with human_review/todo frontmatter and untrusted body",
				func() {
					createSender.SendCommandReturns(nil)
					w := newTestWatcher(
						ghClient,
						createSender,
						cursorPath,
						startTime,
						fakeMetrics,
						trust.NewAuthorAllowlist([]string{"bob"}),
					)
					Expect(w.Poll(ctx)).NotTo(HaveOccurred())
					Expect(createSender.SendCommandCallCount()).To(Equal(1))
					_, cmd := createSender.SendCommandArgsForCall(0)
					Expect(cmd.Frontmatter["task_type"]).To(Equal("pr-review"))
					Expect(cmd.Frontmatter["assignee"]).To(Equal(""))
					Expect(cmd.Frontmatter["phase"]).To(Equal("human_review"))
					Expect(cmd.Frontmatter["status"]).To(Equal("todo"))
					Expect(cmd.Body).To(ContainSubstring("alice"))
					Expect(cmd.Body).To(ContainSubstring("Untrusted author"))
					Expect(cmd.Body).To(ContainSubstring("TRUSTED_AUTHORS"))
					Expect(cmd.Body).NotTo(ContainSubstring("phase: in_progress"))
					Expect(
						cmd.Title,
					).To(Equal("PR Review github - bborbe-repo - 10 - sha1 - some-pr"))
				},
			)
		})

		Describe("Untrusted-author new commit", func() {
			It(
				"publishes CreateTaskCommand with human_review/todo frontmatter for new SHA",
				func() {
					createSender.SendCommandReturns(nil)
					w := newTestWatcher(ghClient, createSender, cursorPath, startTime, fakeMetrics,
						trust.NewAuthorAllowlist([]string{"bob"}))
					Expect(w.Poll(ctx)).NotTo(HaveOccurred())
					Expect(createSender.SendCommandCallCount()).To(Equal(1))

					createSender2 := new(taskmocks.TaskCreateCommandSender)
					ghClient.GetPRDetailsReturns(
						pkg.PRDetails{
							HeadSHA:  "sha2",
							CloneURL: "https://github.com/owner/repo.git",
							BaseRef:  "master",
						},
						nil,
					)
					createSender2.SendCommandReturns(nil)
					w2 := newTestWatcher(
						ghClient,
						createSender2,
						cursorPath,
						startTime,
						fakeMetrics,
						trust.NewAuthorAllowlist([]string{"bob"}),
					)
					Expect(w2.Poll(ctx)).NotTo(HaveOccurred())
					Expect(createSender2.SendCommandCallCount()).To(Equal(1))
					_, cmd := createSender2.SendCommandArgsForCall(0)
					Expect(cmd.Frontmatter["task_type"]).To(Equal("pr-review"))
					Expect(cmd.Frontmatter["assignee"]).To(Equal(""))
					Expect(cmd.Frontmatter["phase"]).To(Equal("human_review"))
					Expect(cmd.Frontmatter["status"]).To(Equal("todo"))
				},
			)
		})

		Describe("Trust check returns an error", func() {
			It(
				"skips the PR, no publish, Poll returns nil, cursor NOT advanced past failed PR",
				func() {
					fakeErr := errors.New("github rate limit")
					fakeTrust := new(mocks.Trust)
					fakeTrust.IsTrustedReturns(nil, fakeErr)
					w := newTestWatcher(
						ghClient,
						createSender,
						cursorPath,
						startTime,
						fakeMetrics,
						fakeTrust,
					)
					Expect(w.Poll(ctx)).NotTo(HaveOccurred())
					Expect(createSender.SendCommandCallCount()).To(Equal(0))
					taskIDStr := pkg.DeriveTaskID(pr.Owner, pr.Repo, pr.Number, "sha1").String()
					cursor, loadErr := pkg.LoadCursor(ctx, cursorPath, startTime)
					Expect(loadErr).NotTo(HaveOccurred())
					Expect(cursor.HeadSHAs).NotTo(HaveKey(taskIDStr))
				},
			)
		})

		Describe("PR with missing AuthorLogin (defensive)", func() {
			It("treats as untrusted and publishes human_review task", func() {
				pr.AuthorLogin = ""
				ghClient.SearchPRsReturns(pkg.SearchResult{
					PullRequests:  []pkg.PullRequest{pr},
					HasNextPage:   false,
					RateRemaining: 100,
				}, nil)
				createSender.SendCommandReturns(nil)
				w := newTestWatcher(
					ghClient,
					createSender,
					cursorPath,
					startTime,
					fakeMetrics,
					trust.NewAuthorAllowlist([]string{"alice"}),
				)
				Expect(w.Poll(ctx)).NotTo(HaveOccurred())
				Expect(createSender.SendCommandCallCount()).To(Equal(1))
				_, cmd := createSender.SendCommandArgsForCall(0)
				Expect(cmd.Frontmatter["task_type"]).To(Equal("pr-review"))
				Expect(cmd.Frontmatter["assignee"]).To(Equal(""))
				Expect(cmd.Frontmatter["phase"]).To(Equal("human_review"))
				Expect(cmd.Body).To(ContainSubstring("unknown"))
				Expect(cmd.Title).To(Equal("PR Review github - bborbe-repo - 10 - sha1 - some-pr"))
			})
		})
	})

	Describe("TaskPublisher contract", func() {
		It("calls publisher.PublishCreate with derived taskID for new (PR,SHA) pairs", func() {
			pr := pkg.PullRequest{
				Number:      42,
				Owner:       "bborbe",
				Repo:        "code-reviewer",
				Title:       "feat: new feature",
				HTMLURL:     "https://github.com/bborbe/maintainer/pull/42",
				AuthorLogin: "alice",
				IsDraft:     false,
				UpdatedAt:   libtime.DateTime(time.Date(2026, 2, 1, 0, 0, 0, 0, time.UTC)),
			}
			ghClient.SearchPRsReturns(pkg.SearchResult{
				PullRequests:  []pkg.PullRequest{pr},
				HasNextPage:   false,
				RateRemaining: 100,
			}, nil)
			ghClient.GetPRDetailsReturns(
				pkg.PRDetails{
					HeadSHA:  "abc123",
					CloneURL: "https://github.com/owner/repo.git",
					BaseRef:  "master",
				},
				nil,
			)
			createSender.SendCommandReturns(nil)

			fakePublisher := new(mocks.TaskPublisher)
			fakePublisher.PublishCreateReturns(true)

			w := pkg.NewWatcher(
				ghClient,
				fakePublisher,
				fakeMetrics,
				cursorPath,
				startTime,
				"bborbe",
				filter.TaskCreationFilters{
					filter.NewDraftFilter(),
					filter.NewBotAuthorFilter([]string{"dependabot[bot]"}),
				},
				filter.TaskCreationFilters{
					filter.NewDraftFilter(),
				},
				"",
				"",
				false,
				nil,
				trust.NewAuthorAllowlist(nil),
				newDisabledUnreviewedScanner(),
				noOpCoalescer(),
				libtime.NewCurrentDateTime(),
			)
			err := w.Poll(ctx)
			Expect(err).NotTo(HaveOccurred())
			Expect(fakePublisher.PublishCreateCallCount()).To(Equal(1))

			ctxArg, prArg, taskIDStrArg, detailsArg := fakePublisher.PublishCreateArgsForCall(0)
			Expect(ctxArg).To(Equal(ctx))
			Expect(prArg.Number).To(Equal(pr.Number))
			Expect(prArg.Owner).To(Equal(pr.Owner))
			Expect(prArg.Repo).To(Equal(pr.Repo))
			Expect(taskIDStrArg).To(Equal(
				pkg.DeriveTaskID(pr.Owner, pr.Repo, pr.Number, "abc123").String()))
			Expect(detailsArg.HeadSHA).To(Equal("abc123"))
		})
	})

	Describe("override label", func() {
		prWith := func(labels []string, author string) pkg.PullRequest {
			return pkg.PullRequest{
				Number:      7,
				Owner:       "bborbe",
				Repo:        "repo",
				Title:       "fix bug",
				HTMLURL:     "https://github.com/bborbe/repo/pull/7",
				AuthorLogin: author,
				IsDraft:     false,
				UpdatedAt:   libtime.DateTime(time.Date(2026, 2, 1, 0, 0, 0, 0, time.UTC)),
				Labels:      labels,
			}
		}
		trustAlice := trust.NewAuthorAllowlist([]string{"alice"})

		BeforeEach(func() {
			ghClient.GetPRDetailsReturns(pkg.PRDetails{
				HeadSHA:  "deadbeef",
				CloneURL: "https://github.com/bborbe/repo.git",
				BaseRef:  "master",
			}, nil)
			createSender.SendCommandReturns(nil)
		})

		It("emits a pr-override task for a trusted author carrying the label", func() {
			ghClient.SearchPRsReturns(pkg.SearchResult{
				PullRequests:  []pkg.PullRequest{prWith([]string{"override-review"}, "alice")},
				RateRemaining: 100,
			}, nil)
			w := newTestWatcherWithOverride(
				ghClient,
				createSender,
				cursorPath,
				startTime,
				fakeMetrics,
				trustAlice,
				"override-review",
			)
			Expect(w.Poll(ctx)).NotTo(HaveOccurred())
			Expect(createSender.SendCommandCallCount()).To(Equal(1))
			_, cmd := createSender.SendCommandArgsForCall(0)
			Expect(cmd.Frontmatter["task_type"]).To(Equal("pr-override"))
			Expect(cmd.Frontmatter["phase"]).To(Equal("execution"))
			Expect(cmd.Frontmatter["assignee"]).To(Equal("pr-reviewer-agent"))
			Expect(cmd.Title).To(HavePrefix("PR Override github - bborbe-repo - 7 - deadbeef"))
			Expect(cmd.Frontmatter["task_identifier"]).To(Equal(
				pkg.DeriveTaskIDOverride("bborbe", "repo", 7, "deadbeef").String()))
			// override task-id must not collide with the review task-id
			Expect(cmd.Frontmatter["task_identifier"]).NotTo(Equal(
				pkg.DeriveTaskID("bborbe", "repo", 7, "deadbeef").String()))
		})

		It("skips override for an untrusted author and falls through to review", func() {
			ghClient.SearchPRsReturns(pkg.SearchResult{
				PullRequests:  []pkg.PullRequest{prWith([]string{"override-review"}, "mallory")},
				RateRemaining: 100,
			}, nil)
			w := newTestWatcherWithOverride(
				ghClient,
				createSender,
				cursorPath,
				startTime,
				fakeMetrics,
				trustAlice,
				"override-review",
			)
			Expect(w.Poll(ctx)).NotTo(HaveOccurred())
			Expect(createSender.SendCommandCallCount()).To(Equal(1))
			_, cmd := createSender.SendCommandArgsForCall(0)
			Expect(cmd.Frontmatter["task_type"]).To(Equal("pr-review"))
			Expect(cmd.Frontmatter["phase"]).To(Equal("human_review"))
		})

		It("emits a normal review when the label is absent", func() {
			ghClient.SearchPRsReturns(pkg.SearchResult{
				PullRequests:  []pkg.PullRequest{prWith(nil, "alice")},
				RateRemaining: 100,
			}, nil)
			w := newTestWatcherWithOverride(
				ghClient,
				createSender,
				cursorPath,
				startTime,
				fakeMetrics,
				trustAlice,
				"override-review",
			)
			Expect(w.Poll(ctx)).NotTo(HaveOccurred())
			Expect(createSender.SendCommandCallCount()).To(Equal(1))
			_, cmd := createSender.SendCommandArgsForCall(0)
			Expect(cmd.Frontmatter["task_type"]).To(Equal("pr-review"))
			Expect(cmd.Frontmatter["phase"]).To(Equal("planning"))
		})

		It("ignores the label when the override path is disabled (empty config)", func() {
			ghClient.SearchPRsReturns(pkg.SearchResult{
				PullRequests:  []pkg.PullRequest{prWith([]string{"override-review"}, "alice")},
				RateRemaining: 100,
			}, nil)
			w := newTestWatcherWithOverride(
				ghClient, createSender, cursorPath, startTime, fakeMetrics, trustAlice, "")
			Expect(w.Poll(ctx)).NotTo(HaveOccurred())
			Expect(createSender.SendCommandCallCount()).To(Equal(1))
			_, cmd := createSender.SendCommandArgsForCall(0)
			Expect(cmd.Frontmatter["task_type"]).To(Equal("pr-review"))
		})

		It("does not fall through to a review when a trusted override send fails", func() {
			ghClient.SearchPRsReturns(pkg.SearchResult{
				PullRequests:  []pkg.PullRequest{prWith([]string{"override-review"}, "alice")},
				RateRemaining: 100,
			}, nil)
			createSender.SendCommandReturns(errors.New("kafka down"))
			w := newTestWatcherWithOverride(
				ghClient,
				createSender,
				cursorPath,
				startTime,
				fakeMetrics,
				trustAlice,
				"override-review",
			)
			Expect(w.Poll(ctx)).NotTo(HaveOccurred())
			// Only the (failed) override send is attempted — no review task is
			// emitted as a fallback, so a later successful override can't race a
			// review at the same head SHA.
			Expect(createSender.SendCommandCallCount()).To(Equal(1))
			_, cmd := createSender.SendCommandArgsForCall(0)
			Expect(cmd.Frontmatter["task_type"]).To(Equal("pr-override"))
		})

		It("does not re-emit the override for the same head SHA", func() {
			ghClient.SearchPRsReturns(pkg.SearchResult{
				PullRequests:  []pkg.PullRequest{prWith([]string{"override-review"}, "alice")},
				RateRemaining: 100,
			}, nil)
			w := newTestWatcherWithOverride(
				ghClient,
				createSender,
				cursorPath,
				startTime,
				fakeMetrics,
				trustAlice,
				"override-review",
			)
			Expect(w.Poll(ctx)).NotTo(HaveOccurred())
			Expect(w.Poll(ctx)).NotTo(HaveOccurred())
			Expect(createSender.SendCommandCallCount()).To(Equal(1))
		})
	})

	Describe("auto-merge label", func() {
		prWith := func(labels []string, author string) pkg.PullRequest {
			return pkg.PullRequest{
				Number:      9,
				Owner:       "bborbe",
				Repo:        "repo",
				Title:       "bump deps",
				HTMLURL:     "https://github.com/bborbe/repo/pull/9",
				AuthorLogin: author,
				IsDraft:     false,
				UpdatedAt:   libtime.DateTime(time.Date(2026, 2, 1, 0, 0, 0, 0, time.UTC)),
				Labels:      labels,
			}
		}
		trustAlice := trust.NewAuthorAllowlist([]string{"alice"})

		BeforeEach(func() {
			ghClient.GetPRDetailsReturns(pkg.PRDetails{
				HeadSHA:  "deadbeef",
				CloneURL: "https://github.com/bborbe/repo.git",
				BaseRef:  "master",
			}, nil)
			ghClient.EnableAutoMergeReturns(nil)
			createSender.SendCommandReturns(nil)
		})

		It("arms auto-merge for a trusted author carrying the label", func() {
			ghClient.SearchPRsReturns(pkg.SearchResult{
				PullRequests:  []pkg.PullRequest{prWith([]string{"auto-merge"}, "alice")},
				RateRemaining: 100,
			}, nil)
			w := newTestWatcherWithAutoMerge(
				ghClient,
				createSender,
				cursorPath,
				startTime,
				fakeMetrics,
				trustAlice,
				"auto-merge",
			)
			Expect(w.Poll(ctx)).NotTo(HaveOccurred())
			Expect(ghClient.EnableAutoMergeCallCount()).To(Equal(1))
			_, owner, repo, number := ghClient.EnableAutoMergeArgsForCall(0)
			Expect(owner).To(Equal("bborbe"))
			Expect(repo).To(Equal("repo"))
			Expect(number).To(Equal(9))
		})

		It("does not arm auto-merge for an untrusted author", func() {
			ghClient.SearchPRsReturns(pkg.SearchResult{
				PullRequests:  []pkg.PullRequest{prWith([]string{"auto-merge"}, "mallory")},
				RateRemaining: 100,
			}, nil)
			w := newTestWatcherWithAutoMerge(
				ghClient,
				createSender,
				cursorPath,
				startTime,
				fakeMetrics,
				trustAlice,
				"auto-merge",
			)
			Expect(w.Poll(ctx)).NotTo(HaveOccurred())
			Expect(ghClient.EnableAutoMergeCallCount()).To(Equal(0))
		})

		It("does not arm auto-merge without the label", func() {
			ghClient.SearchPRsReturns(pkg.SearchResult{
				PullRequests:  []pkg.PullRequest{prWith([]string{"other-label"}, "alice")},
				RateRemaining: 100,
			}, nil)
			w := newTestWatcherWithAutoMerge(
				ghClient,
				createSender,
				cursorPath,
				startTime,
				fakeMetrics,
				trustAlice,
				"auto-merge",
			)
			Expect(w.Poll(ctx)).NotTo(HaveOccurred())
			Expect(ghClient.EnableAutoMergeCallCount()).To(Equal(0))
		})

		It("ignores the label when the auto-merge path is disabled (empty config)", func() {
			ghClient.SearchPRsReturns(pkg.SearchResult{
				PullRequests:  []pkg.PullRequest{prWith([]string{"auto-merge"}, "alice")},
				RateRemaining: 100,
			}, nil)
			w := newTestWatcher(
				ghClient,
				createSender,
				cursorPath,
				startTime,
				fakeMetrics,
				trustAlice,
			)
			Expect(w.Poll(ctx)).NotTo(HaveOccurred())
			Expect(ghClient.EnableAutoMergeCallCount()).To(Equal(0))
		})

		It("still emits the review task when auto-merge is armed (side effect only)", func() {
			ghClient.SearchPRsReturns(pkg.SearchResult{
				PullRequests:  []pkg.PullRequest{prWith([]string{"auto-merge"}, "alice")},
				RateRemaining: 100,
			}, nil)
			w := newTestWatcherWithAutoMerge(
				ghClient,
				createSender,
				cursorPath,
				startTime,
				fakeMetrics,
				trustAlice,
				"auto-merge",
			)
			Expect(w.Poll(ctx)).NotTo(HaveOccurred())
			Expect(ghClient.EnableAutoMergeCallCount()).To(Equal(1))
			Expect(createSender.SendCommandCallCount()).To(Equal(1))
			_, cmd := createSender.SendCommandArgsForCall(0)
			Expect(cmd.Frontmatter["task_type"]).To(Equal("pr-review"))
		})

		It("does not arm auto-merge for a fork PR whose author is trusted", func() {
			// Production-shaped chain: the trusted-author list alone would admit
			// this PR; the same-repo leaf must narrow it.
			trustSameRepo := trust.And{
				trust.NewAuthorAllowlist([]string{"alice"}),
				trust.NewSameRepo(),
			}
			ghClient.GetPRDetailsReturns(pkg.PRDetails{
				HeadSHA:          "deadbeef",
				CloneURL:         "https://github.com/bborbe/repo.git",
				BaseRef:          "master",
				HeadRepoFullName: "forkowner/repo",
				BaseRepoFullName: "owner/repo",
			}, nil)
			ghClient.SearchPRsReturns(pkg.SearchResult{
				PullRequests:  []pkg.PullRequest{prWith([]string{"auto-merge"}, "alice")},
				RateRemaining: 100,
			}, nil)
			w := newTestWatcherWithAutoMerge(
				ghClient,
				createSender,
				cursorPath,
				startTime,
				fakeMetrics,
				trustSameRepo,
				"auto-merge",
			)
			Expect(w.Poll(ctx)).NotTo(HaveOccurred())
			Expect(ghClient.EnableAutoMergeCallCount()).To(Equal(0))
			var labels []string
			for i := 0; i < fakeMetrics.IncPRPublishedCallCount(); i++ {
				labels = append(labels, fakeMetrics.IncPRPublishedArgsForCall(i))
			}
			Expect(labels).To(ContainElement("auto_merge_skipped"))
		})

		It("arms auto-merge for a same-repo PR whose author is trusted", func() {
			trustSameRepo := trust.And{
				trust.NewAuthorAllowlist([]string{"alice"}),
				trust.NewSameRepo(),
			}
			ghClient.GetPRDetailsReturns(pkg.PRDetails{
				HeadSHA:          "deadbeef",
				CloneURL:         "https://github.com/bborbe/repo.git",
				BaseRef:          "master",
				HeadRepoFullName: "owner/repo",
				BaseRepoFullName: "owner/repo",
			}, nil)
			ghClient.SearchPRsReturns(pkg.SearchResult{
				PullRequests:  []pkg.PullRequest{prWith([]string{"auto-merge"}, "alice")},
				RateRemaining: 100,
			}, nil)
			w := newTestWatcherWithAutoMerge(
				ghClient,
				createSender,
				cursorPath,
				startTime,
				fakeMetrics,
				trustSameRepo,
				"auto-merge",
			)
			Expect(w.Poll(ctx)).NotTo(HaveOccurred())
			Expect(ghClient.EnableAutoMergeCallCount()).To(Equal(1))
		})
	})

	Describe("auto-merge escalation", func() {
		prEscalate := func(labels []string, author string) pkg.PullRequest {
			return pkg.PullRequest{
				Number:      9,
				Owner:       "bborbe",
				Repo:        "repo",
				Title:       "bump deps",
				HTMLURL:     "https://github.com/bborbe/repo/pull/9",
				AuthorLogin: author,
				IsDraft:     false,
				UpdatedAt:   libtime.DateTime(time.Date(2026, 2, 1, 0, 0, 0, 0, time.UTC)),
				Labels:      labels,
			}
		}
		trustAlice := trust.NewAuthorAllowlist([]string{"alice"})

		var (
			published []string
			escalator escalate.Escalator
		)

		BeforeEach(func() {
			published = nil
			escalator = escalate.NewEscalator(
				func(ctx context.Context, message string) error {
					published = append(published, message)
					return nil
				},
			)
			ghClient.GetPRDetailsReturns(pkg.PRDetails{
				HeadSHA:  "deadbeef",
				CloneURL: "https://github.com/bborbe/repo.git",
				BaseRef:  "master",
			}, nil)
			ghClient.EnableAutoMergeReturns(nil)
			ghClient.GetCommitStateReturns(string(pkg.CommitStateSuccess), nil)
			ghClient.ListReviewsReturns(nil, nil)
			createSender.SendCommandReturns(nil)
		})

		pollWith := func(pr pkg.PullRequest, trustDecision trust.Trust) {
			ghClient.SearchPRsReturns(pkg.SearchResult{
				PullRequests:  []pkg.PullRequest{pr},
				RateRemaining: 100,
			}, nil)
			w := newTestWatcherWithAutoMerge(
				ghClient,
				createSender,
				cursorPath,
				startTime,
				fakeMetrics,
				trustDecision,
				"auto-merge",
				pkg.WithEscalator(escalator),
			)
			Expect(w.Poll(ctx)).NotTo(HaveOccurred())
		}
		poll := func(pr pkg.PullRequest) {
			pollWith(pr, trustAlice)
		}

		It("escalates an untrusted author exactly once", func() {
			poll(prEscalate([]string{"auto-merge"}, "mallory"))
			Expect(published).To(HaveLen(1))
			Expect(published[0]).To(ContainSubstring("class=untrusted-author"))
			Expect(published[0]).To(
				ContainSubstring("https://github.com/bborbe/repo/pull/9"),
			)
		})

		It("escalates a trust-check error under its own class", func() {
			trustDown := trust.Func(
				func(ctx context.Context, pr trust.PR) (trust.Result, error) {
					return nil, errors.New("trust backend down")
				},
			)
			pollWith(prEscalate([]string{"auto-merge"}, "alice"), trustDown)
			Expect(published).To(HaveLen(1))
			Expect(published[0]).To(ContainSubstring("class=trust-check-error"))
		})

		It("keeps a CHANGES_REQUESTED verdict when the reviewer comments later", func() {
			ghClient.ListReviewsReturns([]pkg.Review{
				{
					AuthorLogin: "reviewer",
					CommitID:    "deadbeef",
					State:       pkg.ReviewStateChangesRequested,
				},
				{
					AuthorLogin: "reviewer",
					CommitID:    "deadbeef",
					State:       pkg.ReviewStateCommented,
				},
			}, nil)
			poll(prEscalate([]string{"auto-merge"}, "alice"))
			Expect(published).To(HaveLen(1))
			Expect(published[0]).To(ContainSubstring("class=review-request-changes"))
		})

		It("does not escalate when the reviewer approved after asking for changes", func() {
			ghClient.ListReviewsReturns([]pkg.Review{
				{
					AuthorLogin: "reviewer",
					CommitID:    "deadbeef",
					State:       pkg.ReviewStateChangesRequested,
				},
				{
					AuthorLogin: "reviewer",
					CommitID:    "deadbeef",
					State:       pkg.ReviewStateApproved,
				},
			}, nil)
			poll(prEscalate([]string{"auto-merge"}, "alice"))
			Expect(published).To(BeEmpty())
		})

		It("escalates an arming error", func() {
			ghClient.EnableAutoMergeReturns(errors.New("boom"))
			poll(prEscalate([]string{"auto-merge"}, "alice"))
			Expect(published).To(HaveLen(1))
			Expect(published[0]).To(ContainSubstring("class=enable-auto-merge-error"))
		})

		It("does not escalate a PR that is already clean", func() {
			ghClient.EnableAutoMergeReturns(
				errors.New("UNPROCESSABLE Pull request is in clean status"),
			)
			poll(prEscalate([]string{"auto-merge"}, "alice"))
			Expect(published).To(BeEmpty())
		})

		It("emits zero escalations for a healthy PR (negative control)", func() {
			poll(prEscalate([]string{"auto-merge"}, "alice"))
			Expect(published).To(BeEmpty())
		})

		It("escalates a PR whose checks stay non-green for the pinned cycles", func() {
			ghClient.GetCommitStateReturns("pending", nil)

			poll(prEscalate([]string{"auto-merge"}, "alice"))
			Expect(published).To(BeEmpty())

			poll(prEscalate([]string{"auto-merge"}, "alice"))
			Expect(published).To(HaveLen(1))
			Expect(published[0]).To(ContainSubstring("class=checks-not-green"))
		})

		It("escalates a CHANGES_REQUESTED review on the current head SHA", func() {
			ghClient.ListReviewsReturns([]pkg.Review{
				{
					AuthorLogin: "reviewer",
					CommitID:    "deadbeef",
					State:       pkg.ReviewStateChangesRequested,
				},
			}, nil)
			poll(prEscalate([]string{"auto-merge"}, "alice"))
			Expect(published).To(HaveLen(1))
			Expect(published[0]).To(ContainSubstring("class=review-request-changes"))
		})

		It("escalates a CHANGES_REQUESTED review left on an older commit", func() {
			// GitHub keeps that verdict blocking until the same reviewer
			// approves or the review is dismissed, so the PR is genuinely held.
			ghClient.ListReviewsReturns([]pkg.Review{
				{
					AuthorLogin: "reviewer",
					CommitID:    "oldsha",
					State:       pkg.ReviewStateChangesRequested,
				},
			}, nil)
			poll(prEscalate([]string{"auto-merge"}, "alice"))
			Expect(published).To(HaveLen(1))
			Expect(published[0]).To(ContainSubstring("class=review-request-changes"))
		})
	})

	Describe("stale branch update", func() {
		prStale := func(labels []string, author string) pkg.PullRequest {
			return pkg.PullRequest{
				Number:      9,
				Owner:       "bborbe",
				Repo:        "repo",
				Title:       "bump deps",
				HTMLURL:     "https://github.com/bborbe/repo/pull/9",
				AuthorLogin: author,
				IsDraft:     false,
				UpdatedAt:   libtime.DateTime(time.Date(2026, 2, 1, 0, 0, 0, 0, time.UTC)),
				Labels:      labels,
			}
		}
		trustAlice := trust.NewAuthorAllowlist([]string{"alice"})

		// detailsWithState primes the merge state the watcher reads via
		// GetPRDetails. The watcher never calls the Search API for it.
		detailsWithState := func(state pkg.MergeState) {
			ghClient.GetPRDetailsReturns(pkg.PRDetails{
				HeadSHA:        "deadbeef",
				CloneURL:       "https://github.com/bborbe/repo.git",
				BaseRef:        "master",
				MergeableState: state,
			}, nil)
		}
		// metricLabels returns every IncPRPublished label recorded this poll.
		// Collected rather than indexed: the review path also increments, so a
		// fixed index would be brittle.
		metricLabels := func() []string {
			labels := make([]string, 0, fakeMetrics.IncPRPublishedCallCount())
			for i := 0; i < fakeMetrics.IncPRPublishedCallCount(); i++ {
				labels = append(labels, fakeMetrics.IncPRPublishedArgsForCall(i))
			}
			return labels
		}
		pollWithState := func(state pkg.MergeState, labels []string, author string) pkg.Watcher {
			detailsWithState(state)
			ghClient.SearchPRsReturns(pkg.SearchResult{
				PullRequests:  []pkg.PullRequest{prStale(labels, author)},
				RateRemaining: 100,
			}, nil)
			return newTestWatcherWithAutoMerge(
				ghClient,
				createSender,
				cursorPath,
				startTime,
				fakeMetrics,
				trustAlice,
				"auto-merge",
			)
		}

		BeforeEach(func() {
			ghClient.EnableAutoMergeReturns(nil)
			ghClient.UpdateBranchReturns(nil)
			createSender.SendCommandReturns(nil)
		})

		It("updates the branch for a trusted author carrying the label when behind", func() {
			w := pollWithState("behind", []string{"auto-merge"}, "alice")
			Expect(w.Poll(ctx)).NotTo(HaveOccurred())
			Expect(ghClient.UpdateBranchCallCount()).To(Equal(1))
			_, owner, repo, number := ghClient.UpdateBranchArgsForCall(0)
			Expect(owner).To(Equal("bborbe"))
			Expect(repo).To(Equal("repo"))
			Expect(number).To(Equal(9))
			Expect(metricLabels()).To(ContainElement("update_branch"))
		})

		It("attempts the update when dirty, since mergeability is computed lazily", func() {
			w := pollWithState("dirty", []string{"auto-merge"}, "alice")
			Expect(w.Poll(ctx)).NotTo(HaveOccurred())
			Expect(ghClient.UpdateBranchCallCount()).To(Equal(1))
		})

		It("does not update an already-clean branch", func() {
			w := pollWithState("clean", []string{"auto-merge"}, "alice")
			Expect(w.Poll(ctx)).NotTo(HaveOccurred())
			Expect(ghClient.UpdateBranchCallCount()).To(Equal(0))
		})

		It("does not update an unknown merge state, which would fire every poll", func() {
			w := pollWithState("unknown", []string{"auto-merge"}, "alice")
			Expect(w.Poll(ctx)).NotTo(HaveOccurred())
			Expect(ghClient.UpdateBranchCallCount()).To(Equal(0))
		})

		It("does not update a stale branch for an untrusted author", func() {
			w := pollWithState("behind", []string{"auto-merge"}, "mallory")
			Expect(w.Poll(ctx)).NotTo(HaveOccurred())
			Expect(ghClient.UpdateBranchCallCount()).To(Equal(0))
			Expect(metricLabels()).To(ContainElement("update_branch_skipped"))
		})

		It("does not update a stale branch without the label", func() {
			w := pollWithState("behind", []string{"other-label"}, "alice")
			Expect(w.Poll(ctx)).NotTo(HaveOccurred())
			Expect(ghClient.UpdateBranchCallCount()).To(Equal(0))
		})

		It("ignores a stale branch when the auto-merge path is disabled", func() {
			detailsWithState("behind")
			ghClient.SearchPRsReturns(pkg.SearchResult{
				PullRequests:  []pkg.PullRequest{prStale([]string{"auto-merge"}, "alice")},
				RateRemaining: 100,
			}, nil)
			w := newTestWatcher(
				ghClient,
				createSender,
				cursorPath,
				startTime,
				fakeMetrics,
				trustAlice,
			)
			Expect(w.Poll(ctx)).NotTo(HaveOccurred())
			Expect(ghClient.UpdateBranchCallCount()).To(Equal(0))
		})

		It("does not fail the poll when the update conflicts (422)", func() {
			detailsWithState("dirty")
			ghClient.UpdateBranchReturns(errors.New("422 merge conflict"))
			ghClient.SearchPRsReturns(pkg.SearchResult{
				PullRequests:  []pkg.PullRequest{prStale([]string{"auto-merge"}, "alice")},
				RateRemaining: 100,
			}, nil)
			w := newTestWatcherWithAutoMerge(
				ghClient,
				createSender,
				cursorPath,
				startTime,
				fakeMetrics,
				trustAlice,
				"auto-merge",
			)
			Expect(w.Poll(ctx)).NotTo(HaveOccurred())
			Expect(metricLabels()).To(ContainElement("update_branch_failed"))
		})

		It("still emits the review task when the branch was updated (side effect only)", func() {
			w := pollWithState("behind", []string{"auto-merge"}, "alice")
			Expect(w.Poll(ctx)).NotTo(HaveOccurred())
			Expect(ghClient.UpdateBranchCallCount()).To(Equal(1))
			Expect(createSender.SendCommandCallCount()).To(Equal(1))
			_, cmd := createSender.SendCommandArgsForCall(0)
			Expect(cmd.Frontmatter["task_type"]).To(Equal("pr-review"))
		})
	})

	Describe("labeled side-effect pass", func() {
		// The main poll window is `updated:>=cursor` against a cursor that only
		// ever advances, so a PR that stops being updated — which is what a
		// stale branch IS — leaves that window permanently. These specs pin the
		// pass that keeps such PRs reachable for the side effects.
		prLabeled := func(repo string, labels []string) pkg.PullRequest {
			return pkg.PullRequest{
				Number:      9,
				Owner:       "bborbe",
				Repo:        repo,
				Title:       "bump deps",
				HTMLURL:     "https://github.com/bborbe/" + repo + "/pull/9",
				AuthorLogin: "alice",
				IsDraft:     false,
				UpdatedAt:   libtime.DateTime(time.Date(2026, 2, 1, 0, 0, 0, 0, time.UTC)),
				Labels:      labels,
			}
		}
		trustAlice := trust.NewAuthorAllowlist([]string{"alice"})
		labeledResult := func(pr pkg.PullRequest) pkg.SearchResult {
			return pkg.SearchResult{PullRequests: []pkg.PullRequest{pr}, RateRemaining: 100}
		}
		// pollWithSideEffectFilter builds a watcher with an explicit
		// side-effect filter, so the repo-allowlist gate can be exercised.
		pollWithSideEffectFilter := func(f filter.TaskCreationFilter) pkg.Watcher {
			publisher := pkg.NewTaskPublisher(
				createSender,
				trustAlice,
				fakeMetrics,
				pkg.TaskConfig{
					Stage:       "dev",
					MaxSlugLen:  pkg.DefaultMaxSlugLen,
					MaxTitleLen: pkg.DefaultMaxTitleLen,
				},
				ghClient,
			)
			return pkg.NewWatcher(
				ghClient,
				publisher,
				fakeMetrics,
				cursorPath,
				startTime,
				"bborbe",
				filter.TaskCreationFilters{filter.NewDraftFilter()},
				f,
				"",
				"auto-merge",
				false,
				nil,
				trustAlice,
				newDisabledUnreviewedScanner(),
				noOpCoalescer(),
				libtime.NewCurrentDateTime(),
			)
		}

		BeforeEach(func() {
			ghClient.EnableAutoMergeReturns(nil)
			ghClient.UpdateBranchReturns(nil)
			ghClient.GetPRDetailsReturns(pkg.PRDetails{
				HeadSHA:        "deadbeef",
				CloneURL:       "https://github.com/bborbe/repo.git",
				BaseRef:        "master",
				MergeableState: pkg.MergeStateBehind,
			}, nil)
			// Main window returns nothing: the cursor has advanced past this PR.
			ghClient.SearchPRsReturns(pkg.SearchResult{RateRemaining: 100}, nil)
		})

		It("updates a labeled PR the cursor window no longer returns", func() {
			ghClient.SearchLabeledPRsReturns(labeledResult(
				prLabeled("repo", []string{"auto-merge"}),
			), nil)
			w := newTestWatcherWithAutoMerge(
				ghClient,
				createSender,
				cursorPath,
				startTime,
				fakeMetrics,
				trustAlice,
				"auto-merge",
			)
			Expect(w.Poll(ctx)).NotTo(HaveOccurred())
			Expect(ghClient.UpdateBranchCallCount()).To(Equal(1))
		})

		It("does not repeat side effects for a PR the main loop already handled", func() {
			pr := prLabeled("repo", []string{"auto-merge"})
			ghClient.SearchPRsReturns(labeledResult(pr), nil)
			ghClient.SearchLabeledPRsReturns(labeledResult(pr), nil)
			w := newTestWatcherWithAutoMerge(
				ghClient,
				createSender,
				cursorPath,
				startTime,
				fakeMetrics,
				trustAlice,
				"auto-merge",
			)
			Expect(w.Poll(ctx)).NotTo(HaveOccurred())
			Expect(ghClient.UpdateBranchCallCount()).To(Equal(1))
		})

		It("does not query labeled PRs when the auto-merge label is disabled", func() {
			w := newTestWatcherWithAutoMerge(
				ghClient, createSender, cursorPath, startTime, fakeMetrics, trustAlice, "",
			)
			Expect(w.Poll(ctx)).NotTo(HaveOccurred())
			Expect(ghClient.SearchLabeledPRsCallCount()).To(Equal(0))
		})

		It("continues the poll when the labeled search fails", func() {
			ghClient.SearchLabeledPRsReturns(pkg.SearchResult{}, errors.New("boom"))
			w := newTestWatcherWithAutoMerge(
				ghClient,
				createSender,
				cursorPath,
				startTime,
				fakeMetrics,
				trustAlice,
				"auto-merge",
			)
			Expect(w.Poll(ctx)).NotTo(HaveOccurred())
			Expect(ghClient.UpdateBranchCallCount()).To(Equal(0))
		})

		It("skips a labeled PR in a repo outside the side-effect allowlist", func() {
			ghClient.SearchLabeledPRsReturns(labeledResult(
				prLabeled("other-repo", []string{"auto-merge"}),
			), nil)
			w := pollWithSideEffectFilter(filter.TaskCreationFilters{
				filter.NewDraftFilter(),
				filter.NewRepoAllowlistFilter([]string{"github.com/bborbe/repo"}),
			})
			Expect(w.Poll(ctx)).NotTo(HaveOccurred())
			Expect(ghClient.UpdateBranchCallCount()).To(Equal(0))
		})

		It("still reaches a labeled PR in an allowlisted repo", func() {
			ghClient.SearchLabeledPRsReturns(labeledResult(
				prLabeled("repo", []string{"auto-merge"}),
			), nil)
			w := pollWithSideEffectFilter(filter.TaskCreationFilters{
				filter.NewDraftFilter(),
				filter.NewRepoAllowlistFilter([]string{"github.com/bborbe/repo"}),
			})
			Expect(w.Poll(ctx)).NotTo(HaveOccurred())
			Expect(ghClient.UpdateBranchCallCount()).To(Equal(1))
		})
	})

	Describe("update-go abort-and-reemit", func() {
		prDepBump := func(author string) pkg.PullRequest {
			return pkg.PullRequest{
				Number:      7,
				Owner:       "bborbe",
				Repo:        "repo",
				Title:       "update go module dependencies",
				HTMLURL:     "https://github.com/bborbe/repo/pull/7",
				AuthorLogin: author,
				IsDraft:     false,
				UpdatedAt:   libtime.DateTime(time.Date(2026, 2, 1, 0, 0, 0, 0, time.UTC)),
				Labels:      []string{"auto-merge"},
			}
		}
		trustUpdater := trust.NewAuthorAllowlist([]string{"alice", "ben-s-go-updater[bot]"})

		detailsFor := func(headRef, state string) {
			ghClient.GetPRDetailsReturns(pkg.PRDetails{
				HeadSHA:        "deadbeef",
				CloneURL:       "https://github.com/bborbe/repo.git",
				BaseRef:        "master",
				HeadRef:        headRef,
				MergeableState: pkg.MergeState(state),
			}, nil)
		}
		metricLabels := func() []string {
			labels := make([]string, 0, fakeMetrics.IncPRPublishedCallCount())
			for i := 0; i < fakeMetrics.IncPRPublishedCallCount(); i++ {
				labels = append(labels, fakeMetrics.IncPRPublishedArgsForCall(i))
			}
			return labels
		}
		pollWith := func(headRef, state, author string) pkg.Watcher {
			detailsFor(headRef, state)
			ghClient.SearchPRsReturns(pkg.SearchResult{
				PullRequests:  []pkg.PullRequest{prDepBump(author)},
				RateRemaining: 100,
			}, nil)
			return newTestWatcherWithAutoMerge(
				ghClient,
				createSender,
				cursorPath,
				startTime,
				fakeMetrics,
				trustUpdater,
				"auto-merge",
			)
		}

		BeforeEach(func() {
			ghClient.EnableAutoMergeReturns(nil)
			ghClient.UpdateBranchReturns(nil)
			ghClient.ClosePRReturns(nil)
			createSender.SendCommandReturns(nil)
		})

		It("closes a dirty dep-bump PR from a bot author", func() {
			w := pollWith("fix/update-go-abc1234", "dirty", "ben-s-go-updater[bot]")
			Expect(w.Poll(ctx)).NotTo(HaveOccurred())
			Expect(ghClient.ClosePRCallCount()).To(Equal(1))
			_, owner, repo, number, comment := ghClient.ClosePRArgsForCall(0)
			Expect(owner).To(Equal("bborbe"))
			Expect(repo).To(Equal("repo"))
			Expect(number).To(Equal(7))
			Expect(comment).To(ContainSubstring("superseded"))
			Expect(metricLabels()).To(ContainElement("dep_bump_superseded"))
			// A closed PR has nothing left to review or override. Continuing
			// past the close published a mechanical override for a PR the
			// watcher had just retired — bborbe/agent-pi#36 logged the close at
			// 17:29:48 and the override at 17:29:50, an APPROVE against a PR
			// that could never merge.
			Expect(createSender.SendCommandCallCount()).To(Equal(0),
				"no task may be published for a PR this poll just closed")
		})

		It("never closes a human-authored PR, however its branch is named", func() {
			w := pollWith("fix/update-go-abc1234", "dirty", "alice")
			Expect(w.Poll(ctx)).NotTo(HaveOccurred())
			Expect(ghClient.ClosePRCallCount()).To(Equal(0))
		})

		It("does not close a behind dep-bump PR — that is update-branch's case", func() {
			w := pollWith("fix/update-go-abc1234", "behind", "ben-s-go-updater[bot]")
			Expect(w.Poll(ctx)).NotTo(HaveOccurred())
			Expect(ghClient.ClosePRCallCount()).To(Equal(0))
			Expect(ghClient.UpdateBranchCallCount()).To(Equal(1))
		})

		It("does not close a dirty PR that is not a dep bump", func() {
			w := pollWith("feature/something", "dirty", "ben-s-go-updater[bot]")
			Expect(w.Poll(ctx)).NotTo(HaveOccurred())
			Expect(ghClient.ClosePRCallCount()).To(Equal(0))
		})

		It("does not close a dep-bump PR from an untrusted author", func() {
			detailsFor("fix/update-go-abc1234", "dirty")
			ghClient.SearchPRsReturns(pkg.SearchResult{
				PullRequests:  []pkg.PullRequest{prDepBump("ben-s-go-updater-dev[bot]")},
				RateRemaining: 100,
			}, nil)
			w := newTestWatcherWithAutoMerge(
				ghClient,
				createSender,
				cursorPath,
				startTime,
				fakeMetrics,
				trustUpdater,
				"auto-merge",
			)
			Expect(w.Poll(ctx)).NotTo(HaveOccurred())
			Expect(ghClient.ClosePRCallCount()).To(Equal(0))
			Expect(metricLabels()).To(ContainElement("dep_bump_skipped"))
		})

		It("does not attempt update-branch on a dirty dep-bump PR", func() {
			w := pollWith("fix/update-go-abc1234", "dirty", "ben-s-go-updater[bot]")
			Expect(w.Poll(ctx)).NotTo(HaveOccurred())
			Expect(ghClient.UpdateBranchCallCount()).To(Equal(0))
		})

		It("does not fail the poll when the close errors", func() {
			ghClient.ClosePRReturns(errors.New("403 forbidden"))
			w := pollWith("fix/update-go-abc1234", "dirty", "ben-s-go-updater[bot]")
			Expect(w.Poll(ctx)).NotTo(HaveOccurred())
			Expect(metricLabels()).To(ContainElement("error"))
		})
	})

	Describe("trivial auto-merge label", func() {
		prTrivial := func() pkg.PullRequest {
			return pkg.PullRequest{
				Number:      10,
				Owner:       "bborbe",
				Repo:        "repo",
				Title:       "bump deps",
				HTMLURL:     "https://github.com/bborbe/repo/pull/10",
				AuthorLogin: "alice",
				IsDraft:     false,
				UpdatedAt:   libtime.DateTime(time.Date(2026, 2, 1, 0, 0, 0, 0, time.UTC)),
			}
		}
		trustAlice := trust.NewAuthorAllowlist([]string{"alice"})
		optedIn := maintainerconfig.MaintainerConfig{
			AutoMerge: maintainerconfig.AutoMergeConfig{Trivial: true},
		}
		notOptedIn := maintainerconfig.MaintainerConfig{}
		mechanical := []pkg.PRFile{
			{
				Filename: "go.mod",
				Patch:    "--- a/go.mod\n+++ b/go.mod\n@@ -1,3 +1,3 @@\n-\tgo 1.26.5\n+\tgo 1.26.6\n",
			},
		}
		nonMechanical := []pkg.PRFile{
			{
				Filename: "pkg/watcher.go",
				Patch:    "--- a/pkg/watcher.go\n+++ b/pkg/watcher.go\n@@ -1,3 +1,3 @@\n-package pkg\n+package pkg2\n",
			},
		}

		BeforeEach(func() {
			ghClient.GetPRDetailsReturns(pkg.PRDetails{
				HeadSHA:  "deadbeef",
				CloneURL: "https://github.com/bborbe/repo.git",
				BaseRef:  "master",
			}, nil)
			ghClient.EnableAutoMergeReturns(nil)
			ghClient.AddLabelReturns(nil)
			createSender.SendCommandReturns(nil)
		})

		It("applies the auto-merge label to a mechanically trivial PR on an opted-in repo", func() {
			ghClient.SearchPRsReturns(pkg.SearchResult{
				PullRequests:  []pkg.PullRequest{prTrivial()},
				RateRemaining: 100,
			}, nil)
			ghClient.GetMaintainerConfigReturns(optedIn, nil)
			ghClient.ListPRFilesReturns(mechanical, nil)

			w := newTestWatcherWithTrivialAutoMerge(
				ghClient,
				createSender,
				cursorPath,
				startTime,
				fakeMetrics,
				trustAlice,
				"auto-merge",
			)
			Expect(w.Poll(ctx)).NotTo(HaveOccurred())

			Expect(ghClient.AddLabelCallCount()).To(Equal(1))
			_, owner, repo, number, label := ghClient.AddLabelArgsForCall(0)
			Expect(owner).To(Equal("bborbe"))
			Expect(repo).To(Equal("repo"))
			Expect(number).To(Equal(10))
			Expect(label).To(Equal("auto-merge"))
			// the freshly-applied label feeds arming this poll: EnableAutoMerge runs
			Expect(ghClient.EnableAutoMergeCallCount()).To(Equal(1))
		})

		It("does not apply the label when the repo is not opted in", func() {
			ghClient.SearchPRsReturns(pkg.SearchResult{
				PullRequests:  []pkg.PullRequest{prTrivial()},
				RateRemaining: 100,
			}, nil)
			ghClient.GetMaintainerConfigReturns(notOptedIn, nil)
			ghClient.ListPRFilesReturns(mechanical, nil)

			w := newTestWatcherWithTrivialAutoMerge(
				ghClient,
				createSender,
				cursorPath,
				startTime,
				fakeMetrics,
				trustAlice,
				"auto-merge",
			)
			Expect(w.Poll(ctx)).NotTo(HaveOccurred())

			Expect(ghClient.AddLabelCallCount()).To(Equal(0))
			Expect(ghClient.EnableAutoMergeCallCount()).To(Equal(0))
		})

		It("does not apply the label to a non-trivial PR even when opted in", func() {
			ghClient.SearchPRsReturns(pkg.SearchResult{
				PullRequests:  []pkg.PullRequest{prTrivial()},
				RateRemaining: 100,
			}, nil)
			ghClient.GetMaintainerConfigReturns(optedIn, nil)
			ghClient.ListPRFilesReturns(nonMechanical, nil)

			w := newTestWatcherWithTrivialAutoMerge(
				ghClient,
				createSender,
				cursorPath,
				startTime,
				fakeMetrics,
				trustAlice,
				"auto-merge",
			)
			Expect(w.Poll(ctx)).NotTo(HaveOccurred())

			Expect(ghClient.AddLabelCallCount()).To(Equal(0))
		})

		It("does not apply the label when the trivial flow is disabled", func() {
			ghClient.SearchPRsReturns(pkg.SearchResult{
				PullRequests:  []pkg.PullRequest{prTrivial()},
				RateRemaining: 100,
			}, nil)
			ghClient.GetMaintainerConfigReturns(optedIn, nil)
			ghClient.ListPRFilesReturns(mechanical, nil)

			w := newTestWatcherWithAutoMerge(
				ghClient,
				createSender,
				cursorPath,
				startTime,
				fakeMetrics,
				trustAlice,
				"auto-merge",
			)
			Expect(w.Poll(ctx)).NotTo(HaveOccurred())

			Expect(ghClient.AddLabelCallCount()).To(Equal(0))
		})
	})

	Describe("Mechanical override for trivial bot bumps", func() {
		prBot := func() pkg.PullRequest {
			return pkg.PullRequest{
				Number:      10,
				Owner:       "bborbe",
				Repo:        "repo",
				Title:       "bump deps",
				HTMLURL:     "https://github.com/bborbe/repo/pull/10",
				AuthorLogin: "ben-s-go-updater-dev[bot]",
				IsDraft:     false,
				UpdatedAt:   libtime.DateTime(time.Date(2026, 2, 1, 0, 0, 0, 0, time.UTC)),
			}
		}
		trustBot := trust.NewAuthorAllowlist([]string{"ben-s-go-updater-dev[bot]"})
		optedIn := maintainerconfig.MaintainerConfig{
			AutoMerge:  maintainerconfig.AutoMergeConfig{Trivial: true},
			PrReviewer: maintainerconfig.PrReviewerConfig{AutoApprove: true},
		}
		mechanical := []pkg.PRFile{
			{
				Filename: "go.mod",
				Patch:    "--- a/go.mod\n+++ b/go.mod\n@@ -1,3 +1,3 @@\n-\tgo 1.26.5\n+\tgo 1.26.6\n",
			},
		}
		nonMechanical := []pkg.PRFile{
			{
				Filename: "pkg/watcher.go",
				Patch:    "--- a/pkg/watcher.go\n+++ b/pkg/watcher.go\n@@ -1,3 +1,3 @@\n-package pkg\n+package pkg2\n",
			},
		}
		mechanicalAuthors := []string{"ben-s-go-updater-dev[bot]"}

		newWatcher := func(
			authors []string,
			trustDecision trust.Trust,
		) pkg.Watcher {
			return newTestWatcherWithMechanicalOverride(
				ghClient,
				createSender,
				cursorPath,
				startTime,
				fakeMetrics,
				trustDecision,
				"auto-merge",
				authors,
				"",
			)
		}
		pollWith := func(pr pkg.PullRequest, authors []string, trustDecision trust.Trust) {
			ghClient.SearchPRsReturns(pkg.SearchResult{
				PullRequests:  []pkg.PullRequest{pr},
				RateRemaining: 100,
			}, nil)
			Expect(newWatcher(authors, trustDecision).Poll(ctx)).NotTo(HaveOccurred())
		}
		expectReviewOnly := func() {
			Expect(createSender.SendCommandCallCount()).To(Equal(1))
			_, cmd := createSender.SendCommandArgsForCall(0)
			Expect(cmd.Frontmatter["task_type"]).To(Equal("pr-review"))
		}

		BeforeEach(func() {
			ghClient.GetPRDetailsReturns(pkg.PRDetails{
				HeadSHA:  "deadbeef",
				CloneURL: "https://github.com/bborbe/repo.git",
				BaseRef:  "master",
			}, nil)
			ghClient.GetMaintainerConfigReturns(optedIn, nil)
			ghClient.ListPRFilesReturns(mechanical, nil)
			createSender.SendCommandReturns(nil)
		})

		It("non-trivial files -> review only", func() {
			ghClient.ListPRFilesReturns(nonMechanical, nil)
			pollWith(prBot(), mechanicalAuthors, trustBot)

			expectReviewOnly()
			// One read by the mechanical gate, one by the review path's
			// mention-mode check.
			Expect(ghClient.GetMaintainerConfigCallCount()).To(Equal(2))
			Expect(ghClient.ListPRFilesCallCount()).To(Equal(1))
		})

		It("author not on mechanical list -> review only", func() {
			pollWith(prBot(), []string{"someone-else[bot]"}, trustBot)

			expectReviewOnly()
			// The mechanical gate stopped before its config read; the single
			// read is the review path's mention-mode check.
			Expect(ghClient.GetMaintainerConfigCallCount()).To(Equal(1))
			Expect(ghClient.ListPRFilesCallCount()).To(Equal(0))
		})

		It("author not trusted -> review only", func() {
			pollWith(prBot(), mechanicalAuthors, trust.NewAuthorAllowlist([]string{"alice"}))

			Expect(createSender.SendCommandCallCount()).To(Equal(1))
			_, cmd := createSender.SendCommandArgsForCall(0)
			Expect(cmd.Frontmatter["task_type"]).To(Equal("pr-review"))
			Expect(cmd.Frontmatter["phase"]).To(Equal("human_review"))
			// The mechanical gate stopped before its config read; the single
			// read is the review path's mention-mode check.
			Expect(ghClient.GetMaintainerConfigCallCount()).To(Equal(1))
		})

		It("author case differs -> review only", func() {
			pr := prBot()
			pr.AuthorLogin = "Ben-S-Go-Updater-Dev[bot]"
			pollWith(
				pr,
				[]string{"ben-s-go-updater-dev[bot]"},
				trust.NewAuthorAllowlist([]string{"Ben-S-Go-Updater-Dev[bot]"}),
			)

			expectReviewOnly()
			// The mechanical gate stopped before its config read; the single
			// read is the review path's mention-mode check.
			Expect(ghClient.GetMaintainerConfigCallCount()).To(Equal(1))
		})

		It("autoMerge.trivial false -> review only", func() {
			ghClient.GetMaintainerConfigReturns(maintainerconfig.MaintainerConfig{
				PrReviewer: maintainerconfig.PrReviewerConfig{AutoApprove: true},
			}, nil)
			pollWith(prBot(), mechanicalAuthors, trustBot)

			expectReviewOnly()
			Expect(ghClient.ListPRFilesCallCount()).To(Equal(0))
		})

		It("prReviewer.autoApprove false -> review only", func() {
			ghClient.GetMaintainerConfigReturns(maintainerconfig.MaintainerConfig{
				AutoMerge: maintainerconfig.AutoMergeConfig{Trivial: true},
			}, nil)
			pollWith(prBot(), mechanicalAuthors, trustBot)

			expectReviewOnly()
			Expect(ghClient.ListPRFilesCallCount()).To(Equal(0))
		})

		It("draft -> no publication", func() {
			pr := prBot()
			pr.IsDraft = true
			pollWith(pr, mechanicalAuthors, trustBot)

			Expect(createSender.SendCommandCallCount()).To(Equal(0))
		})

		// Mention mode withholds the LLM review only. The mechanical override is
		// a separate opt-in and involves no reviewer, so it still approves.
		It("mention-mode repo, qualifying bump -> override still published", func() {
			mentionOptedIn := optedIn
			mentionOptedIn.PrReviewer.TriggerMode = maintainerconfig.MentionTriggerMode
			ghClient.GetMaintainerConfigReturns(mentionOptedIn, nil)
			pollWith(prBot(), mechanicalAuthors, trustBot)

			Expect(createSender.SendCommandCallCount()).To(Equal(1))
			_, cmd := createSender.SendCommandArgsForCall(0)
			Expect(cmd.Frontmatter["task_type"]).To(Equal("pr-override"))
		})

		It("mention-mode repo, non-trivial bump -> neither override nor review", func() {
			mentionOptedIn := optedIn
			mentionOptedIn.PrReviewer.TriggerMode = maintainerconfig.MentionTriggerMode
			ghClient.GetMaintainerConfigReturns(mentionOptedIn, nil)
			ghClient.ListPRFilesReturns(nonMechanical, nil)
			pollWith(prBot(), mechanicalAuthors, trustBot)

			Expect(createSender.SendCommandCallCount()).To(Equal(0))
		})

		// A gate that cannot be evaluated is NOT a rejection. Publishing a
		// review here would write a review-task cursor entry, and that entry
		// blocks the override for this SHA permanently — so one transient read
		// failure would cost a full LLM review forever. Observed 2026-10-25 on
		// bborbe/errors#22: reviewed 2 minutes after creation, never overridden,
		// then merged on that review.
		It("config read fails -> no publication, retried next poll", func() {
			ghClient.GetMaintainerConfigReturns(
				maintainerconfig.MaintainerConfig{},
				errors.New("boom"),
			)
			pollWith(prBot(), mechanicalAuthors, trustBot)

			Expect(createSender.SendCommandCallCount()).To(Equal(0))
			Expect(ghClient.ListPRFilesCallCount()).To(Equal(0))
		})

		It("file listing fails -> no publication, retried next poll", func() {
			ghClient.ListPRFilesReturns(nil, errors.New("boom"))
			pollWith(prBot(), mechanicalAuthors, trustBot)

			Expect(createSender.SendCommandCallCount()).To(Equal(0))
			Expect(ghClient.ListPRFilesCallCount()).To(Equal(1))
		})

		// A deferral writes no cursor entry, so the search window is the only thing
		// that can bring the PR back — and the window is `updated:>=cursor`. Another
		// PR updated later in the same batch would otherwise push the cursor past
		// the deferred PR, and it would never be fetched again: no review, no
		// override, permanently, because the unreviewed scanner that would
		// otherwise notice is off unless REVIEWER_BOT_LOGINS is configured.
		It("deferral holds the cursor at the deferred PR", func() {
			deferred := prBot() // bot author, updatedAt 2026-02-01T00:00:00Z
			later := prBot()
			later.Number = 11
			later.AuthorLogin = "alice" // not on the override list -> gets a review
			later.UpdatedAt = libtime.DateTime(time.Date(2026, 2, 1, 0, 5, 0, 0, time.UTC))

			ghClient.GetMaintainerConfigReturns(
				maintainerconfig.MaintainerConfig{},
				errors.New("boom"),
			)
			ghClient.SearchPRsReturns(pkg.SearchResult{
				PullRequests:  []pkg.PullRequest{deferred, later},
				RateRemaining: 100,
			}, nil)
			Expect(newWatcher(mechanicalAuthors, trustBot).Poll(ctx)).NotTo(HaveOccurred())

			// alice's PR is reviewed; the bot PR is deferred, not reviewed.
			Expect(createSender.SendCommandCallCount()).To(Equal(1))
			_, cmd := createSender.SendCommandArgsForCall(0)
			Expect(cmd.Frontmatter["task_type"]).To(Equal("pr-review"))

			cursor, err := pkg.LoadCursor(ctx, cursorPath, startTime)
			Expect(err).NotTo(HaveOccurred())
			// Without the clamp this would be 00:05 — alice's PR — and the deferred
			// bot PR would be outside every future search window.
			Expect(cursor.LastUpdatedAt).To(Equal(deferred.UpdatedAt))
			Expect(cursor.Deferrals).To(HaveLen(1))
		})

		It("deferred PR is retried on the next poll and then overridden", func() {
			pr := prBot()

			ghClient.GetMaintainerConfigReturns(
				maintainerconfig.MaintainerConfig{},
				errors.New("boom"),
			)
			pollWith(pr, mechanicalAuthors, trustBot)
			Expect(createSender.SendCommandCallCount()).To(Equal(0))

			ghClient.GetMaintainerConfigReturns(optedIn, nil)
			ghClient.ListPRFilesReturns(mechanical, nil)
			pollWith(pr, mechanicalAuthors, trustBot)

			Expect(createSender.SendCommandCallCount()).To(Equal(1))
			_, cmd := createSender.SendCommandArgsForCall(0)
			Expect(cmd.Frontmatter["task_type"]).To(Equal("pr-override"))
		})

		// Deferring is only safe because the cursor is held back, and holding it
		// back re-fetches everything newer on every poll. So the retry is bounded:
		// past the cap the PR takes the review the pre-change code always gave it,
		// rather than being starved indefinitely by a gate that never becomes
		// readable (a revoked token, a changed permission).
		It("gate unreadable past the attempt cap -> review, not starvation", func() {
			pr := prBot()
			ghClient.GetMaintainerConfigReturns(
				maintainerconfig.MaintainerConfig{},
				errors.New("boom"),
			)
			// maxDeferralAttempts is 3; the fourth poll exhausts the budget.
			for i := 0; i < 4; i++ {
				pollWith(pr, mechanicalAuthors, trustBot)
			}

			Expect(createSender.SendCommandCallCount()).To(Equal(1))
			_, cmd := createSender.SendCommandArgsForCall(0)
			Expect(cmd.Frontmatter["task_type"]).To(Equal("pr-review"))
		})

		It("trust check fails -> no publication", func() {
			failingTrust := trust.Func(func(
				_ context.Context,
				_ trust.PR,
			) (trust.Result, error) {
				return nil, errors.New("trust backend down")
			})
			pollWith(prBot(), mechanicalAuthors, failingTrust)

			Expect(createSender.SendCommandCallCount()).To(Equal(0))
		})

		It("qualifying bump -> override task with rule body", func() {
			pollWith(prBot(), mechanicalAuthors, trustBot)

			Expect(createSender.SendCommandCallCount()).To(Equal(1))
			_, cmd := createSender.SendCommandArgsForCall(0)
			Expect(cmd.Frontmatter["task_type"]).To(Equal("pr-override"))
			Expect(cmd.Frontmatter["override_reason"]).To(Equal("trivial-bot-bump"))
			Expect(cmd.Frontmatter["ref"]).To(Equal("deadbeef"))
			Expect(cmd.Frontmatter["task_identifier"]).To(Equal(
				pkg.DeriveTaskIDOverride("bborbe", "repo", 10, "deadbeef").String()))
			Expect(cmd.Title).To(HavePrefix("PR Override github - bborbe-repo - 10 - deadbeef"))
			Expect(cmd.Body).To(ContainSubstring("trivial-bot-bump"))
			Expect(cmd.Body).To(ContainSubstring("No LLM review ran"))
			Expect(cmd.Body).NotTo(ContainSubstring("override-review"))
			Expect(cmd.Body).NotTo(
				ContainSubstring("A trusted author applied the override label."))
		})

		It("qualifying bump -> label present and auto-merge armed", func() {
			// trivialAutoMergeEnabled is false in this helper, which proves the
			// mechanical path arms independently of TRIVIAL_AUTO_MERGE.
			pollWith(prBot(), mechanicalAuthors, trustBot)

			Expect(ghClient.AddLabelCallCount()).To(Equal(1))
			_, owner, repo, number, label := ghClient.AddLabelArgsForCall(0)
			Expect(owner).To(Equal("bborbe"))
			Expect(repo).To(Equal("repo"))
			Expect(number).To(Equal(10))
			Expect(label).To(Equal("auto-merge"))
			Expect(ghClient.EnableAutoMergeCallCount()).To(Equal(1))

			Expect(createSender.SendCommandCallCount()).To(Equal(1))
			_, cmd := createSender.SendCommandArgsForCall(0)
			Expect(cmd.Frontmatter["task_type"]).To(Equal("pr-override"))
		})

		It("override label present -> label override only", func() {
			pr := prBot()
			pr.Labels = []string{"override-review"}
			ghClient.SearchPRsReturns(pkg.SearchResult{
				PullRequests:  []pkg.PullRequest{pr},
				RateRemaining: 100,
			}, nil)
			w := newTestWatcherWithMechanicalOverride(
				ghClient,
				createSender,
				cursorPath,
				startTime,
				fakeMetrics,
				trustBot,
				"auto-merge",
				mechanicalAuthors,
				"override-review",
			)
			Expect(w.Poll(ctx)).NotTo(HaveOccurred())

			Expect(createSender.SendCommandCallCount()).To(Equal(1))
			_, cmd := createSender.SendCommandArgsForCall(0)
			Expect(cmd.Frontmatter["task_type"]).To(Equal("pr-override"))
			_, hasReason := cmd.Frontmatter["override_reason"]
			Expect(hasReason).To(BeFalse())
			Expect(cmd.Body).To(ContainSubstring("A trusted author applied the override label."))
			Expect(ghClient.GetMaintainerConfigCallCount()).To(Equal(0))
			Expect(ghClient.ListPRFilesCallCount()).To(Equal(0))
		})

		It("dedupe per head SHA", func() {
			pollWith(prBot(), mechanicalAuthors, trustBot)
			Expect(createSender.SendCommandCallCount()).To(Equal(1))

			// Same head SHA: no second emission.
			pollWith(prBot(), mechanicalAuthors, trustBot)
			Expect(createSender.SendCommandCallCount()).To(Equal(1))

			ghClient.GetPRDetailsReturns(pkg.PRDetails{
				HeadSHA:  "cafebabe",
				CloneURL: "https://github.com/bborbe/repo.git",
				BaseRef:  "master",
			}, nil)
			pollWith(prBot(), mechanicalAuthors, trustBot)
			Expect(createSender.SendCommandCallCount()).To(Equal(2))

			_, cmd := createSender.SendCommandArgsForCall(1)
			Expect(cmd.Frontmatter["ref"]).To(Equal("cafebabe"))
			Expect(cmd.Frontmatter["task_identifier"]).To(Equal(
				pkg.DeriveTaskIDOverride("bborbe", "repo", 10, "cafebabe").String()))
		})

		It("emitting poll records override_mechanical", func() {
			pollWith(prBot(), mechanicalAuthors, trustBot)

			count := 0
			for i := 0; i < fakeMetrics.IncPRPublishedCallCount(); i++ {
				if fakeMetrics.IncPRPublishedArgsForCall(i) == "override_mechanical" {
					count++
				}
			}
			Expect(count).To(Equal(1))
		})
	})

	Describe("Gate error paths", func() {
		It("empty auto-merge label -> review only", func() {
			pr := pkg.PullRequest{
				Number:      10,
				Owner:       "bborbe",
				Repo:        "repo",
				Title:       "bump deps",
				HTMLURL:     "https://github.com/bborbe/repo/pull/10",
				AuthorLogin: "ben-s-go-updater-dev[bot]",
				IsDraft:     false,
				UpdatedAt:   libtime.DateTime(time.Date(2026, 2, 1, 0, 0, 0, 0, time.UTC)),
			}
			trustBot := trust.NewAuthorAllowlist([]string{"ben-s-go-updater-dev[bot]"})
			optedIn := maintainerconfig.MaintainerConfig{
				AutoMerge:  maintainerconfig.AutoMergeConfig{Trivial: true},
				PrReviewer: maintainerconfig.PrReviewerConfig{AutoApprove: true},
			}

			ghClient.GetPRDetailsReturns(pkg.PRDetails{
				HeadSHA:  "deadbeef",
				CloneURL: "https://github.com/bborbe/repo.git",
				BaseRef:  "master",
			}, nil)
			ghClient.GetMaintainerConfigReturns(optedIn, nil)
			ghClient.ListPRFilesReturns([]pkg.PRFile{
				{
					Filename: "go.mod",
					Patch:    "--- a/go.mod\n+++ b/go.mod\n@@ -1,3 +1,3 @@\n-\tgo 1.26.5\n+\tgo 1.26.6\n",
				},
			}, nil)
			ghClient.SearchPRsReturns(pkg.SearchResult{
				PullRequests:  []pkg.PullRequest{pr},
				RateRemaining: 100,
			}, nil)
			createSender.SendCommandReturns(nil)

			w := newTestWatcherWithMechanicalOverride(
				ghClient,
				createSender,
				cursorPath,
				startTime,
				fakeMetrics,
				trustBot,
				"",
				[]string{"ben-s-go-updater-dev[bot]"},
				"",
			)
			Expect(w.Poll(ctx)).NotTo(HaveOccurred())

			Expect(createSender.SendCommandCallCount()).To(Equal(1))
			_, cmd := createSender.SendCommandArgsForCall(0)
			Expect(cmd.Frontmatter["task_type"]).To(Equal("pr-review"))
			// The mechanical gate stopped before its config read; the single
			// read is the review path's mention-mode check.
			Expect(ghClient.GetMaintainerConfigCallCount()).To(Equal(1))
		})

		It("send fails -> override retried, no review", func() {
			pr := pkg.PullRequest{
				Number:      10,
				Owner:       "bborbe",
				Repo:        "repo",
				Title:       "bump deps",
				HTMLURL:     "https://github.com/bborbe/repo/pull/10",
				AuthorLogin: "ben-s-go-updater-dev[bot]",
				IsDraft:     false,
				UpdatedAt:   libtime.DateTime(time.Date(2026, 2, 1, 0, 0, 0, 0, time.UTC)),
			}
			trustBot := trust.NewAuthorAllowlist([]string{"ben-s-go-updater-dev[bot]"})
			optedIn := maintainerconfig.MaintainerConfig{
				AutoMerge:  maintainerconfig.AutoMergeConfig{Trivial: true},
				PrReviewer: maintainerconfig.PrReviewerConfig{AutoApprove: true},
			}

			ghClient.GetPRDetailsReturns(pkg.PRDetails{
				HeadSHA:  "deadbeef",
				CloneURL: "https://github.com/bborbe/repo.git",
				BaseRef:  "master",
			}, nil)
			ghClient.GetMaintainerConfigReturns(optedIn, nil)
			ghClient.ListPRFilesReturns([]pkg.PRFile{
				{
					Filename: "go.mod",
					Patch:    "--- a/go.mod\n+++ b/go.mod\n@@ -1,3 +1,3 @@\n-\tgo 1.26.5\n+\tgo 1.26.6\n",
				},
			}, nil)
			ghClient.SearchPRsReturns(pkg.SearchResult{
				PullRequests:  []pkg.PullRequest{pr},
				RateRemaining: 100,
			}, nil)

			w := newTestWatcherWithMechanicalOverride(
				ghClient,
				createSender,
				cursorPath,
				startTime,
				fakeMetrics,
				trustBot,
				"auto-merge",
				[]string{"ben-s-go-updater-dev[bot]"},
				"",
			)

			createSender.SendCommandReturnsOnCall(0, errors.New("kafka down"))
			Expect(w.Poll(ctx)).NotTo(HaveOccurred())
			Expect(createSender.SendCommandCallCount()).To(Equal(1))
			_, failedCmd := createSender.SendCommandArgsForCall(0)
			Expect(failedCmd.Frontmatter["task_type"]).To(Equal("pr-override"))

			// No cursor entry was recorded on the failure, so the next poll retries.
			createSender.SendCommandReturns(nil)
			Expect(w.Poll(ctx)).NotTo(HaveOccurred())
			Expect(createSender.SendCommandCallCount()).To(Equal(2))
			_, retriedCmd := createSender.SendCommandArgsForCall(1)
			Expect(retriedCmd.Frontmatter["task_type"]).To(Equal("pr-override"))
		})

		It("add label fails -> review only", func() {
			pr := pkg.PullRequest{
				Number:      10,
				Owner:       "bborbe",
				Repo:        "repo",
				Title:       "bump deps",
				HTMLURL:     "https://github.com/bborbe/repo/pull/10",
				AuthorLogin: "ben-s-go-updater-dev[bot]",
				IsDraft:     false,
				UpdatedAt:   libtime.DateTime(time.Date(2026, 2, 1, 0, 0, 0, 0, time.UTC)),
			}
			trustBot := trust.NewAuthorAllowlist([]string{"ben-s-go-updater-dev[bot]"})
			optedIn := maintainerconfig.MaintainerConfig{
				AutoMerge:  maintainerconfig.AutoMergeConfig{Trivial: true},
				PrReviewer: maintainerconfig.PrReviewerConfig{AutoApprove: true},
			}
			ghClient.GetPRDetailsReturns(pkg.PRDetails{
				HeadSHA:  "deadbeef",
				CloneURL: "https://github.com/bborbe/repo.git",
				BaseRef:  "master",
			}, nil)
			ghClient.GetMaintainerConfigReturns(optedIn, nil)
			ghClient.ListPRFilesReturns([]pkg.PRFile{
				{
					Filename: "go.mod",
					Patch:    "--- a/go.mod\n+++ b/go.mod\n@@ -1,3 +1,3 @@\n-\tgo 1.26.5\n+\tgo 1.26.6\n",
				},
			}, nil)
			ghClient.AddLabelReturns(errors.New("label write failed"))
			ghClient.SearchPRsReturns(pkg.SearchResult{
				PullRequests:  []pkg.PullRequest{pr},
				RateRemaining: 100,
			}, nil)
			createSender.SendCommandReturns(nil)

			w := newTestWatcherWithMechanicalOverride(
				ghClient,
				createSender,
				cursorPath,
				startTime,
				fakeMetrics,
				trustBot,
				"auto-merge",
				[]string{"ben-s-go-updater-dev[bot]"},
				"",
			)
			Expect(w.Poll(ctx)).NotTo(HaveOccurred())

			Expect(ghClient.AddLabelCallCount()).To(Equal(1))
			Expect(ghClient.EnableAutoMergeCallCount()).To(Equal(0))
			Expect(createSender.SendCommandCallCount()).To(Equal(1))
			_, cmd := createSender.SendCommandArgsForCall(0)
			Expect(cmd.Frontmatter["task_type"]).To(Equal("pr-review"))
		})

		It("enable auto-merge fails -> override still published", func() {
			pr := pkg.PullRequest{
				Number:      10,
				Owner:       "bborbe",
				Repo:        "repo",
				Title:       "bump deps",
				HTMLURL:     "https://github.com/bborbe/repo/pull/10",
				AuthorLogin: "ben-s-go-updater-dev[bot]",
				IsDraft:     false,
				UpdatedAt:   libtime.DateTime(time.Date(2026, 2, 1, 0, 0, 0, 0, time.UTC)),
			}
			trustBot := trust.NewAuthorAllowlist([]string{"ben-s-go-updater-dev[bot]"})
			optedIn := maintainerconfig.MaintainerConfig{
				AutoMerge:  maintainerconfig.AutoMergeConfig{Trivial: true},
				PrReviewer: maintainerconfig.PrReviewerConfig{AutoApprove: true},
			}
			ghClient.GetPRDetailsReturns(pkg.PRDetails{
				HeadSHA:  "deadbeef",
				CloneURL: "https://github.com/bborbe/repo.git",
				BaseRef:  "master",
			}, nil)
			ghClient.GetMaintainerConfigReturns(optedIn, nil)
			ghClient.ListPRFilesReturns([]pkg.PRFile{
				{
					Filename: "go.mod",
					Patch:    "--- a/go.mod\n+++ b/go.mod\n@@ -1,3 +1,3 @@\n-\tgo 1.26.5\n+\tgo 1.26.6\n",
				},
			}, nil)
			ghClient.AddLabelReturns(nil)
			ghClient.EnableAutoMergeReturns(errors.New("clean status"))
			ghClient.SearchPRsReturns(pkg.SearchResult{
				PullRequests:  []pkg.PullRequest{pr},
				RateRemaining: 100,
			}, nil)
			createSender.SendCommandReturns(nil)

			w := newTestWatcherWithMechanicalOverride(
				ghClient,
				createSender,
				cursorPath,
				startTime,
				fakeMetrics,
				trustBot,
				"auto-merge",
				[]string{"ben-s-go-updater-dev[bot]"},
				"",
			)
			Expect(w.Poll(ctx)).NotTo(HaveOccurred())

			Expect(ghClient.EnableAutoMergeCallCount()).To(Equal(1))
			Expect(createSender.SendCommandCallCount()).To(Equal(1))
			_, cmd := createSender.SendCommandArgsForCall(0)
			Expect(cmd.Frontmatter["task_type"]).To(Equal("pr-override"))
			Expect(cmd.Frontmatter["override_reason"]).To(Equal("trivial-bot-bump"))
		})

		It("pre-labeled qualifying bump -> no second label or arming", func() {
			pr := pkg.PullRequest{
				Number:      10,
				Owner:       "bborbe",
				Repo:        "repo",
				Title:       "bump deps",
				HTMLURL:     "https://github.com/bborbe/repo/pull/10",
				AuthorLogin: "ben-s-go-updater-dev[bot]",
				IsDraft:     false,
				UpdatedAt:   libtime.DateTime(time.Date(2026, 2, 1, 0, 0, 0, 0, time.UTC)),
				Labels:      []string{"auto-merge"},
			}
			trustBot := trust.NewAuthorAllowlist([]string{"ben-s-go-updater-dev[bot]"})
			optedIn := maintainerconfig.MaintainerConfig{
				AutoMerge:  maintainerconfig.AutoMergeConfig{Trivial: true},
				PrReviewer: maintainerconfig.PrReviewerConfig{AutoApprove: true},
			}
			ghClient.GetPRDetailsReturns(pkg.PRDetails{
				HeadSHA:  "deadbeef",
				CloneURL: "https://github.com/bborbe/repo.git",
				BaseRef:  "master",
			}, nil)
			ghClient.GetMaintainerConfigReturns(optedIn, nil)
			ghClient.ListPRFilesReturns([]pkg.PRFile{
				{
					Filename: "go.mod",
					Patch:    "--- a/go.mod\n+++ b/go.mod\n@@ -1,3 +1,3 @@\n-\tgo 1.26.5\n+\tgo 1.26.6\n",
				},
			}, nil)
			ghClient.SearchPRsReturns(pkg.SearchResult{
				PullRequests:  []pkg.PullRequest{pr},
				RateRemaining: 100,
			}, nil)
			createSender.SendCommandReturns(nil)

			w := newTestWatcherWithMechanicalOverride(
				ghClient,
				createSender,
				cursorPath,
				startTime,
				fakeMetrics,
				trustBot,
				"auto-merge",
				[]string{"ben-s-go-updater-dev[bot]"},
				"",
			)
			Expect(w.Poll(ctx)).NotTo(HaveOccurred())

			Expect(ghClient.AddLabelCallCount()).To(Equal(0))
			// The one call comes from the earlier tryAutoMerge, not the mechanical path.
			Expect(ghClient.EnableAutoMergeCallCount()).To(Equal(1))
			Expect(createSender.SendCommandCallCount()).To(Equal(1))
			_, cmd := createSender.SendCommandArgsForCall(0)
			Expect(cmd.Frontmatter["task_type"]).To(Equal("pr-override"))
		})
	})

	Describe("unreviewed scan wiring", func() {
		// newWiringWatcher builds a watcher with a mock scanner, so the
		// Poll→Scan call is observable. The newTestWatcher* helpers hard-code a
		// disabled scanner and are left untouched.
		newWiringWatcher := func(scanner pkg.UnreviewedScanner) pkg.Watcher {
			return pkg.NewWatcher(
				ghClient,
				new(mocks.TaskPublisher),
				fakeMetrics,
				cursorPath,
				startTime,
				"bborbe",
				filter.TaskCreationFilters{filter.NewDraftFilter()},
				filter.TaskCreationFilters{filter.NewDraftFilter()},
				"",
				"",
				false,
				nil,
				trust.NewAuthorAllowlist([]string{"alice"}),
				scanner,
				noOpCoalescer(),
				libtime.NewCurrentDateTime(),
			)
		}

		It("calls Scan exactly once on a successful poll", func() {
			ghClient.SearchPRsReturns(pkg.SearchResult{RateRemaining: 100}, nil)
			scanner := new(mocks.UnreviewedScanner)

			Expect(newWiringWatcher(scanner).Poll(ctx)).To(Succeed())
			Expect(scanner.ScanCallCount()).To(Equal(1))
			Expect(fakeMetrics.IncPollCycleArgsForCall(0)).To(Equal("success"))
		})

		It("does not call Scan when the main search aborts the poll", func() {
			ghClient.SearchPRsReturns(pkg.SearchResult{}, errors.New("boom"))
			scanner := new(mocks.UnreviewedScanner)

			Expect(newWiringWatcher(scanner).Poll(ctx)).To(Succeed())
			// The abort branch was taken: the cycle is counted github_error and
			// the poll returns before processPRs, SaveCursor and Scan.
			Expect(fakeMetrics.IncPollCycleArgsForCall(0)).To(Equal("github_error"))
			Expect(scanner.ScanCallCount()).To(Equal(0))
		})
	})
})

var _ = Describe("BuildCreateCommand", func() {
	makePR := func(login string) pkg.PullRequest {
		return pkg.PullRequest{
			Number:      1,
			Owner:       "owner",
			Repo:        "repo",
			Title:       "feat: add new feature",
			HTMLURL:     "https://github.com/owner/repo/pull/1",
			AuthorLogin: login,
			IsDraft:     false,
			UpdatedAt:   libtime.DateTime(time.Date(2026, 5, 1, 12, 0, 0, 0, time.UTC)),
		}
	}

	makeDetails := func() pkg.PRDetails {
		return pkg.PRDetails{
			HeadSHA:  "abc123",
			CloneURL: "https://github.com/owner/repo.git",
			BaseRef:  "master",
		}
	}

	It(
		"trusted author — sets phase=planning, status=in_progress, assignee=pr-reviewer-agent",
		func() {
			pr := makePR("trusted-user")
			details := makeDetails()
			trustResult := trust.NewResult(true, "author allowlist")
			taskIDStr := "00000000-0000-0000-0000-000000000001"

			cmd := pkg.BuildCreateCommand(
				pr,
				details,
				taskIDStr,
				"dev",
				80,
				60,
				"pr-reviewer",
				"agent",
				trustResult,
				false,
				0, // maxAdditions disabled
				0, // maxChangedFiles disabled

				pkg.Exclusion{},
			)

			Expect(cmd.TargetVault).To(Equal("agent"))
			Expect(cmd.Title).NotTo(BeEmpty())
			Expect(cmd.Frontmatter["phase"]).To(Equal("planning"))
			Expect(cmd.Frontmatter["status"]).To(Equal("in_progress"))
			Expect(cmd.Frontmatter["assignee"]).To(Equal("pr-reviewer-agent"))
			Expect(cmd.Body).To(ContainSubstring("feat: add new feature"))
		},
	)

	It("untrusted author — sets phase=human_review, status=todo, assignee=empty", func() {
		pr := makePR("unknown-user")
		details := makeDetails()
		trustResult := trust.NewResult(false, "author not in allowlist")
		taskIDStr := "00000000-0000-0000-0000-000000000002"

		cmd := pkg.BuildCreateCommand(
			pr,
			details,
			taskIDStr,
			"dev",
			80,
			60,
			"pr-reviewer",
			"agent",
			trustResult,
			false,
			0, // maxAdditions disabled
			0, // maxChangedFiles disabled

			pkg.Exclusion{},
		)

		Expect(cmd.TargetVault).To(Equal("agent"))
		Expect(cmd.Title).NotTo(BeEmpty())
		Expect(cmd.Frontmatter["phase"]).To(Equal("human_review"))
		Expect(cmd.Frontmatter["status"]).To(Equal("todo"))
		Expect(cmd.Frontmatter["assignee"]).To(Equal(""))
		Expect(cmd.Body).To(ContainSubstring("Untrusted author"))
		Expect(cmd.Body).To(ContainSubstring("unknown-user"))
		Expect(cmd.Body).To(ContainSubstring("author not in allowlist"))
	})

	It("untrusted author with empty login — body contains (unknown)", func() {
		pr := makePR("")
		details := makeDetails()
		trustResult := trust.NewResult(false, "no author")
		taskIDStr := "00000000-0000-0000-0000-000000000003"

		cmd := pkg.BuildCreateCommand(
			pr,
			details,
			taskIDStr,
			"dev",
			80,
			60,
			"pr-reviewer",
			"",
			trustResult,
			false,
			0, // maxAdditions disabled
			0, // maxChangedFiles disabled

			pkg.Exclusion{},
		)

		Expect(cmd.Body).To(ContainSubstring("(unknown)"))
	})

	It("title sanitizes special characters", func() {
		pr := makePR("trusted-user")
		pr.Title = "fix: handle /api?id=1 in :backend"
		details := makeDetails()
		trustResult := trust.NewResult(true, "author allowlist")
		taskIDStr := "00000000-0000-0000-0000-000000000004"

		cmd := pkg.BuildCreateCommand(
			pr,
			details,
			taskIDStr,
			"dev",
			80,
			60,
			"pr-reviewer",
			"",
			trustResult,
			false,
			0, // maxAdditions disabled
			0, // maxChangedFiles disabled

			pkg.Exclusion{},
		)

		// Title must not contain slashes or colons that could break filename
		Expect(cmd.Title).NotTo(ContainSubstring("/"))
		Expect(cmd.Title).NotTo(ContainSubstring(":"))
	})

	It("respects maxTitleLen truncation", func() {
		pr := makePR("trusted-user")
		pr.Title = strings.Repeat("a", 200)
		details := makeDetails()
		trustResult := trust.NewResult(true, "author allowlist")
		taskIDStr := "00000000-0000-0000-0000-000000000005"

		cmd := pkg.BuildCreateCommand(
			pr,
			details,
			taskIDStr,
			"dev",
			80,
			30,
			"pr-reviewer",
			"",
			trustResult,
			false,
			0, // maxAdditions disabled
			0, // maxChangedFiles disabled
			pkg.Exclusion{},
		) // maxTitleLen=30

		Expect(len(cmd.Title)).To(BeNumerically("<=", 30+len("-github-owner-repo-1-abc123")))
	})
})

var _ = Describe("BuildCreateCommand forced re-review", func() {
	pr := pkg.PullRequest{
		Number:      90,
		Owner:       "bborbe",
		Repo:        "coding",
		Title:       "bench: golden-set scoring",
		HTMLURL:     "https://github.com/bborbe/coding/pull/90",
		AuthorLogin: "bborbe",
		UpdatedAt:   libtime.DateTime(time.Date(2026, 8, 9, 12, 0, 0, 0, time.UTC)),
	}
	details := pkg.PRDetails{
		HeadSHA:  "6a219477e5af7c9d8300b908832cc7fe7ce2b9c7",
		CloneURL: "https://github.com/bborbe/coding.git",
		BaseRef:  "master",
	}
	trusted := trust.NewResult(true, "author allowlist")

	build := func(taskIDStr string, forced bool) task.CreateCommand {
		return pkg.BuildCreateCommand(
			pr, details, taskIDStr, "prod", 80, 200, "", "", trusted, forced, 0, 0,
			pkg.Exclusion{},
		)
	}

	It(
		"gives a forced re-review a different title than the original for the same head SHA",
		func() {
			// The agent controller dedupes on TITLE PATH, not task_identifier: an
			// identical title makes the forced publish a silent ErrTaskAlreadyExists.
			original := build("3d5ac4e2-1b5c-52ec-8697-a1de0c9d4e13", false)
			forced := build("a25d2b9a-c548-50b5-83c5-fdc6f2fe8927", true)
			Expect(forced.Title).NotTo(Equal(original.Title))
			Expect(forced.Title).To(HaveSuffix(" - retry-a25d2b9a"))
		},
	)

	It("leaves the non-forced title untouched", func() {
		Expect(build("3d5ac4e2-1b5c-52ec-8697-a1de0c9d4e13", false).Title).To(Equal(
			"PR Review github - bborbe-coding - 90 - 6a219477 - bench-golden-set-scoring",
		))
	})

	It("still carries the salted identifier onto the command", func() {
		forced := build("a25d2b9a-c548-50b5-83c5-fdc6f2fe8927", true)
		Expect(string(forced.TaskIdentifier)).To(Equal("a25d2b9a-c548-50b5-83c5-fdc6f2fe8927"))
	})
})

var _ = Describe("TaskPublisher.PublishRedrive", func() {
	var (
		ctx          context.Context
		createSender *taskmocks.TaskCreateCommandSender
		ghClient     *mocks.GitHubClient
		fakeMetrics  *mocks.Metrics
		pr           pkg.PullRequest
		details      pkg.PRDetails
	)

	BeforeEach(func() {
		ctx = context.Background()
		createSender = new(taskmocks.TaskCreateCommandSender)
		ghClient = new(mocks.GitHubClient)
		fakeMetrics = new(mocks.Metrics)
		pr = pkg.PullRequest{
			Number:      42,
			Owner:       "bborbe",
			Repo:        "repo",
			Title:       "feat: new feature",
			HTMLURL:     "https://github.com/bborbe/repo/pull/42",
			AuthorLogin: "alice",
			UpdatedAt:   libtime.DateTime(time.Date(2026, 2, 1, 0, 0, 0, 0, time.UTC)),
		}
		details = pkg.PRDetails{
			HeadSHA:  "abc123",
			CloneURL: "https://github.com/bborbe/repo.git",
			BaseRef:  "master",
		}
	})

	publisher := func(opts ...pkg.TaskPublisherOption) pkg.TaskPublisher {
		return pkg.NewTaskPublisher(
			createSender,
			trust.NewAuthorAllowlist([]string{"alice"}),
			fakeMetrics,
			pkg.TaskConfig{
				Stage:       "dev",
				MaxSlugLen:  pkg.DefaultMaxSlugLen,
				MaxTitleLen: pkg.DefaultMaxTitleLen,
			},
			ghClient,
			opts...,
		)
	}

	It("puts a retry token in the title so the controller cannot dedup it away", func() {
		// The agent controller dedups on TITLE PATH, so a salted identifier with
		// an unchanged title is rejected with ErrTaskAlreadyExists and re-runs
		// nothing. This is the assertion that catches that regression.
		taskID := pkg.DeriveTaskIDForce(
			"bborbe", "repo", 42, "abc123", "1700000000000000000",
		).String()
		Expect(publisher().PublishRedrive(ctx, pr, taskID, "", details)).To(BeTrue())

		Expect(createSender.SendCommandCallCount()).To(Equal(1))
		_, cmd := createSender.SendCommandArgsForCall(0)
		Expect(cmd.Title).To(HaveSuffix(" - retry-" + taskID[:8]))
		Expect(string(cmd.TaskIdentifier)).To(Equal(taskID))
	})

	It("publishes a title distinct from the plain create for the same PR and head SHA", func() {
		taskID := pkg.DeriveTaskID("bborbe", "repo", 42, "abc123").String()
		Expect(publisher().PublishCreate(ctx, pr, taskID, details)).To(BeTrue())
		Expect(publisher().PublishRedrive(ctx, pr, taskID, "", details)).To(BeTrue())

		Expect(createSender.SendCommandCallCount()).To(Equal(2))
		_, plain := createSender.SendCommandArgsForCall(0)
		_, redrive := createSender.SendCommandArgsForCall(1)
		Expect(redrive.Title).NotTo(Equal(plain.Title))
	})

	It("does not refresh the retry guard ledger, so a forced /trigger still works", func() {
		rec := &recordingRecorder{}
		pub := publisher(pkg.WithPublishRecorder(rec))
		taskID := pkg.DeriveTaskID("bborbe", "repo", 42, "abc123").String()

		Expect(pub.PublishCreate(ctx, pr, taskID, details)).To(BeTrue())
		Expect(rec.calls).To(Equal(1))

		Expect(pub.PublishRedrive(ctx, pr, taskID, "", details)).To(BeTrue())
		Expect(rec.calls).To(Equal(1))
	})
})

// The parked publish writes no retry-guard record: it spawns no reviewer pod,
// so nothing is in flight, and recording one suppressed the forced re-review
// the park body itself recommends. Both directions are asserted through the
// real publish path, so a broken wiring in either call site fails here.
var _ = Describe("TaskPublisher parked publish vs the retry guard", func() {
	var (
		ctx          context.Context
		createSender *taskmocks.TaskCreateCommandSender
		ghClient     *mocks.GitHubClient
		fakeMetrics  *mocks.Metrics
		db           libkv.DB
		guard        pkg.RetryGuard
		pr           pkg.PullRequest
	)

	BeforeEach(func() {
		ctx = context.Background()
		createSender = new(taskmocks.TaskCreateCommandSender)
		ghClient = new(mocks.GitHubClient)
		fakeMetrics = new(mocks.Metrics)
		db = pkg.NewMemDB()
		guard = pkg.NewRetryGuard(
			ghClient, fakeMetrics, []string{"octopus-pr-reviewer"}, libtime.NewCurrentDateTime(),
		)
		createSender.SendCommandReturns(nil)
		pr = pkg.PullRequest{
			Number:      42,
			Owner:       "bborbe",
			Repo:        "repo",
			Title:       "feat: new feature",
			HTMLURL:     "https://github.com/bborbe/repo/pull/42",
			AuthorLogin: "alice",
			UpdatedAt:   libtime.DateTime(time.Date(2026, 2, 1, 0, 0, 0, 0, time.UTC)),
		}
	})

	publisher := func() pkg.TaskPublisher {
		return pkg.NewTaskPublisher(
			createSender,
			trust.NewAuthorAllowlist([]string{"alice"}),
			fakeMetrics,
			pkg.TaskConfig{
				Stage:           "dev",
				MaxSlugLen:      pkg.DefaultMaxSlugLen,
				MaxTitleLen:     pkg.DefaultMaxTitleLen,
				MaxAdditions:    500,
				MaxChangedFiles: 100,
			},
			ghClient,
			pkg.WithPublishRecorder(pkg.NewPublishRecorder(db, guard)),
		)
	}

	check := func() pkg.RetryGuardDecision {
		var decision pkg.RetryGuardDecision
		// Check never writes, so the transaction's own error is the guard's
		// skip verdict and is not what this assertion is about.
		_ = db.Update(ctx, func(ctx context.Context, tx libkv.Tx) error {
			var err error
			decision, err = guard.Check(ctx, tx, pkg.RetryGuardPR{
				Owner: "bborbe", Repo: "repo", Number: 42, HeadSHA: "abc123",
			})
			return err
		})
		return decision
	}

	It("lets a forced re-review through when the publish parked the PR", func() {
		details := pkg.PRDetails{
			HeadSHA:      "abc123",
			CloneURL:     "https://github.com/bborbe/repo.git",
			BaseRef:      "master",
			Additions:    600,
			ChangedFiles: 8,
		}
		taskID := pkg.DeriveTaskID("bborbe", "repo", 42, "abc123").String()

		Expect(publisher().PublishCreate(ctx, pr, taskID, details)).To(BeTrue())
		_, cmd := createSender.SendCommandArgsForCall(0)
		Expect(cmd.Frontmatter["phase"]).To(Equal("human_review"),
			"the fixture must exercise the parked branch, not a normal review")

		Expect(check().Action).To(Equal(pkg.RetryGuardActionCreate),
			"a parked publish spawns no pod, so it must not suppress a forced re-review")
	})

	It("still suppresses a forced re-review while a real review is in flight", func() {
		details := pkg.PRDetails{
			HeadSHA:      "abc123",
			CloneURL:     "https://github.com/bborbe/repo.git",
			BaseRef:      "master",
			Additions:    10,
			ChangedFiles: 2,
		}
		taskID := pkg.DeriveTaskID("bborbe", "repo", 42, "abc123").String()

		Expect(publisher().PublishCreate(ctx, pr, taskID, details)).To(BeTrue())
		_, cmd := createSender.SendCommandArgsForCall(0)
		Expect(cmd.Frontmatter["phase"]).NotTo(Equal("human_review"),
			"the fixture must exercise the normal review branch")

		Expect(check().Action).To(Equal(pkg.RetryGuardActionSkip),
			"the guard's original purpose: a review already published suppresses a duplicate")
	})

	It("stamps the configured human owner on a parked record", func() {
		details := pkg.PRDetails{
			HeadSHA:      "abc123",
			CloneURL:     "https://github.com/bborbe/repo.git",
			BaseRef:      "master",
			Additions:    600,
			ChangedFiles: 8,
		}
		taskID := pkg.DeriveTaskID("bborbe", "repo", 42, "abc123").String()
		ownedPublisher := pkg.NewTaskPublisher(
			createSender,
			trust.NewAuthorAllowlist([]string{"alice"}),
			fakeMetrics,
			pkg.TaskConfig{
				Stage:            "dev",
				MaxSlugLen:       pkg.DefaultMaxSlugLen,
				MaxTitleLen:      pkg.DefaultMaxTitleLen,
				MaxAdditions:     500,
				MaxChangedFiles:  100,
				HumanReviewOwner: "bborbe",
			},
			ghClient,
			pkg.WithPublishRecorder(pkg.NewPublishRecorder(db, guard)),
		)

		Expect(ownedPublisher.PublishCreate(ctx, pr, taskID, details)).To(BeTrue())
		_, cmd := createSender.SendCommandArgsForCall(0)
		Expect(cmd.Frontmatter["phase"]).To(Equal("human_review"),
			"the fixture must exercise the parked branch, not a normal review")
		Expect(cmd.Frontmatter["assignee"]).To(Equal("bborbe"),
			"a parked record must carry its owner, or no queue holds it and nobody is told")
	})

	It("leaves assignee unset on a parked record when no owner is configured", func() {
		details := pkg.PRDetails{
			HeadSHA:      "abc123",
			CloneURL:     "https://github.com/bborbe/repo.git",
			BaseRef:      "master",
			Additions:    600,
			ChangedFiles: 8,
		}
		taskID := pkg.DeriveTaskID("bborbe", "repo", 42, "abc123").String()

		Expect(publisher().PublishCreate(ctx, pr, taskID, details)).To(BeTrue())
		_, cmd := createSender.SendCommandArgsForCall(0)
		Expect(cmd.Frontmatter["phase"]).To(Equal("human_review"),
			"the fixture must exercise the parked branch, not a normal review")
		Expect(cmd.Frontmatter["assignee"]).To(Equal(""),
			"an unconfigured owner must keep the pre-change frontmatter")
	})

	It("stamps the configured owner on the untrusted-author park too", func() {
		details := pkg.PRDetails{
			HeadSHA:      "abc123",
			CloneURL:     "https://github.com/bborbe/repo.git",
			BaseRef:      "master",
			Additions:    10,
			ChangedFiles: 2,
		}
		taskID := pkg.DeriveTaskID("bborbe", "repo", 42, "abc123").String()
		untrustedPublisher := pkg.NewTaskPublisher(
			createSender,
			trust.NewAuthorAllowlist([]string{"someone-else"}),
			fakeMetrics,
			pkg.TaskConfig{
				Stage:            "dev",
				MaxSlugLen:       pkg.DefaultMaxSlugLen,
				MaxTitleLen:      pkg.DefaultMaxTitleLen,
				MaxAdditions:     500,
				MaxChangedFiles:  100,
				HumanReviewOwner: "bborbe",
			},
			ghClient,
			pkg.WithPublishRecorder(pkg.NewPublishRecorder(db, guard)),
		)

		Expect(untrustedPublisher.PublishCreate(ctx, pr, taskID, details)).To(BeTrue())
		_, cmd := createSender.SendCommandArgsForCall(0)
		Expect(cmd.Frontmatter["phase"]).To(Equal("human_review"),
			"the untrusted branch is the second human_review site")
		Expect(cmd.Frontmatter["assignee"]).To(Equal("bborbe"),
			"the untrusted park must carry the owner as well")
	})

	It("leaves a normal review assigned to the reviewer agent, not the human owner", func() {
		details := pkg.PRDetails{
			HeadSHA:      "abc123",
			CloneURL:     "https://github.com/bborbe/repo.git",
			BaseRef:      "master",
			Additions:    10,
			ChangedFiles: 2,
		}
		taskID := pkg.DeriveTaskID("bborbe", "repo", 42, "abc123").String()
		ownedPublisher := pkg.NewTaskPublisher(
			createSender,
			trust.NewAuthorAllowlist([]string{"alice"}),
			fakeMetrics,
			pkg.TaskConfig{
				Stage:            "dev",
				MaxSlugLen:       pkg.DefaultMaxSlugLen,
				MaxTitleLen:      pkg.DefaultMaxTitleLen,
				MaxAdditions:     500,
				MaxChangedFiles:  100,
				HumanReviewOwner: "bborbe",
			},
			ghClient,
			pkg.WithPublishRecorder(pkg.NewPublishRecorder(db, guard)),
		)

		Expect(ownedPublisher.PublishCreate(ctx, pr, taskID, details)).To(BeTrue())
		_, cmd := createSender.SendCommandArgsForCall(0)
		Expect(cmd.Frontmatter["phase"]).NotTo(Equal("human_review"),
			"the fixture must exercise the normal review branch")
		Expect(cmd.Frontmatter["assignee"]).To(Equal("pr-reviewer-agent"),
			"the human-review owner must not overwrite a reviewable record's assignee")
	})
})

// recordingRecorder counts RecordPublish calls so the ledger half of the
// PublishRedrive contract is asserted rather than assumed.
type recordingRecorder struct {
	calls int
}

func (r *recordingRecorder) RecordPublish(
	_ context.Context,
	_ pkg.RetryGuardPR,
	_ string,
) {
	r.calls++
}

var _ = Describe("TaskPublisher redrive clear", func() {
	var (
		ctx            context.Context
		createSender   *taskmocks.TaskCreateCommandSender
		completeSender *taskmocks.TaskCompleteCommandSender
		ghClient       *mocks.GitHubClient
		fakeMetrics    *mocks.Metrics
		ledger         pkg.RedriveLedger
		pr             pkg.PullRequest
		details        pkg.PRDetails
		originalID     string
		redriveID      string
	)

	BeforeEach(func() {
		ctx = context.Background()
		createSender = new(taskmocks.TaskCreateCommandSender)
		completeSender = new(taskmocks.TaskCompleteCommandSender)
		ghClient = new(mocks.GitHubClient)
		fakeMetrics = new(mocks.Metrics)
		ledger = pkg.NewRedriveLedger(pkg.NewMemDB(), libtime.NewCurrentDateTime())
		pr = pkg.PullRequest{
			Number:      42,
			Owner:       "bborbe",
			Repo:        "repo",
			Title:       "feat: new feature",
			HTMLURL:     "https://github.com/bborbe/repo/pull/42",
			AuthorLogin: "alice",
			UpdatedAt:   libtime.DateTime(time.Date(2026, 2, 1, 0, 0, 0, 0, time.UTC)),
		}
		details = pkg.PRDetails{
			HeadSHA:  "abc123",
			CloneURL: "https://github.com/bborbe/repo.git",
			BaseRef:  "master",
		}
		originalID = pkg.DeriveTaskID("bborbe", "repo", 42, "abc123").String()
		redriveID = pkg.DeriveTaskIDForce(
			"bborbe", "repo", 42, "abc123", "1700000000000000000",
		).String()
	})

	publisher := func() pkg.TaskPublisher {
		return pkg.NewTaskPublisher(
			createSender,
			trust.NewAuthorAllowlist([]string{"alice"}),
			fakeMetrics,
			pkg.TaskConfig{
				Stage:       "dev",
				MaxSlugLen:  pkg.DefaultMaxSlugLen,
				MaxTitleLen: pkg.DefaultMaxTitleLen,
			},
			ghClient,
			pkg.WithRedriveLedger(ledger),
			pkg.WithCompleteSender(completeSender),
		)
	}

	It("records the superseded record but closes nothing at publish time", func() {
		// The close is gated on a verdict, never on the publish: closing here
		// would drain the queue whether or not the sibling ever produced a review.
		Expect(publisher().PublishRedrive(ctx, pr, redriveID, originalID, details)).To(BeTrue())

		pendingID, pending := ledger.Pending(ctx, pkg.RetryGuardPR{
			Owner: "bborbe", Repo: "repo", Number: 42, HeadSHA: "abc123",
		})
		Expect(pending).To(BeTrue())
		Expect(pendingID).To(Equal(originalID))
		Expect(completeSender.SendCommandCallCount()).To(Equal(0))
	})

	It("closes the original with a CompleteCommand once a verdict exists", func() {
		pub := publisher()
		Expect(pub.PublishRedrive(ctx, pr, redriveID, originalID, details)).To(BeTrue())

		Expect(pub.CompleteRedriven(ctx, pr, details)).To(BeNil())
		Expect(completeSender.SendCommandCallCount()).To(Equal(1))
		_, cmd := completeSender.SendCommandArgsForCall(0)
		Expect(string(cmd.TaskIdentifier)).To(Equal(originalID))
	})

	It("closes nothing when no re-drive is outstanding", func() {
		// The negative control: a verdict on an ordinary review must not publish a
		// CompleteCommand for a record that was never superseded.
		Expect(publisher().CompleteRedriven(ctx, pr, details)).To(BeNil())
		Expect(completeSender.SendCommandCallCount()).To(Equal(0))
	})

	It("is idempotent — a second call closes nothing", func() {
		pub := publisher()
		Expect(pub.PublishRedrive(ctx, pr, redriveID, originalID, details)).To(BeTrue())
		Expect(pub.CompleteRedriven(ctx, pr, details)).To(BeNil())
		Expect(pub.CompleteRedriven(ctx, pr, details)).To(BeNil())
		Expect(completeSender.SendCommandCallCount()).To(Equal(1))
	})

	It("keeps the entry when the close send fails, so the next cycle retries", func() {
		completeSender.SendCommandReturns(errors.New("kafka down"))
		pub := publisher()
		Expect(pub.PublishRedrive(ctx, pr, redriveID, originalID, details)).To(BeTrue())

		Expect(pub.CompleteRedriven(ctx, pr, details)).ToNot(BeNil())
		_, pending := ledger.Pending(ctx, pkg.RetryGuardPR{
			Owner: "bborbe", Repo: "repo", Number: 42, HeadSHA: "abc123",
		})
		Expect(pending).To(BeTrue())
	})

	It("records nothing when no superseded id is passed", func() {
		Expect(publisher().PublishRedrive(ctx, pr, redriveID, "", details)).To(BeTrue())
		_, pending := ledger.Pending(ctx, pkg.RetryGuardPR{
			Owner: "bborbe", Repo: "repo", Number: 42, HeadSHA: "abc123",
		})
		Expect(pending).To(BeFalse())
	})
})

var _ = Describe("oversized park predicate", func() {
	makeDetails := func(additions, changedFiles int) pkg.PRDetails {
		return pkg.PRDetails{
			HeadSHA:      "abc123",
			CloneURL:     "https://github.com/owner/repo.git",
			BaseRef:      "master",
			Additions:    additions,
			ChangedFiles: changedFiles,
		}
	}

	DescribeTable(
		"threshold boundaries",
		func(details pkg.PRDetails, maxAdditions, maxChangedFiles int, wantParked bool) {
			Expect(
				pkg.Oversized(details, pkg.Exclusion{}, maxAdditions, maxChangedFiles),
			).To(Equal(wantParked))
		},
		Entry("over additions threshold", makeDetails(601, 2), 500, 100, true),
		Entry(
			"at additions threshold is not parked (strictly over)",
			makeDetails(500, 2),
			500,
			100,
			false,
		),
		Entry("under both thresholds", makeDetails(100, 10), 500, 100, false),
		Entry("over changed-files threshold", makeDetails(50, 101), 500, 100, true),
		Entry(
			"at changed-files threshold is not parked (strictly over)",
			makeDetails(50, 100),
			500,
			100,
			false,
		),
		Entry(
			"additions disabled (0) — changedFiles guard still applies",
			makeDetails(10, 150),
			0,
			100,
			true,
		),
		Entry(
			"changedFiles disabled (0) — additions guard still applies",
			makeDetails(600, 10),
			500,
			0,
			true,
		),
		Entry("both disabled (0) — never parks", makeDetails(99999, 99999), 0, 0, false),
		Entry("zero-size PR never parks", makeDetails(0, 0), 500, 100, false),
	)
})

var _ = Describe("BuildCreateCommand oversized PR park", func() {
	makePR := func(login string) pkg.PullRequest {
		return pkg.PullRequest{
			Number:      1,
			Owner:       "owner",
			Repo:        "repo",
			Title:       "feat: add new feature",
			HTMLURL:     "https://github.com/owner/repo/pull/1",
			AuthorLogin: login,
			IsDraft:     false,
			UpdatedAt:   libtime.DateTime(time.Date(2026, 5, 1, 12, 0, 0, 0, time.UTC)),
		}
	}
	makeOversized := func() pkg.PRDetails {
		return pkg.PRDetails{
			HeadSHA:      "abc123",
			CloneURL:     "https://github.com/owner/repo.git",
			BaseRef:      "master",
			Additions:    600,
			ChangedFiles: 2,
		}
	}

	It("trusted oversized author — parks at human_review with park body", func() {
		cmd := pkg.BuildCreateCommand(
			makePR("trusted-user"), makeOversized(), "00000000-0000-0000-0000-000000000011",
			"dev", 80, 60, "pr-reviewer", "agent",
			trust.NewResult(true, "author allowlist"), false, 500, 100,
			pkg.Exclusion{},
		)
		Expect(cmd.Frontmatter["phase"]).To(Equal("human_review"))
		Expect(cmd.Frontmatter["status"]).To(Equal("todo"))
		Expect(cmd.Frontmatter["assignee"]).To(Equal(""))
		Expect(cmd.Body).To(ContainSubstring("Oversized PR"))
		Expect(cmd.Body).To(ContainSubstring("600 added lines"))
		Expect(cmd.Body).To(ContainSubstring("2 changed files"))
	})

	// The park body stamps the PR URL on its own line, so the forced /trigger
	// it recommends can be built from the record alone. The park is enforced by
	// frontmatter (human_review, no assignee), not by withholding the URL, so
	// carrying it cannot un-park the record.
	It("oversized park body stamps the PR URL and names the forced-trigger lever", func() {
		cmd := pkg.BuildCreateCommand(
			makePR("trusted-user"), makeOversized(), "00000000-0000-0000-0000-000000000017",
			"dev", 80, 60, "pr-reviewer", "agent",
			trust.NewResult(true, "author allowlist"), false, 500, 100,
			pkg.Exclusion{},
		)
		Expect(cmd.Body).To(ContainSubstring("/trigger?url="))
		Expect(cmd.Body).To(ContainSubstring("force=true"))
		// A parked publish records nothing as in flight, so the forced run the
		// body recommends is not suppressed. The old body told the operator to
		// wait an hour or restart the watcher — that workaround is the defect
		// this fix removes, and must not come back.
		Expect(cmd.Body).NotTo(ContainSubstring("suppressed for up to an hour"))
		Expect(cmd.Body).NotTo(ContainSubstring("restart the watcher"))
		Expect(cmd.Body).NotTo(ContainSubstring("Wait out that hour"))
		Expect(cmd.Body).To(ContainSubstring("not suppressed"))
		Expect(cmd.Body).NotTo(ContainSubstring("edit the frontmatter:"))
		// The URL is present exactly once, as a standalone line: the remedy
		// points at that line instead of repeating the URL.
		Expect(strings.Count(cmd.Body, "https://github.com/owner/repo/pull/1")).To(Equal(1))
		Expect(cmd.Body).To(MatchRegexp(`(?m)^https://github\.com/owner/repo/pull/1$`))
		// The two sentences that made the remedy unconstructible are gone.
		Expect(cmd.Body).NotTo(ContainSubstring("Do not paste the URL into this record"))
		Expect(cmd.Body).NotTo(ContainSubstring("carries no PR URL"))
	})

	It("untrusted body names TRUSTED_AUTHORS, not a frontmatter edit", func() {
		cmd := pkg.BuildCreateCommand(
			makePR("unknown-user"), makeOversized(), "00000000-0000-0000-0000-000000000018",
			"dev", 80, 60, "pr-reviewer", "agent",
			trust.NewResult(false, "author not in allowlist"), false, 500, 100,
			pkg.Exclusion{},
		)
		Expect(cmd.Body).To(ContainSubstring("TRUSTED_AUTHORS"))
		Expect(cmd.Body).To(ContainSubstring("A forced re-trigger also fails"))
		// The lever must name what actually works once trust is granted: a new
		// push or a forced /trigger. A plain /trigger recomputes the same title
		// for the same SHA, so create-if-not-exists dedupes it.
		Expect(cmd.Body).To(ContainSubstring("restart the watcher"))
		Expect(cmd.Body).To(ContainSubstring("a forced `/trigger`"))
		Expect(cmd.Body).To(ContainSubstring("A plain `/trigger` for this same SHA does not"))
		// Same retry-guard caveat as the park body, plus the oversized
		// interaction: once trust is granted a new SHA still parks.
		Expect(cmd.Body).To(ContainSubstring("suppressed as in-flight"))
		Expect(cmd.Body).To(ContainSubstring("only the forced `/trigger` path applies"))
		Expect(cmd.Body).NotTo(ContainSubstring("next push or trigger"))
		Expect(cmd.Body).NotTo(ContainSubstring("To auto-process this PR"))
		Expect(cmd.Body).NotTo(ContainSubstring("https://github.com/owner/repo/pull/1"))
	})

	It("trusted oversized author with thresholds disabled — reviews normally", func() {
		cmd := pkg.BuildCreateCommand(
			makePR("trusted-user"), makeOversized(), "00000000-0000-0000-0000-000000000012",
			"dev", 80, 60, "pr-reviewer", "agent",
			trust.NewResult(true, "author allowlist"), false, 0, 0,
			pkg.Exclusion{},
		)
		Expect(cmd.Frontmatter["phase"]).To(Equal("planning"))
		Expect(cmd.Frontmatter["assignee"]).To(Equal("pr-reviewer-agent"))
		Expect(cmd.Body).NotTo(ContainSubstring("Oversized PR"))
	})

	It("trusted author at the threshold — reviews normally (strictly over)", func() {
		details := makeOversized()
		details.Additions = 500 // exactly at the additions limit
		cmd := pkg.BuildCreateCommand(
			makePR("trusted-user"), details, "00000000-0000-0000-0000-000000000013",
			"dev", 80, 60, "pr-reviewer", "agent",
			trust.NewResult(true, "author allowlist"), false, 500, 100,
			pkg.Exclusion{},
		)
		Expect(cmd.Frontmatter["phase"]).To(Equal("planning"))
	})

	It("forced re-review bypasses the park", func() {
		cmd := pkg.BuildCreateCommand(
			makePR("trusted-user"), makeOversized(), "00000000-0000-0000-0000-000000000014",
			"dev", 80, 60, "pr-reviewer", "agent",
			trust.NewResult(true, "author allowlist"), true, 500, 100,
			pkg.Exclusion{},
		)
		Expect(cmd.Frontmatter["phase"]).To(Equal("planning"))
		Expect(cmd.Frontmatter["assignee"]).To(Equal("pr-reviewer-agent"))
	})

	It("untrusted oversized author — keeps the untrusted body, not the park body", func() {
		cmd := pkg.BuildCreateCommand(
			makePR("unknown-user"), makeOversized(), "00000000-0000-0000-0000-000000000015",
			"dev", 80, 60, "pr-reviewer", "agent",
			trust.NewResult(false, "author not in allowlist"), false, 500, 100,
			pkg.Exclusion{},
		)
		Expect(cmd.Frontmatter["phase"]).To(Equal("human_review"))
		Expect(cmd.Frontmatter["assignee"]).To(Equal(""))
		Expect(cmd.Body).To(ContainSubstring("Untrusted author"))
		Expect(cmd.Body).NotTo(ContainSubstring("Oversized PR"))
	})

	// The two shapes below are the measured incidents this feature exists for.
	// trading#278: 827 additions / 6 files, of which 499 additions across 3
	// files were dark-factory artifacts — only ~328 lines were reviewable.
	// trading#259: 2481 additions, ~62% artifacts — still oversized net of
	// exclusion, and must keep parking.
	It("PR #278 shape — excluded artifacts bring it under the limit, reviews", func() {
		details := pkg.PRDetails{
			HeadSHA:      "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
			CloneURL:     "https://github.com/bborbe/trading.git",
			BaseRef:      "master",
			Additions:    827,
			ChangedFiles: 6,
		}
		cmd := pkg.BuildCreateCommand(
			makePR("trusted-user"), details, "00000000-0000-0000-0000-000000000016",
			"dev", 80, 60, "pr-reviewer", "agent",
			trust.NewResult(true, "author allowlist"), false, 500, 100,
			pkg.Exclusion{Additions: 499, Files: 3},
		)
		Expect(cmd.Frontmatter["phase"]).To(Equal("planning"))
		Expect(cmd.Frontmatter["assignee"]).To(Equal("pr-reviewer-agent"))
		Expect(cmd.Body).NotTo(ContainSubstring("Oversized PR"))
		Expect(cmd.Body).To(
			ContainSubstring("499 additions across 3 files excluded by `.reviewignore`"),
		)
	})

	It("PR #259 shape — still oversized net of exclusion, parks", func() {
		details := pkg.PRDetails{
			HeadSHA:      "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb",
			CloneURL:     "https://github.com/bborbe/trading.git",
			BaseRef:      "master",
			Additions:    2481,
			ChangedFiles: 37,
		}
		cmd := pkg.BuildCreateCommand(
			makePR("trusted-user"), details, "00000000-0000-0000-0000-000000000017",
			"dev", 80, 60, "pr-reviewer", "agent",
			trust.NewResult(true, "author allowlist"), false, 500, 100,
			pkg.Exclusion{Additions: 1500, Files: 20},
		)
		Expect(cmd.Frontmatter["phase"]).To(Equal("human_review"))
		Expect(cmd.Body).To(ContainSubstring("Oversized PR"))
		// The park reports the REVIEWABLE size, not the raw diff size.
		Expect(cmd.Body).To(ContainSubstring("981 added lines"))
		Expect(cmd.Body).To(ContainSubstring("17 changed files"))
		Expect(cmd.Body).To(
			ContainSubstring("1500 additions across 20 files excluded by `.reviewignore`"),
		)
	})

	It("exclusion larger than the PR totals clamps at zero, never parks on a negative", func() {
		cmd := pkg.BuildCreateCommand(
			makePR("trusted-user"), makeOversized(), "00000000-0000-0000-0000-000000000018",
			"dev", 80, 60, "pr-reviewer", "agent",
			trust.NewResult(true, "author allowlist"), false, 500, 100,
			pkg.Exclusion{Additions: 9999, Files: 9999},
		)
		Expect(cmd.Frontmatter["phase"]).To(Equal("planning"))
	})
})

var _ = Describe("ComputeExclusion", func() {
	files := []pkg.PRFile{
		{Filename: "prompts/completed/151.md", Additions: 195},
		{Filename: "prompts/completed/152.md", Additions: 170},
		{Filename: "specs/in-progress/021.md", Additions: 151},
		{Filename: "core/signal/finder.py", Additions: 328},
		{Filename: ".reviewignore", Additions: 4},
	}

	It("sums additions and files for matched paths only", func() {
		matcher := reviewignore.Parse([]byte("prompts/\nspecs/\n"))
		Expect(pkg.ComputeExclusion(files, matcher)).To(Equal(
			pkg.Exclusion{Additions: 516, Files: 3, TotalAdditions: 848, TotalFiles: 5},
		))
	})

	It("never counts .reviewignore itself, even when the file names itself", func() {
		matcher := reviewignore.Parse([]byte("prompts/\nspecs/\n.reviewignore\n"))
		exclusion := pkg.ComputeExclusion(files, matcher)
		Expect(exclusion).To(Equal(
			pkg.Exclusion{Additions: 516, Files: 3, TotalAdditions: 848, TotalFiles: 5},
		))
		// 4 additions from .reviewignore stay counted toward the gate.
		Expect(exclusion.Additions).NotTo(Equal(520))
	})

	It("returns the zero exclusion for a nil matcher", func() {
		Expect(pkg.ComputeExclusion(files, nil)).To(Equal(pkg.Exclusion{}))
		Expect(pkg.ComputeExclusion(files, nil).Empty()).To(BeTrue())
	})

	It("returns the zero exclusion when nothing matches", func() {
		matcher := reviewignore.Parse([]byte("nonexistent/\n"))
		Expect(pkg.ComputeExclusion(files, matcher).Empty()).To(BeTrue())
	})
})
