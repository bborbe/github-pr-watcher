// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package command_test

import (
	"context"
	"encoding/json"

	taskmocks "github.com/bborbe/agent/mocks"
	cdb "github.com/bborbe/cqrs/cdb"
	"github.com/bborbe/errors"
	"github.com/bborbe/github-pr-watcher/mocks"
	"github.com/bborbe/github-pr-watcher/pkg"
	"github.com/bborbe/github-pr-watcher/pkg/command"
	"github.com/bborbe/github-pr-watcher/pkg/filter"
	"github.com/bborbe/github-pr-watcher/pkg/trust"
	libtime "github.com/bborbe/time"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/bborbe/maintainer/maintainerconfig"
)

var _ = Describe("TriggerPRReviewCommand Mention field", func() {
	It("round-trips the mention marker on the wire", func() {
		raw, err := json.Marshal(command.TriggerPRReviewCommand{
			URL: validPRURL, Mention: true, Force: true,
		})
		Expect(err).NotTo(HaveOccurred())
		Expect(string(raw)).To(ContainSubstring(`"mention":true`))

		var decoded command.TriggerPRReviewCommand
		Expect(json.Unmarshal(raw, &decoded)).To(Succeed())
		Expect(decoded.Mention).To(BeTrue())
	})

	It("omits the marker when unset, so older messages and newer ones agree", func() {
		raw, err := json.Marshal(command.TriggerPRReviewCommand{URL: validPRURL})
		Expect(err).NotTo(HaveOccurred())
		Expect(string(raw)).NotTo(ContainSubstring("mention"))

		var decoded command.TriggerPRReviewCommand
		Expect(json.Unmarshal([]byte(`{"url":"`+validPRURL+`"}`), &decoded)).To(Succeed())
		Expect(decoded.Mention).To(BeFalse())
	})
})

