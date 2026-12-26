// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg_test

import (
	"context"
	"regexp"

	"github.com/bborbe/github-pr-watcher/pkg"
	"github.com/bborbe/github-pr-watcher/pkg/trust"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/bborbe/maintainer/prurl"
)

var _ = Describe("forge", func() {
	forgejoPR := pkg.PullRequest{
		Owner:       "acme",
		Repo:        "app",
		Number:      7,
		Title:       "Fix the thing",
		HTMLURL:     "https://forgejo.example.com/acme/app/pulls/7",
		AuthorLogin: "alice",
		Host:        "forgejo.example.com",
	}
	details := pkg.PRDetails{
		HeadSHA:          "abc123def456789",
		CloneURL:         "https://forgejo.example.com/acme/app.git",
		BaseRef:          "master",
		HeadRef:          "fix/thing",
		HeadRepoFullName: "acme/app",
		BaseRepoFullName: "acme/app",
	}

	Describe("PullRequest forge helpers", func() {
		It("resolves an empty host to GitHub", func() {
			pr := pkg.PullRequest{Owner: "acme", Repo: "app", Number: 7}
			Expect(pr.ForgeHost()).To(Equal("github.com"))
			Expect(pr.RepoKey()).To(Equal("github.com/acme/app"))
			Expect(pr.Provider()).To(Equal(pkg.ProviderGitHub))
			Expect(pr.RepoURL()).To(Equal("https://github.com/acme/app"))
		})

		It("resolves a Forgejo host", func() {
			Expect(forgejoPR.ForgeHost()).To(Equal("forgejo.example.com"))
			Expect(forgejoPR.RepoKey()).To(Equal("forgejo.example.com/acme/app"))
			Expect(forgejoPR.Provider()).To(Equal(pkg.ProviderForgejo))
			Expect(forgejoPR.RepoURL()).To(Equal("https://forgejo.example.com/acme/app"))
		})
	})

	Describe("BuildCreateCommand", func() {
		It("carries a Forgejo PR URL the review agent routes to the Forgejo poster", func() {
			ctx := context.Background()
			cmd := pkg.BuildCreateCommand(
				forgejoPR,
				details,
				"task-id",
				"dev",
				80,
				200,
				"",
				"vault",
				trust.NewResult(true, "trusted"),
				false,
				0,
				0,
				pkg.Exclusion{},
			)
			Expect(cmd.Title).To(HavePrefix("PR Review forgejo - acme-app - 7 - abc123de"))
			Expect(
				cmd.Body,
			).To(ContainSubstring("**Repo:** [acme/app](https://forgejo.example.com/acme/app)"))

			// The URL the record carries must be one prurl recognises as a
			// Forgejo PR — that is what selects the review agent's Forgejo
			// poster.
			found := regexp.MustCompile(`https://forgejo\.example\.com/\S+`).FindString(cmd.Body)
			Expect(found).To(Equal("https://forgejo.example.com/acme/app/pulls/7"))
			info, err := prurl.ParsePRURL(ctx, found)
			Expect(err).NotTo(HaveOccurred())
			Expect(info.Platform).To(Equal(prurl.PlatformForgejo))
			Expect(info.Owner).To(Equal("acme"))
			Expect(info.Repo).To(Equal("app"))
			Expect(info.Number).To(Equal(7))
		})

		It("leaves the GitHub task unchanged", func() {
			ctx := context.Background()
			githubPR := pkg.PullRequest{
				Owner:       "acme",
				Repo:        "app",
				Number:      7,
				Title:       "Fix the thing",
				HTMLURL:     "https://github.com/acme/app/pull/7",
				AuthorLogin: "alice",
			}
			cmd := pkg.BuildCreateCommand(
				githubPR,
				details,
				"task-id",
				"dev",
				80,
				200,
				"",
				"vault",
				trust.NewResult(true, "trusted"),
				false,
				0,
				0,
				pkg.Exclusion{},
			)
			Expect(cmd.Title).To(HavePrefix("PR Review github - acme-app - 7 - abc123de"))
			Expect(cmd.Body).To(ContainSubstring("https://github.com/acme/app/pull/7"))
			Expect(
				cmd.Body,
			).To(ContainSubstring("**Repo:** [acme/app](https://github.com/acme/app)"))

			info, err := prurl.ParsePRURL(ctx, githubPR.HTMLURL)
			Expect(err).NotTo(HaveOccurred())
			Expect(info.Platform).To(Equal(prurl.PlatformGitHub))
		})
	})

	Describe("DerivePRTaskID", func() {
		It("keeps the shipped GitHub key shape", func() {
			githubPR := pkg.PullRequest{Owner: "acme", Repo: "app", Number: 7}
			Expect(
				pkg.DerivePRTaskID(githubPR, "sha"),
			).To(Equal(pkg.DeriveTaskID("acme", "app", 7, "sha")))
			Expect(pkg.DerivePRTaskIDOverride(githubPR, "sha")).
				To(Equal(pkg.DeriveTaskIDOverride("acme", "app", 7, "sha")))
		})

		It(
			"qualifies a non-GitHub PR by host so it cannot dedupe against its GitHub sibling",
			func() {
				Expect(pkg.DerivePRTaskID(forgejoPR, "sha")).
					NotTo(Equal(pkg.DeriveTaskID("acme", "app", 7, "sha")))
				Expect(pkg.DerivePRTaskIDOverride(forgejoPR, "sha")).
					NotTo(Equal(pkg.DeriveTaskIDOverride("acme", "app", 7, "sha")))
				Expect(pkg.DerivePRTaskIDOverride(forgejoPR, "sha")).
					NotTo(Equal(pkg.DerivePRTaskID(forgejoPR, "sha")))
			},
		)
	})
})
