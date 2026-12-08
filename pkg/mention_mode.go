// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg

import (
	"context"

	"github.com/golang/glog"
)

// MentionMode reports whether the repo's default-branch `.maintainer.yaml`
// sets `prReviewer.triggerMode: mention`, i.e. whether a review of its PRs
// starts only when a trusted actor mentions the reviewer handle.
//
// It is the ONE read every automatic review producer shares — the poll loop,
// the unreviewed scanner and the in-pod command executor — so the three cannot
// disagree about a repo's mode.
//
// A config that cannot be read fails OPEN to the automatic behaviour, the same
// direction as the override-ledger read in the command executor: reviewing
// every push is what every repo got before the mode existed, and a review
// nobody asked for costs one reviewer pod, while a fail-closed read would
// silently stop reviews fleet-wide for as long as GitHub errors — or forever on
// a repo whose `.maintainer.yaml` no longer parses.
//
// The read is cheap: GitHubClient caches the file per repo for a few minutes,
// so calling this once per PR costs one API call per repo, not per PR.
func MentionMode(ctx context.Context, ghClient GitHubClient, owner, repo string) bool {
	cfg, err := ghClient.GetMaintainerConfig(ctx, owner, repo)
	if err != nil {
		glog.Warningf(
			"mention mode: maintainer config read failed, treating repo as automatic repo=%s/%s err=%v",
			owner,
			repo,
			err,
		)
		return false
	}
	return cfg.PrReviewer.TriggerMode.IsMention()
}
