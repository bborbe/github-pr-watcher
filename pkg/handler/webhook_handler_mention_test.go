// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package handler_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"

	"github.com/bborbe/errors"
	"github.com/bborbe/github-pr-watcher/mocks"
	"github.com/bborbe/github-pr-watcher/pkg/command"
	"github.com/bborbe/github-pr-watcher/pkg/handler"
	libhttp "github.com/bborbe/http"
	libtime "github.com/bborbe/time"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

var _ = Describe("WebhookHandler mention trigger", func() {
	const (
		prURL      = "https://github.com/bborbe/repo/pull/42"
		headSHA    = "0123456789abcdef0123456789abcdef01234567"
		askComment = "@ben-pr-review-agent please review"
	)

	var (
		ctx            context.Context
		sender         *mocks.TriggerPRReviewCommandSender
		statusSender   *mocks.SetDoNotMergeStatusCommandSender
		reviewSender   *mocks.SetDoNotMergeReviewCommandSender
		taskLinkSender *mocks.SetTaskLinkStatusCommandSender
		coalescer      *mocks.Coalescer
		metrics        *mocks.Metrics
		h              http.Handler
	)

	newHandler := func(mentionHandle string) http.Handler {
		return libhttp.NewErrorHandler(
			handler.NewWebhookHandler(
				sender,
				statusSender,
				reviewSender,
				taskLinkSender,
				coalescer,
				webhookTestSecret,
				mentionHandle,
				webhookTestMentionTrust(),
				metrics,
				libtime.NewCurrentDateTime(),
			),
		)
	}

	BeforeEach(func() {
		ctx = context.Background()
		sender = new(mocks.TriggerPRReviewCommandSender)
		statusSender = new(mocks.SetDoNotMergeStatusCommandSender)
		reviewSender = new(mocks.SetDoNotMergeReviewCommandSender)
		taskLinkSender = new(mocks.SetTaskLinkStatusCommandSender)
		coalescer = new(mocks.Coalescer)
		metrics = new(mocks.Metrics)
		h = newHandler(webhookTestMentionHandle)
	})

	// serve signs and delivers one webhook, returning the recorded response.
	serve := func(target http.Handler, event string, payload any) *httptest.ResponseRecorder {
		body, err := json.Marshal(payload)
		Expect(err).NotTo(HaveOccurred())
		req := httptest.NewRequest("POST", "/webhook/github-pr", strings.NewReader(string(body)))
		req.Header.Set("X-GitHub-Event", event)
		req.Header.Set("X-Hub-Signature-256", signBody(webhookTestSecret, body))
		resp := httptest.NewRecorder()
		target.ServeHTTP(resp, req)
		return resp
	}

	// issueComment builds an issue_comment delivery on a pull request.
	issueComment := func(action, actor, body string) map[string]any {
		return map[string]any{
			"action": action,
			"issue": map[string]any{
				"html_url":     prURL,
				"pull_request": map[string]any{"html_url": prURL},
			},
			"comment": map[string]any{
				"body": body,
				"user": map[string]any{"login": actor},
			},
		}
	}

	// reviewComment builds a pull_request_review_comment delivery.
	reviewComment := func(action, actor, body string) map[string]any {
		return map[string]any{
			"action":       action,
			"pull_request": map[string]any{"html_url": prURL},
			"comment": map[string]any{
				"body": body,
				"user": map[string]any{"login": actor},
			},
		}
	}

	// pullRequest builds a pull_request delivery. changes is added verbatim
	// when non-nil, as GitHub does on `edited`.
	pullRequest := func(action, actor, body string, changes map[string]any) map[string]any {
		payload := map[string]any{
			"action": action,
			"pull_request": map[string]any{
				"html_url": prURL,
				"head":     map[string]any{"sha": headSHA},
				"body":     body,
			},
			"sender": map[string]any{"login": actor},
		}
		if changes != nil {
			payload["changes"] = changes
		}
		return payload
	}

	bodyChangedFrom := func(previous string) map[string]any {
		return map[string]any{"body": map[string]any{"from": previous}}
	}

	// expectMentionCommand asserts exactly one command was published and that
	// it is the mention-triggered one.
	expectMentionCommand := func() {
		Expect(sender.SendCommandCallCount()).To(Equal(1))
		_, cmd := sender.SendCommandArgsForCall(0)
		Expect(cmd).To(Equal(command.TriggerPRReviewCommand{
			URL:     prURL,
			Mention: true,
			Force:   true,
		}))
	}

	deliveryResults := func() []string {
		results := make([]string, 0, metrics.IncWebhookDeliveryCallCount())
		for i := 0; i < metrics.IncWebhookDeliveryCallCount(); i++ {
			results = append(results, metrics.IncWebhookDeliveryArgsForCall(i))
		}
		return results
	}

	Context("issue_comment", func() {
		It("publishes a mention command for a trusted comment on a pull request", func() {
			resp := serve(
				h,
				"issue_comment",
				issueComment("created", webhookTestTrustedActor, askComment),
			)

			Expect(resp.Code).To(Equal(http.StatusAccepted))
			expectMentionCommand()
			Expect(deliveryResults()).To(Equal([]string{"mention"}))
			Expect(metrics.ObserveWebhookDispatchLatencyCallCount()).To(Equal(1))
		})

		It("publishes none of the pull_request gate commands", func() {
			serve(h, "issue_comment", issueComment("created", webhookTestTrustedActor, askComment))

			Expect(statusSender.SendCommandCallCount()).To(Equal(0))
			Expect(reviewSender.SendCommandCallCount()).To(Equal(0))
			Expect(taskLinkSender.SendCommandCallCount()).To(Equal(0))
		})

		It("never routes a mention through the coalescer", func() {
			serve(h, "issue_comment", issueComment("created", webhookTestTrustedActor, askComment))

			Expect(coalescer.PushCallCount()).To(Equal(0))
			Expect(coalescer.MarkEmittedCallCount()).To(Equal(0))
		})

		It("falls back to issue.html_url when issue.pull_request carries no html_url", func() {
			payload := issueComment("created", webhookTestTrustedActor, askComment)
			payload["issue"] = map[string]any{
				"html_url":     prURL,
				"pull_request": map[string]any{"url": "https://api.github.com/x"},
			}

			resp := serve(h, "issue_comment", payload)

			Expect(resp.Code).To(Equal(http.StatusAccepted))
			expectMentionCommand()
		})

		It("ignores a comment on a plain issue", func() {
			payload := issueComment("created", webhookTestTrustedActor, askComment)
			payload["issue"] = map[string]any{
				"html_url": "https://github.com/bborbe/repo/issues/7",
			}

			resp := serve(h, "issue_comment", payload)

			Expect(resp.Code).To(Equal(http.StatusOK))
			Expect(sender.SendCommandCallCount()).To(Equal(0))
			Expect(deliveryResults()).To(Equal([]string{"skip"}))
		})

		DescribeTable("ignores a comment that was not just created",
			func(action string) {
				resp := serve(
					h,
					"issue_comment",
					issueComment(action, webhookTestTrustedActor, askComment),
				)

				Expect(resp.Code).To(Equal(http.StatusOK))
				Expect(sender.SendCommandCallCount()).To(Equal(0))
				Expect(deliveryResults()).To(Equal([]string{"skip"}))
			},
			Entry("edited", "edited"),
			Entry("deleted", "deleted"),
		)

		It("acks an untrusted actor with 200, no command, counts skip", func() {
			resp := serve(h, "issue_comment", issueComment("created", "mallory", askComment))

			Expect(resp.Code).To(Equal(http.StatusOK))
			Expect(sender.SendCommandCallCount()).To(Equal(0))
			Expect(deliveryResults()).To(Equal([]string{"skip"}))
		})

		It("matches the trusted login exactly, case-sensitively", func() {
			resp := serve(h, "issue_comment", issueComment("created", "Bborbe", askComment))

			Expect(resp.Code).To(Equal(http.StatusOK))
			Expect(sender.SendCommandCallCount()).To(Equal(0))
		})

		It("returns 502 when the Kafka send fails", func() {
			sender.SendCommandReturns(errors.Errorf(ctx, "kafka down"))

			resp := serve(
				h,
				"issue_comment",
				issueComment("created", webhookTestTrustedActor, askComment),
			)

			Expect(resp.Code).To(Equal(http.StatusBadGateway))
			Expect(deliveryResults()).To(BeEmpty())
		})

		It("rejects a malformed payload with 400", func() {
			req := httptest.NewRequest("POST", "/webhook/github-pr", strings.NewReader("{nope"))
			req.Header.Set("X-GitHub-Event", "issue_comment")
			req.Header.Set("X-Hub-Signature-256", signBody(webhookTestSecret, []byte("{nope")))
			resp := httptest.NewRecorder()
			h.ServeHTTP(resp, req)

			Expect(resp.Code).To(Equal(http.StatusBadRequest))
			Expect(sender.SendCommandCallCount()).To(Equal(0))
		})

		It("publishes nothing when the mention handle is empty", func() {
			resp := serve(
				newHandler(""),
				"issue_comment",
				issueComment("created", webhookTestTrustedActor, askComment),
			)

			Expect(resp.Code).To(Equal(http.StatusOK))
			Expect(sender.SendCommandCallCount()).To(Equal(0))
		})
	})

	Context("handle matching", func() {
		DescribeTable("comment body",
			func(body string, expectMention bool) {
				resp := serve(
					h,
					"issue_comment",
					issueComment("created", webhookTestTrustedActor, body),
				)

				if expectMention {
					Expect(resp.Code).To(Equal(http.StatusAccepted))
					expectMentionCommand()
					return
				}
				Expect(resp.Code).To(Equal(http.StatusOK))
				Expect(sender.SendCommandCallCount()).To(Equal(0))
			},
			Entry("the handle alone", "@ben-pr-review-agent", true),
			Entry("the handle mid-sentence", "hey @ben-pr-review-agent have a look", true),
			Entry("the handle at the end of a line", "please review\n@ben-pr-review-agent\n", true),
			Entry("the handle before a full stop", "over to you, @ben-pr-review-agent.", true),
			Entry("the handle in parentheses", "(@ben-pr-review-agent)", true),
			Entry("the handle with a [bot] suffix", "@ben-pr-review-agent[bot] go", true),
			Entry("upper case", "@BEN-PR-REVIEW-AGENT review", true),
			Entry("mixed case", "@Ben-PR-Review-Agent review", true),
			Entry("a real mention after a longer handle",
				"@ben-pr-review-agent-2 no, @ben-pr-review-agent yes", true),
			Entry("no handle at all", "looks good to me", false),
			Entry("an empty body", "", false),
			Entry("the handle without the @", "ben-pr-review-agent please", false),
			Entry("a longer handle with a hyphen suffix", "@ben-pr-review-agent-2 review", false),
			Entry("a longer handle with a letter suffix", "@ben-pr-review-agents review", false),
			Entry("a longer handle with a digit suffix", "@ben-pr-review-agent2 review", false),
			Entry("a longer handle with an underscore suffix", "@ben-pr-review-agent_x", false),
			Entry("the handle glued to a preceding word", "mail@ben-pr-review-agent", false),
			Entry("a truncated handle", "@ben-pr-review", false),
		)
	})

	Context("pull_request_review_comment", func() {
		It("publishes a mention command for a trusted review comment", func() {
			resp := serve(
				h,
				"pull_request_review_comment",
				reviewComment("created", webhookTestTrustedActor, askComment),
			)

			Expect(resp.Code).To(Equal(http.StatusAccepted))
			expectMentionCommand()
			Expect(deliveryResults()).To(Equal([]string{"mention"}))
		})

		It("ignores a review comment without the handle", func() {
			resp := serve(
				h,
				"pull_request_review_comment",
				reviewComment("created", webhookTestTrustedActor, "nit: rename this"),
			)

			Expect(resp.Code).To(Equal(http.StatusOK))
			Expect(sender.SendCommandCallCount()).To(Equal(0))
			Expect(deliveryResults()).To(Equal([]string{"skip"}))
		})

		It("ignores a longer handle", func() {
			resp := serve(
				h,
				"pull_request_review_comment",
				reviewComment("created", webhookTestTrustedActor, "@ben-pr-review-agent-2"),
			)

			Expect(resp.Code).To(Equal(http.StatusOK))
			Expect(sender.SendCommandCallCount()).To(Equal(0))
		})

		It("matches the handle case-insensitively", func() {
			resp := serve(
				h,
				"pull_request_review_comment",
				reviewComment("created", webhookTestTrustedActor, "@Ben-Pr-Review-Agent"),
			)

			Expect(resp.Code).To(Equal(http.StatusAccepted))
			expectMentionCommand()
		})

		It("ignores an edited review comment", func() {
			resp := serve(
				h,
				"pull_request_review_comment",
				reviewComment("edited", webhookTestTrustedActor, askComment),
			)

			Expect(resp.Code).To(Equal(http.StatusOK))
			Expect(sender.SendCommandCallCount()).To(Equal(0))
		})

		It("acks an untrusted actor with 200, no command, counts skip", func() {
			resp := serve(
				h,
				"pull_request_review_comment",
				reviewComment("created", "mallory", askComment),
			)

			Expect(resp.Code).To(Equal(http.StatusOK))
			Expect(sender.SendCommandCallCount()).To(Equal(0))
			Expect(deliveryResults()).To(Equal([]string{"skip"}))
		})

		It("ignores a review comment without a pull request URL", func() {
			payload := reviewComment("created", webhookTestTrustedActor, askComment)
			delete(payload, "pull_request")

			resp := serve(h, "pull_request_review_comment", payload)

			Expect(resp.Code).To(Equal(http.StatusOK))
			Expect(sender.SendCommandCallCount()).To(Equal(0))
		})
	})

	Context("pull_request opened", func() {
		It("sends exactly one command, the mention one, when the body asks", func() {
			resp := serve(
				h,
				"pull_request",
				pullRequest("opened", webhookTestTrustedActor, askComment, nil),
			)

			Expect(resp.Code).To(Equal(http.StatusAccepted))
			expectMentionCommand()
			Expect(deliveryResults()).To(Equal([]string{"mention"}))
		})

		It("keeps every gate side effect of the delivery", func() {
			serve(
				h,
				"pull_request",
				pullRequest("opened", webhookTestTrustedActor, askComment, nil),
			)

			Expect(statusSender.SendCommandCallCount()).To(Equal(1))
			Expect(reviewSender.SendCommandCallCount()).To(Equal(1))
			Expect(taskLinkSender.SendCommandCallCount()).To(Equal(1))
			_, taskLinkCmd := taskLinkSender.SendCommandArgsForCall(0)
			Expect(taskLinkCmd.Body).To(Equal(askComment))
		})

		It("claims the head so the poll path does not publish a second review", func() {
			serve(
				h,
				"pull_request",
				pullRequest("opened", webhookTestTrustedActor, askComment, nil),
			)

			Expect(coalescer.MarkEmittedCallCount()).To(Equal(1))
			key, claimedHead, _ := coalescer.MarkEmittedArgsForCall(0)
			Expect(key.String()).To(Equal("bborbe/repo#42"))
			Expect(claimedHead).To(Equal(headSHA))
		})

		It("sends the automatic command when the body has no mention", func() {
			resp := serve(
				h,
				"pull_request",
				pullRequest("opened", webhookTestTrustedActor, "just a change", nil),
			)

			Expect(resp.Code).To(Equal(http.StatusAccepted))
			Expect(sender.SendCommandCallCount()).To(Equal(1))
			_, cmd := sender.SendCommandArgsForCall(0)
			Expect(cmd).To(Equal(command.TriggerPRReviewCommand{URL: prURL, Webhook: true}))
			Expect(deliveryResults()).To(Equal([]string{"success"}))
		})

		It("ignores a longer handle in the body and dispatches automatically", func() {
			serve(
				h,
				"pull_request",
				pullRequest("opened", webhookTestTrustedActor, "cc @ben-pr-review-agent-2", nil),
			)

			Expect(sender.SendCommandCallCount()).To(Equal(1))
			_, cmd := sender.SendCommandArgsForCall(0)
			Expect(cmd.Mention).To(BeFalse())
			Expect(cmd.Webhook).To(BeTrue())
		})

		It("falls back to the automatic command for an untrusted sender", func() {
			// The mention is ignored, not the delivery: an automatic-mode repo
			// must still get the review it always got for an opened PR.
			resp := serve(h, "pull_request", pullRequest("opened", "mallory", askComment, nil))

			Expect(resp.Code).To(Equal(http.StatusAccepted))
			Expect(sender.SendCommandCallCount()).To(Equal(1))
			_, cmd := sender.SendCommandArgsForCall(0)
			Expect(cmd).To(Equal(command.TriggerPRReviewCommand{URL: prURL, Webhook: true}))
		})

		It("returns 502 when the mention send fails", func() {
			sender.SendCommandReturns(errors.Errorf(ctx, "kafka down"))

			resp := serve(
				h,
				"pull_request",
				pullRequest("opened", webhookTestTrustedActor, askComment, nil),
			)

			Expect(resp.Code).To(Equal(http.StatusBadGateway))
			Expect(sender.SendCommandCallCount()).To(Equal(1))
			Expect(coalescer.MarkEmittedCallCount()).To(Equal(0))
		})
	})

	Context("pull_request edited", func() {
		It("publishes a mention command when the edit adds the handle to the body", func() {
			resp := serve(h, "pull_request", pullRequest(
				"edited", webhookTestTrustedActor, askComment, bodyChangedFrom("old text"),
			))

			Expect(resp.Code).To(Equal(http.StatusAccepted))
			expectMentionCommand()
			// The task-link gate still re-evaluates the edited body.
			Expect(taskLinkSender.SendCommandCallCount()).To(Equal(1))
			// An edit claims no head: it was dispatched when it was pushed.
			Expect(coalescer.MarkEmittedCallCount()).To(Equal(0))
		})

		It("publishes when the previous body was empty", func() {
			resp := serve(h, "pull_request", pullRequest(
				"edited", webhookTestTrustedActor, askComment, bodyChangedFrom(""),
			))

			Expect(resp.Code).To(Equal(http.StatusAccepted))
			expectMentionCommand()
		})

		It("publishes nothing when the previous body already carried the handle", func() {
			resp := serve(h, "pull_request", pullRequest(
				"edited", webhookTestTrustedActor, askComment+" again",
				bodyChangedFrom("@Ben-PR-Review-Agent first ask"),
			))

			Expect(resp.Code).To(Equal(http.StatusOK))
			Expect(sender.SendCommandCallCount()).To(Equal(0))
			Expect(deliveryResults()).To(Equal([]string{"skip"}))
		})

		It("publishes nothing on a title edit of a PR whose body mentions the handle", func() {
			resp := serve(h, "pull_request", pullRequest(
				"edited", webhookTestTrustedActor, askComment,
				map[string]any{"title": map[string]any{"from": "old title"}},
			))

			Expect(resp.Code).To(Equal(http.StatusOK))
			Expect(sender.SendCommandCallCount()).To(Equal(0))
			Expect(deliveryResults()).To(Equal([]string{"skip"}))
		})

		It("publishes nothing on an edit without a changes object", func() {
			resp := serve(
				h,
				"pull_request",
				pullRequest("edited", webhookTestTrustedActor, askComment, nil),
			)

			Expect(resp.Code).To(Equal(http.StatusOK))
			Expect(sender.SendCommandCallCount()).To(Equal(0))
		})

		It("publishes nothing when the edited body does not mention the handle", func() {
			resp := serve(h, "pull_request", pullRequest(
				"edited", webhookTestTrustedActor, "reworded", bodyChangedFrom("old text"),
			))

			Expect(resp.Code).To(Equal(http.StatusOK))
			Expect(sender.SendCommandCallCount()).To(Equal(0))
		})

		It("acks an untrusted sender with 200, no command, counts skip", func() {
			resp := serve(h, "pull_request", pullRequest(
				"edited", "mallory", askComment, bodyChangedFrom("old text"),
			))

			Expect(resp.Code).To(Equal(http.StatusOK))
			Expect(sender.SendCommandCallCount()).To(Equal(0))
			Expect(deliveryResults()).To(Equal([]string{"skip"}))
		})
	})

	Context("pull_request actions that do not read the body", func() {
		DescribeTable("dispatch automatically even when the body mentions the handle",
			func(action string) {
				// A noOp coalescer so `synchronize` reaches the leading edge.
				target := libhttp.NewErrorHandler(
					handler.NewWebhookHandler(
						sender, statusSender, reviewSender, taskLinkSender,
						noOpCoalescer(), webhookTestSecret,
						webhookTestMentionHandle, webhookTestMentionTrust(),
						metrics, libtime.NewCurrentDateTime(),
					),
				)

				resp := serve(
					target,
					"pull_request",
					pullRequest(action, webhookTestTrustedActor, askComment, nil),
				)

				Expect(resp.Code).To(Equal(http.StatusAccepted))
				Expect(sender.SendCommandCallCount()).To(Equal(1))
				_, cmd := sender.SendCommandArgsForCall(0)
				Expect(cmd).To(Equal(command.TriggerPRReviewCommand{URL: prURL, Webhook: true}))
			},
			Entry("synchronize", "synchronize"),
			Entry("reopened", "reopened"),
			Entry("ready_for_review", "ready_for_review"),
		)
	})
})