var _ = Describe("trigger executor and mention mode", func() {
	var (
		ctx          context.Context
		ghClient     *mocks.GitHubClient
		createSender *taskmocks.TaskCreateCommandSender
		metrics      *mocks.Metrics
		retryGuard   *mocks.RetryGuard
		coalescer    *mocks.Coalescer
		details      pkg.PRDetails

		// The production shape of the two chains: the mention chain is the
		// task-creation chain without its draft and WIP-title members.
		taskCreationFilter filter.TaskCreationFilter
		mentionFilter      filter.TaskCreationFilter

		webhookCmd       command.TriggerPRReviewCommand
		operatorCmd      command.TriggerPRReviewCommand
		operatorForceCmd command.TriggerPRReviewCommand
		mentionCmd       command.TriggerPRReviewCommand
	)

	mentionMode := func() maintainerconfig.MaintainerConfig {
		return maintainerconfig.MaintainerConfig{
			PrReviewer: maintainerconfig.PrReviewerConfig{
				TriggerMode: maintainerconfig.MentionTriggerMode,
			},
		}
	}

	run := func(cmd command.TriggerPRReviewCommand) error {
		ghClient.GetPRDetailsReturns(details, nil)
		_, _, err := command.RunTriggerPRReview(
			ctx,
			nil,
			newCommandObject(cmd),
			ghClient, createSender, taskCreationFilter, mentionFilter,
			trust.NewAuthorAllowlist([]string{"bborbe"}),
			nil,
			"dev", 80, 200, "", "", "", 0, 0,
			metrics,
			retryGuard,
			nil,
			coalescer,
			libtime.NewCurrentDateTime())
		return err
	}

	publishedLabels := func() []string {
		labels := make([]string, 0, metrics.IncPRPublishedCallCount())
		for i := 0; i < metrics.IncPRPublishedCallCount(); i++ {
			labels = append(labels, metrics.IncPRPublishedArgsForCall(i))
		}
		return labels
	}

	expectSkipped := func(err error) {
		Expect(errors.Is(err, cdb.ErrCommandObjectSkipped)).To(BeTrue(),
			"expected ErrCommandObjectSkipped, got %v", err)
		Expect(createSender.SendCommandCallCount()).To(Equal(0))
	}

	expectPublished := func(err error) {
		Expect(err).NotTo(HaveOccurred())
		Expect(createSender.SendCommandCallCount()).To(Equal(1))
	}

	BeforeEach(func() {
		ctx = context.Background()
		ghClient = new(mocks.GitHubClient)
		createSender = new(taskmocks.TaskCreateCommandSender)
		metrics = new(mocks.Metrics)
		retryGuard = new(mocks.RetryGuard)
		coalescer = new(mocks.Coalescer)
		details = pkg.PRDetails{
			HeadSHA:     "abc123",
			CloneURL:    "https://github.com/bborbe/repo.git",
			BaseRef:     "main",
			AuthorLogin: "bborbe",
			Title:       "Feature: add support",
		}

		botAuthors := filter.NewBotAuthorFilter([]string{"dependabot[bot]"})
		taskCreationFilter = filter.TaskCreationFilters{
			filter.NewDraftFilter(),
			botAuthors,
			filter.NewWIPTitleFilter(),
		}
		mentionFilter = filter.TaskCreationFilters{botAuthors}

		webhookCmd = command.TriggerPRReviewCommand{URL: validPRURL, Webhook: true}
		operatorCmd = command.TriggerPRReviewCommand{URL: validPRURL}
		operatorForceCmd = command.TriggerPRReviewCommand{URL: validPRURL, Force: true}
		mentionCmd = command.TriggerPRReviewCommand{URL: validPRURL, Mention: true, Force: true}
	})

	Context("repo in mention mode", func() {
		BeforeEach(func() {
			ghClient.GetMaintainerConfigReturns(mentionMode(), nil)
		})

		It("suppresses a webhook command", func() {
			expectSkipped(run(webhookCmd))

			Expect(publishedLabels()).To(Equal([]string{"mention_mode"}))
			_, owner, repo := ghClient.GetMaintainerConfigArgsForCall(0)
			Expect(owner).To(Equal("bborbe"))
			Expect(repo).To(Equal("repo"))
		})

		It("names the mode in the skip error", func() {
			err := run(webhookCmd)

			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("mention mode"))
		})

		It("releases the webhook handler's claim on the head", func() {
			expectSkipped(run(webhookCmd))

			Expect(coalescer.ReleaseCallCount()).To(Equal(1))
			key, releasedHead := coalescer.ReleaseArgsForCall(0)
			Expect(key.String()).To(Equal("bborbe/repo#42"))
			Expect(releasedHead).To(Equal("abc123"))
		})

		It("suppresses a forced webhook command too", func() {
			webhookCmd.Force = true

			expectSkipped(run(webhookCmd))
		})

		It("never touches the retry guard for a suppressed command", func() {
			expectSkipped(run(webhookCmd))

			Expect(retryGuard.CheckCallCount()).To(Equal(0))
			Expect(retryGuard.RecordCallCount()).To(Equal(0))
		})

		It("publishes an operator /trigger command", func() {
			expectPublished(run(operatorCmd))

			Expect(coalescer.ReleaseCallCount()).To(Equal(0))
			Expect(publishedLabels()).To(Equal([]string{"create"}))
		})

		It("publishes a forced operator /trigger command", func() {
			expectPublished(run(operatorForceCmd))
		})

		It("publishes a mention command", func() {
			expectPublished(run(mentionCmd))

			Expect(coalescer.ReleaseCallCount()).To(Equal(0))
			Expect(publishedLabels()).To(Equal([]string{"create"}))
		})

		It("does not read the mode for a mention", func() {
			expectPublished(run(mentionCmd))

			Expect(ghClient.GetMaintainerConfigCallCount()).To(Equal(0))
		})

		It("does not read the mode for an operator /trigger command", func() {
			expectPublished(run(operatorCmd))

			Expect(ghClient.GetMaintainerConfigCallCount()).To(Equal(0))
		})

		It("still skips a webhook command the filter rejects, without reading the mode", func() {
			details.IsDraft = true

			expectSkipped(run(webhookCmd))

			Expect(publishedLabels()).To(Equal([]string{"skipped"}))
			Expect(ghClient.GetMaintainerConfigCallCount()).To(Equal(0))
		})
	})

	Context("repo in automatic mode", func() {
		It("publishes a webhook command and keeps its claim", func() {
			expectPublished(run(webhookCmd))

			Expect(coalescer.ReleaseCallCount()).To(Equal(0))
			Expect(publishedLabels()).To(Equal([]string{"create"}))
		})

		It("publishes a webhook command when triggerMode is spelled out as automatic", func() {
			ghClient.GetMaintainerConfigReturns(maintainerconfig.MaintainerConfig{
				PrReviewer: maintainerconfig.PrReviewerConfig{
					TriggerMode: maintainerconfig.AutomaticTriggerMode,
				},
			}, nil)

			expectPublished(run(webhookCmd))
		})

		It("publishes an operator /trigger command", func() {
			expectPublished(run(operatorCmd))
		})

		It("publishes a mention command", func() {
			expectPublished(run(mentionCmd))
		})
	})

	Context("mode cannot be read", func() {
		It("fails open and publishes the webhook command", func() {
			// The returned config says mention on purpose: the error wins.
			ghClient.GetMaintainerConfigReturns(mentionMode(), errors.New(ctx, "github 502"))

			expectPublished(run(webhookCmd))

			Expect(coalescer.ReleaseCallCount()).To(Equal(0))
			Expect(publishedLabels()).To(Equal([]string{"create"}))
		})
	})

	Context("draft and WIP-title bypass", func() {
		Context("draft PR", func() {
			BeforeEach(func() { details.IsDraft = true })

			It("is reviewed on a mention", func() {
				expectPublished(run(mentionCmd))
			})

			It("is still skipped for a webhook command", func() {
				expectSkipped(run(webhookCmd))
			})

			It("is still skipped for an operator /trigger command", func() {
				expectSkipped(run(operatorCmd))
			})

			It("is still skipped for a forced operator /trigger command", func() {
				expectSkipped(run(operatorForceCmd))
			})
		})

		Context("WIP-titled PR", func() {
			BeforeEach(func() { details.Title = "WIP: half done" })

			It("is reviewed on a mention", func() {
				expectPublished(run(mentionCmd))
			})

			It("is still skipped for a webhook command", func() {
				expectSkipped(run(webhookCmd))
			})

			It("is still skipped for an operator /trigger command", func() {
				expectSkipped(run(operatorCmd))
			})
		})

		It("reviews a draft, WIP-titled PR of a mention-mode repo on a mention", func() {
			ghClient.GetMaintainerConfigReturns(mentionMode(), nil)
			details.IsDraft = true
			details.Title = "WIP: half done"

			expectPublished(run(mentionCmd))
		})

		It("keeps the bot-author filter in front of a mention", func() {
			details.AuthorLogin = "dependabot[bot]"

			expectSkipped(run(mentionCmd))

			Expect(publishedLabels()).To(Equal([]string{"skipped"}))
		})

		It("keeps the PR-author trust check in front of a mention", func() {
			details.AuthorLogin = "mallory"

			expectSkipped(run(mentionCmd))
		})
	})

	Context("repeated mention on an unchanged head", func() {
		It("publishes under a salted task id with a retry-marked title", func() {
			expectPublished(run(mentionCmd))

			_, created := createSender.SendCommandArgsForCall(0)
			deterministic := pkg.DeriveTaskID("bborbe", "repo", 42, "abc123").String()
			Expect(string(created.TaskIdentifier)).NotTo(Equal(deterministic))
			Expect(created.Title).To(ContainSubstring("retry-"))
		})

		It("consults the in-flight guard, which drops a duplicate", func() {
			retryGuard.CheckReturns(
				pkg.RetryGuardDecision{},
				errors.Wrapf(ctx, cdb.ErrCommandObjectSkipped, "review in flight"),
			)

			expectSkipped(run(mentionCmd))

			Expect(retryGuard.CheckCallCount()).To(Equal(1))
		})
	})
})
