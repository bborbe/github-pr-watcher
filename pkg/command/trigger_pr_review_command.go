// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package command

import (
	"context"

	"github.com/bborbe/cqrs/base"
	"github.com/bborbe/errors"
	"github.com/bborbe/validation"

	"github.com/bborbe/maintainer/prurl"
)

// TriggerPRReviewCommandOperation is the Kafka command operation for
// triggering a single-PR review. Wire string: "trigger-pr-review".
const TriggerPRReviewCommandOperation base.CommandOperation = "trigger-pr-review"

// TriggerPRReviewCommand is the payload for TriggerPRReviewCommandOperation.
// It is published to the github-pr watcher's request topic by the /trigger
// HTTP handler and consumed by the in-pod command consumer.
//
// URL is the GitHub PR URL the operator wants reviewed. Force, when true,
// causes the executor to derive a salted TaskIdentifier via
// pkg.DeriveTaskIDForce (microsecond-resolution time nonce) so the agent
// controller's vault-file dedup skip does NOT fire and a fresh review task
// is created for the same head SHA (spec 069).
type TriggerPRReviewCommand struct {
	URL string `json:"url"`
	// Force is the operator's explicit "review this now" request: it salts the
	// task identifier (bypassing controller dedupe) and bypasses the
	// oversized-PR park. It is NOT a webhook discriminator — the plain
	// /trigger endpoint also publishes Force=false.
	Force bool `json:"force,omitempty"`
	// Webhook marks a command the webhook handler published on a pull_request
	// event. Only the webhook path sets it; the operator /trigger endpoint
	// leaves it false, which is what keeps an explicit operator request from
	// being deferred to the poll path. Absent on messages published before the
	// field existed, so they decode as false and behave as operator requests.
	Webhook bool `json:"webhook,omitempty"`
	// Mention marks a command the webhook handler published because a trusted
	// actor mentioned the reviewer handle in a PR body or comment. It is the
	// explicit ask a mention-mode repo (`.maintainer.yaml`
	// `prReviewer.triggerMode: mention`) waits for, so the executor never
	// suppresses it for that mode, and it bypasses the draft and WIP-title
	// filters — the author asked for a review of exactly this state. The handler
	// always pairs it with Force, which is what lets a second mention on an
	// unchanged head SHA produce a second review. Absent on messages published
	// before the field existed, so they decode as false.
	Mention bool `json:"mention,omitempty"`
}

// Validate enforces the command's schema rules. URL must be non-empty and
// must parse to a GitHub-platform PR URL (same rules as the HTTP handler's
// parseAndValidateURL — see pkg/handler/trigger_handler.go). Non-GitHub
// platforms and unparseable URLs are rejected here so a buggy client that
// bypasses the HTTP layer cannot enqueue garbage.
func (cmd TriggerPRReviewCommand) Validate(ctx context.Context) error {
	return validation.All{
		validation.Name("URL", validation.HasValidationFunc(func(ctx context.Context) error {
			if cmd.URL == "" {
				return errors.Wrap(ctx, validation.Error, "url must not be empty")
			}
			prInfo, err := prurl.ParsePRURL(ctx, cmd.URL)
			if err != nil {
				return errors.Wrapf(ctx, err, "parse url %q", cmd.URL)
			}
			if prInfo.Platform != prurl.PlatformGitHub {
				return errors.Errorf(
					ctx,
					"only github platform is supported, got %s",
					prInfo.Platform,
				)
			}
			return nil
		})),
	}.Validate(ctx)
}
