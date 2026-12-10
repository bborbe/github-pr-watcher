// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package coalesce

import libtime "github.com/bborbe/time"

// NewPassthrough returns a Coalescer that admits every head and never holds.
//
// It exists for a source with no webhook path — the Forgejo watcher, which
// polls only. The trailing coalesce bounds a burst of webhook pushes: the
// webhook receiver emits per push, so without a hold a six-push burst produced
// five records. A poll-only source has no such path; its loop already emits at
// most once per (PR, head SHA) per cycle, so there is no burst to bound and
// nothing to schedule.
//
// A real coalescer would also need a DispatchFunc, and the only dispatch this
// process has publishes a TriggerPRReviewCommand, which the executor validates
// as a GitHub PR URL. Handing a Forgejo PR to it would be a dispatch that can
// never land, so a passthrough is the honest shape rather than a hold whose
// trailing edge silently drops the record.
func NewPassthrough() Coalescer {
	return passthrough{}
}

type passthrough struct{}

// Push implements Coalescer: every push is a leading edge.
func (passthrough) Push(Key, string, string, libtime.DateTime) bool {
	return true
}

// Admit implements Coalescer: every head is emitted, never held.
func (passthrough) Admit(Key, string, libtime.DateTime, libtime.DateTime) Decision {
	return Emit
}

// MarkEmitted implements Coalescer: nothing is tracked, so nothing is recorded.
func (passthrough) MarkEmitted(Key, string, libtime.DateTime) {}

// Release implements Coalescer: nothing is tracked, so nothing is released.
func (passthrough) Release(Key, string) {}

// Close implements Coalescer: no timer is ever scheduled.
func (passthrough) Close() {}
