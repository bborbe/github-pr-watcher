// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package coalesce_test

import (
	stdtime "time"

	"github.com/bborbe/github-pr-watcher/pkg/coalesce"
	libtime "github.com/bborbe/time"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

var _ = Describe("Passthrough", func() {
	key := coalesce.Key{Owner: "acme", Repo: "app", Number: 7}
	now := libtime.DateTime(stdtime.Date(2026, 2, 1, 12, 0, 0, 0, stdtime.UTC))

	It("admits every head and never holds", func() {
		c := coalesce.NewPassthrough()
		Expect(c.Admit(key, "sha1", now, now)).To(Equal(coalesce.Emit))
		c.MarkEmitted(key, "sha1", now)
		Expect(c.Admit(key, "sha2", now, now)).To(Equal(coalesce.Emit))
		// A repeated head is emitted again: nothing is tracked, so there is no
		// claim to settle — the poll loop's own (PR, SHA) cursor does that job.
		Expect(c.Admit(key, "sha2", now, now)).To(Equal(coalesce.Emit))
	})

	It("treats every push as a leading edge", func() {
		c := coalesce.NewPassthrough()
		Expect(c.Push(key, "sha1", "https://forgejo.example.com/acme/app/pulls/7", now)).
			To(BeTrue())
	})

	It("closes without a timer", func() {
		c := coalesce.NewPassthrough()
		Expect(func() { c.Close() }).NotTo(Panic())
	})
})
