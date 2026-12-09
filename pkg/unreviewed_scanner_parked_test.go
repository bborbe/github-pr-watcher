// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg_test

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"github.com/bborbe/errors"
	"github.com/bborbe/github-pr-watcher/mocks"
	"github.com/bborbe/github-pr-watcher/pkg"
	"github.com/bborbe/github-pr-watcher/pkg/filter"
	"github.com/bborbe/github-pr-watcher/pkg/reviewignore"
	"github.com/bborbe/github-pr-watcher/pkg/trust"
	libtime "github.com/bborbe/time"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

var _ = Describe("pkg.UnreviewedScanner parked PR metric", func() {
	var (
		ctx             context.Context
		cancel          context.CancelFunc
		ghClient        *mocks.GitHubClient
		publisher       *mocks.TaskPublisher
		fakeMetrics     *mocks.Metrics
		now             libtime.DateTime
		currentDateTime libtime.CurrentDateTimeGetter
		tmpDir          string
		ledgerPath      string
	)

	BeforeEach(func() {
		ctx, cancel = context.WithCancel(context.Background())
		ghClient = new(mocks.GitHubClient)
		publisher = new(mocks.TaskPublisher)
		publisher.PublishCreateReturns(true)
		publisher.PublishRedriveReturns(true)
		fakeMetrics = new(mocks.Metrics)
		now = libtime.DateTime(time.Date(2026, 3, 1, 12, 0, 0, 0, time.UTC))
		currentDateTime = libtime.CurrentDateTimeGetterFunc(
			func() libtime.DateTime { return now },
		)
		var err error
		tmpDir, err = os.MkdirTemp("", "unreviewed-parked-*")
		Expect(err).NotTo(HaveOccurred())
		ledgerPath = filepath.Join(tmpDir, "park-ledger.json")
	})

	AfterEach(func() {
		cancel()
		_ = os.RemoveAll(tmpDir)
	})

	openPR := func(number int, updatedAt libtime.DateTime) pkg.PullRequest {
		return pkg.PullRequest{
			Number:      number,
			Owner:       "bborbe",
			Repo:        "repo",
			Title:       "feat: something",
			HTMLURL:     fmt.Sprintf("https://github.com/bborbe/repo/pull/%d", number),
			AuthorLogin: "alice",
			UpdatedAt:   updatedAt,
		}
	}

	searchOpenReturns := func(prs ...pkg.PullRequest) {
		ghClient.SearchOpenPRsReturns(pkg.SearchResult{
			PullRequests:  prs,
			RateRemaining: 100,
		}, nil)
	}

	defaultFilter := func() filter.TaskCreationFilter {
		return filter.TaskCreationFilters{
			filter.NewDraftFilter(),
			filter.NewBotAuthorFilter([]string{"dependabot[bot]"}),
			filter.NewRepoAllowlistFilter([]string{"github.com/bborbe/*"}),
		}
	}

	cfg := func() pkg.UnreviewedConfig {
		return pkg.UnreviewedConfig{
			Logins:    []string{"octopus-pr-reviewer"},
			Threshold: 30 * libtime.Minute,
			RetryMax:  3,
		}
	}

	// newScanner wires a ledger at the shared path. maxAdditions is 10, so a PR
	// with more than 10 added lines is oversized; the default GetReviewIgnore
	// fake returns (nil, nil), so the exclusion is empty.
	newScanner := func() pkg.UnreviewedScanner {
		return pkg.NewUnreviewedScanner(
			ghClient, publisher, pkg.NewDispatchLedger(), fakeMetrics, currentDateTime,
			"bborbe", defaultFilter(), trust.NewAuthorAllowlist([]string{"alice"}),
			"override-review", 10, 0, cfg(),
			pkg.WithParkLedger(pkg.NewParkLedger(ledgerPath)),
		)
	}

	details := func(sha string, additions int) pkg.PRDetails {
		return pkg.PRDetails{
			HeadSHA:      sha,
			Additions:    additions,
			ChangedFiles: 1,
			CloneURL:     "https://github.com/bborbe/repo.git",
			BaseRef:      "master",
		}
	}

	type ledgerEntry struct {
		Start    string `json:"start"`
		SHA      string `json:"sha"`
		Retained bool   `json:"retained"`
	}
	readLedger := func() map[string]ledgerEntry {
		data, err := os.ReadFile(ledgerPath)
		Expect(err).NotTo(HaveOccurred())
		var file struct {
			Entries map[string]ledgerEntry `json:"entries"`
		}
		Expect(json.Unmarshal(data, &file)).To(Succeed())
		return file.Entries
	}

	It("publishes a parked oversized PR with its age", func() {
		searchOpenReturns(openPR(42, now.Add(-libtime.Hour)))
		ghClient.GetPRDetailsReturns(details("sha-a", 20), nil)

		newScanner().Scan(ctx)

		Expect(fakeMetrics.SetParkedPRsCallCount()).To(Equal(1))
		parked := fakeMetrics.SetParkedPRsArgsForCall(0)
		Expect(parked).To(HaveLen(1))
		Expect(parked[0].Repo).To(Equal("bborbe/repo"))
		Expect(parked[0].Number).To(Equal(42))
		Expect(parked[0].AgeSeconds).To(BeNumerically("~", 3600, 60))

		entries := readLedger()
		Expect(entries).To(HaveKey("bborbe/repo#42"))
		Expect(entries["bborbe/repo#42"].SHA).To(Equal("sha-a"))
	})

	It("does not reset the age when a comment moves updated-at", func() {
		searchOpenReturns(openPR(42, now.Add(-libtime.Hour)))
		ghClient.GetPRDetailsReturns(details("sha-a", 20), nil)
		newScanner().Scan(ctx)

		// A comment moves updated-at but leaves the head SHA unchanged.
		searchOpenReturns(openPR(42, now))
		ghClient.GetPRDetailsReturns(details("sha-a", 20), nil)
		newScanner().Scan(ctx)

		Expect(fakeMetrics.SetParkedPRsCallCount()).To(Equal(2))
		parked := fakeMetrics.SetParkedPRsArgsForCall(1)
		Expect(parked).To(HaveLen(1))
		Expect(parked[0].AgeSeconds).To(BeNumerically("~", 3600, 60))
	})

	It("clears the series within one scan when a push brings it under the limit", func() {
		searchOpenReturns(openPR(42, now.Add(-libtime.Hour)))
		ghClient.GetPRDetailsReturns(details("sha-a", 20), nil)
		newScanner().Scan(ctx)
		Expect(fakeMetrics.SetParkedPRsArgsForCall(0)).To(HaveLen(1))

		// A push moves updated-at and changes the head SHA; the new diff is
		// under the size limit.
		searchOpenReturns(openPR(42, now))
		ghClient.GetPRDetailsReturns(details("sha-b", 2), nil)
		newScanner().Scan(ctx)

		Expect(fakeMetrics.SetParkedPRsCallCount()).To(Equal(2))
		Expect(fakeMetrics.SetParkedPRsArgsForCall(1)).To(BeEmpty())
		Expect(readLedger()).NotTo(HaveKey("bborbe/repo#42"))
	})

	It("publishes a salted review when a .reviewignore unparks the PR at the same SHA", func() {
		// Scan 1: raw-oversized with no exclusion, so the PR parks and its park
		// record takes the deterministic review title path.
		searchOpenReturns(openPR(42, now.Add(-libtime.Hour)))
		ghClient.GetPRDetailsReturns(details("sha-a", 20), nil)
		ghClient.GetReviewIgnoreReturns(reviewignore.Parse(nil), nil)
		scanner := newScanner()
		scanner.Scan(ctx)
		Expect(publisher.PublishCreateCallCount()).To(Equal(1))
		Expect(readLedger()).To(HaveKey("bborbe/repo#42"))

		// Scan 2: a .reviewignore lands on the default branch. Same head SHA,
		// now under the limit — the park record still owns the title path, so a
		// plain publish would be rejected with ErrTaskAlreadyExists.
		ghClient.GetReviewIgnoreReturns(reviewignore.Parse([]byte("vendor/\n")), nil)
		ghClient.ListPRFilesReturns([]pkg.PRFile{
			{Filename: "vendor/big.go", Additions: 15},
		}, nil)
		ghClient.ListReviewsReturns(nil, nil)
		scanner.Scan(ctx)

		Expect(publisher.PublishCreateCallCount()).To(Equal(1)) // the park record from scan 1
		Expect(publisher.PublishRedriveCallCount()).To(Equal(1))
		_, pr, taskID, superseded, _ := publisher.PublishRedriveArgsForCall(0)
		Expect(pr.Number).To(Equal(42))
		Expect(superseded).To(Equal(pkg.DeriveTaskID("bborbe", "repo", 42, "sha-a").String()))
		Expect(taskID).To(Equal(
			pkg.DeriveTaskIDForce("bborbe", "repo", 42, "sha-a", "unparked").String(),
		))
		Expect(taskID).NotTo(Equal(superseded))
	})

	It("keeps the salted title after a restart, from the retained park entry", func() {
		// Scan 1 parks; scan 2 unparks at the same SHA and publishes salted,
		// retaining the park entry instead of dropping it.
		searchOpenReturns(openPR(42, now.Add(-libtime.Hour)))
		ghClient.GetPRDetailsReturns(details("sha-a", 20), nil)
		ghClient.GetReviewIgnoreReturns(reviewignore.Parse(nil), nil)
		newScanner().Scan(ctx)

		ghClient.GetReviewIgnoreReturns(reviewignore.Parse([]byte("vendor/\n")), nil)
		ghClient.ListPRFilesReturns([]pkg.PRFile{
			{Filename: "vendor/big.go", Additions: 15},
		}, nil)
		ghClient.ListReviewsReturns(nil, nil)
		newScanner().Scan(ctx)
		Expect(publisher.PublishRedriveCallCount()).To(Equal(1))
		Expect(fakeMetrics.SetParkedPRsArgsForCall(1)).To(BeEmpty())
		Expect(readLedger()).To(HaveKey("bborbe/repo#42"))
		Expect(readLedger()["bborbe/repo#42"].Retained).To(BeTrue())

		// Pod restart: a fresh scanner reads the ledger file, so the retained
		// entry still keeps the publish salted instead of re-sending the
		// deterministic title.
		newScanner().Scan(ctx)
		Expect(publisher.PublishCreateCallCount()).To(Equal(1)) // only the park record from scan 1
		Expect(publisher.PublishRedriveCallCount()).To(Equal(2))
	})

	It("publishes the park record on every scan so a missing record is reconciled", func() {
		searchOpenReturns(openPR(42, now.Add(-libtime.Hour)))
		ghClient.GetPRDetailsReturns(details("sha-a", 20), nil)
		ghClient.GetReviewIgnoreReturns(reviewignore.Parse(nil), nil)
		scanner := newScanner()
		scanner.Scan(ctx)
		scanner.Scan(ctx)
		// The controller dedups on the title path, so a repeat publish is a
		// no-op for a record that exists and the heal for one that does not.
		Expect(publisher.PublishCreateCallCount()).To(Equal(2))
	})

	It("clears the series when the PR is closed", func() {
		searchOpenReturns(openPR(42, now.Add(-libtime.Hour)))
		ghClient.GetPRDetailsReturns(details("sha-a", 20), nil)
		newScanner().Scan(ctx)

		searchOpenReturns()
		newScanner().Scan(ctx)

		Expect(fakeMetrics.SetParkedPRsCallCount()).To(Equal(2))
		Expect(fakeMetrics.SetParkedPRsArgsForCall(1)).To(BeEmpty())
	})

	It("leaves the previous values when a scan aborts", func() {
		searchOpenReturns(openPR(42, now.Add(-libtime.Hour)))
		ghClient.GetPRDetailsReturns(details("sha-a", 20), nil)
		newScanner().Scan(ctx)
		Expect(fakeMetrics.SetParkedPRsCallCount()).To(Equal(1))

		searchOpenReturns(openPR(42, now))
		ghClient.GetPRDetailsReturns(pkg.PRDetails{}, errors.Errorf(ctx, "boom"))
		newScanner().Scan(ctx)

		Expect(fakeMetrics.SetParkedPRsCallCount()).To(Equal(1))
	})
})
