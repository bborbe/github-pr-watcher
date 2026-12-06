// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg_test

import (
	"context"
	"time"

	"github.com/bborbe/github-pr-watcher/pkg"
	libkv "github.com/bborbe/kv"
	libtime "github.com/bborbe/time"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

// The RedriveLedger carries the original task id from the re-drive's publish to
// the scanner's verdict seam, which is the only place the original record is
// safe to close. Without it the original stays parked at human_review with no
// verdict and the unreviewed queue never drains.
var _ = Describe("RedriveLedger", func() {
	const (
		owner    = "bborbe"
		repo     = "repo"
		number   = 42
		headSHA  = "aa966e2798cdb4f1b035e24e1cee5b4df3e3ad14"
		otherSHA = "cf36875a00000000000000000000000000000000"
	)

	var (
		ctx         context.Context
		db          libkv.DB
		now         libtime.DateTime
		ledger      pkg.RedriveLedger
		pr          pkg.RetryGuardPR
		otherPR     pkg.RetryGuardPR
		currentTime libtime.CurrentDateTimeGetter
	)

	BeforeEach(func() {
		ctx = context.Background()
		db = pkg.NewMemDB()
		now = libtime.DateTime(time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC))
		currentTime = libtime.CurrentDateTimeGetterFunc(func() libtime.DateTime { return now })
		ledger = pkg.NewRedriveLedger(db, currentTime)
		pr = pkg.RetryGuardPR{Owner: owner, Repo: repo, Number: number, HeadSHA: headSHA}
		otherPR = pkg.RetryGuardPR{Owner: owner, Repo: repo, Number: number, HeadSHA: otherSHA}
	})

	It("reports nothing pending before any re-drive is recorded", func() {
		_, found := ledger.Pending(ctx, pr)
		Expect(found).To(BeFalse())
	})

	It("carries the original task id from Record to Pending, for that head SHA only", func() {
		ledger.Record(ctx, pr, "task-original")

		taskID, found := ledger.Pending(ctx, pr)
		Expect(found).To(BeTrue())
		Expect(taskID).To(Equal("task-original"))

		_, otherFound := ledger.Pending(ctx, otherPR)
		Expect(otherFound).To(BeFalse())
	})

	It("reports nothing pending after Clear, so the close is attempted at most once", func() {
		ledger.Record(ctx, pr, "task-original")
		ledger.Clear(ctx, pr)

		_, found := ledger.Pending(ctx, pr)
		Expect(found).To(BeFalse())
	})

	It("records nothing for an empty original task id", func() {
		ledger.Record(ctx, pr, "")

		_, found := ledger.Pending(ctx, pr)
		Expect(found).To(BeFalse())
	})
})
