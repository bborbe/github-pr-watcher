// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package forgejo_test

import (
	"context"
	stderrors "errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"time"

	"github.com/bborbe/github-pr-watcher/pkg"
	"github.com/bborbe/github-pr-watcher/pkg/forgejo"
	libtime "github.com/bborbe/time"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

var _ = Describe("pkg/forgejo", func() {
	var ctx context.Context

	BeforeEach(func() {
		ctx = context.Background()
	})

	newClientAt := func(baseURL string, repos ...string) pkg.GitHubClient {
		c, err := forgejo.NewClient(ctx, forgejo.Config{
			BaseURL: baseURL,
			Token:   "tok",
			Repos:   repos,
		})
		Expect(err).NotTo(HaveOccurred())
		return c
	}

	newClient := func(server *httptest.Server, repos ...string) pkg.GitHubClient {
		return newClientAt(server.URL, repos...)
	}

	parseDateTime := func(raw string) libtime.DateTime {
		parsed, err := time.Parse(time.RFC3339, raw)
		Expect(err).NotTo(HaveOccurred())
		return libtime.DateTime(parsed)
	}

	serverHost := func(server *httptest.Server) string {
		parsed, err := url.Parse(server.URL)
		Expect(err).NotTo(HaveOccurred())
		return parsed.Host
	}

	jsonResponse := func(w http.ResponseWriter, body string) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(body))
	}

	Describe("NewClient", func() {
		It("rejects a base URL that is not absolute", func() {
			_, err := forgejo.NewClient(ctx, forgejo.Config{
				BaseURL: "not-a-url",
				Token:   "tok",
				Repos:   []string{"acme/app"},
			})
			Expect(err).To(HaveOccurred())
		})

		It("rejects an empty token", func() {
			_, err := forgejo.NewClient(ctx, forgejo.Config{
				BaseURL: "https://forgejo.example.com",
				Repos:   []string{"acme/app"},
			})
			Expect(err).To(HaveOccurred())
		})

		It("rejects a repo that is not owner/repo", func() {
			_, err := forgejo.NewClient(ctx, forgejo.Config{
				BaseURL: "https://forgejo.example.com",
				Token:   "tok",
				Repos:   []string{"acme"},
			})
			Expect(err).To(HaveOccurred())
		})
	})

	Describe("SearchPRs", func() {
		It("returns only PRs updated at or after since, mapped with the forge host", func() {
			server := httptest.NewServer(
				http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					Expect(r.URL.Path).To(Equal("/api/v1/repos/acme/app/pulls"))
					Expect(r.URL.Query().Get("state")).To(Equal("open"))
					Expect(r.URL.Query().Get("sort")).To(Equal("recentupdate"))
					Expect(r.Header.Get("Authorization")).To(Equal("token tok"))
					jsonResponse(w, `[
					{"id": 1, "number": 7, "title": "Old", "draft": false,
					 "updated_at": "2026-01-01T00:00:00Z",
					 "user": {"login": "alice"}, "labels": [{"name": "bug"}]},
					{"id": 2, "number": 8, "title": "New", "draft": true,
					 "updated_at": "2026-01-03T00:00:00Z",
					 "user": {"login": "bob"}, "labels": []}
				]`)
				}),
			)
			defer server.Close()

			since := parseDateTime("2026-01-02T00:00:00Z")
			result, err := newClient(server, "acme/app").SearchPRs(ctx, "", since, 1)
			Expect(err).NotTo(HaveOccurred())
			Expect(result.HasNextPage).To(BeFalse())
			Expect(result.PullRequests).To(HaveLen(1))

			pr := result.PullRequests[0]
			Expect(pr.Number).To(Equal(8))
			Expect(pr.Owner).To(Equal("acme"))
			Expect(pr.Repo).To(Equal("app"))
			Expect(pr.Title).To(Equal("New"))
			Expect(pr.IsDraft).To(BeTrue())
			Expect(pr.AuthorLogin).To(Equal("bob"))
			Expect(pr.HeadSHA).To(BeEmpty())
			Expect(pr.HTMLURL).To(Equal(server.URL + "/acme/app/pulls/8"))
			Expect(pr.Host).To(Equal(serverHost(server)))
			Expect(pr.RepoKey()).To(Equal(serverHost(server) + "/acme/app"))
		})

		It("aggregates every configured repo", func() {
			server := httptest.NewServer(
				http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					switch r.URL.Path {
					case "/api/v1/repos/acme/app/pulls":
						jsonResponse(
							w,
							`[{"id":1,"number":1,"title":"a","updated_at":"2026-01-03T00:00:00Z"}]`,
						)
					case "/api/v1/repos/acme/lib/pulls":
						jsonResponse(
							w,
							`[{"id":2,"number":2,"title":"b","updated_at":"2026-01-03T00:00:00Z"}]`,
						)
					default:
						w.WriteHeader(http.StatusNotFound)
					}
				}),
			)
			defer server.Close()

			result, err := newClient(server, "acme/app", "acme/lib").
				SearchPRs(ctx, "", parseDateTime("2026-01-01T00:00:00Z"), 1)
			Expect(err).NotTo(HaveOccurred())
			Expect(result.PullRequests).To(HaveLen(2))
			Expect(result.PullRequests[0].Repo).To(Equal("app"))
			Expect(result.PullRequests[1].Repo).To(Equal("lib"))
		})

		It("returns nothing for a page above the first", func() {
			server := httptest.NewServer(
				http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					Fail("no request expected for page 2")
				}),
			)
			defer server.Close()

			result, err := newClient(server, "acme/app").
				SearchPRs(ctx, "", parseDateTime("2026-01-01T00:00:00Z"), 2)
			Expect(err).NotTo(HaveOccurred())
			Expect(result.PullRequests).To(BeEmpty())
		})
	})

	Describe("SearchOpenPRs", func() {
		It("returns every open PR with no updated bound", func() {
			server := httptest.NewServer(
				http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					jsonResponse(w, `[
					{"id":1,"number":1,"title":"a","updated_at":"2020-01-01T00:00:00Z"},
					{"id":2,"number":2,"title":"b","updated_at":"2026-01-01T00:00:00Z"}
				]`)
				}),
			)
			defer server.Close()

			result, err := newClient(server, "acme/app").SearchOpenPRs(ctx, "", 1)
			Expect(err).NotTo(HaveOccurred())
			Expect(result.PullRequests).To(HaveLen(2))
		})
	})

	Describe("SearchLabeledPRs", func() {
		It("keeps only PRs carrying the label", func() {
			server := httptest.NewServer(
				http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					jsonResponse(w, `[
					{"id":1,"number":1,"title":"a","updated_at":"2020-01-01T00:00:00Z",
					 "labels":[{"name":"auto-merge"}]},
					{"id":2,"number":2,"title":"b","updated_at":"2020-01-01T00:00:00Z",
					 "labels":[{"name":"bug"}]}
				]`)
				}),
			)
			defer server.Close()

			result, err := newClient(server, "acme/app").SearchLabeledPRs(ctx, "", "auto-merge", 1)
			Expect(err).NotTo(HaveOccurred())
			Expect(result.PullRequests).To(HaveLen(1))
			Expect(result.PullRequests[0].Number).To(Equal(1))
		})
	})

	Describe("GetPRDetails", func() {
		It("maps the head SHA, clone URL, refs and size", func() {
			server := httptest.NewServer(
				http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					Expect(r.URL.Path).To(Equal("/api/v1/repos/acme/app/pulls/7"))
					jsonResponse(w, `{
					"id": 1, "number": 7, "title": "Fix", "draft": false,
					"additions": 12, "changed_files": 3,
					"updated_at": "2026-01-03T00:00:00Z",
					"user": {"login": "alice"},
					"labels": [{"name": "override-review"}],
					"head": {"ref": "fix/thing", "sha": "abc123",
					         "repo": {"full_name": "acme/app", "clone_url": "https://forgejo.example.com/acme/app.git"}},
					"base": {"ref": "master", "sha": "def456",
					         "repo": {"full_name": "acme/app", "clone_url": "https://forgejo.example.com/acme/app.git"}}
				}`)
				}),
			)
			defer server.Close()

			details, err := newClient(server, "acme/app").GetPRDetails(ctx, "acme", "app", 7)
			Expect(err).NotTo(HaveOccurred())
			Expect(details.HeadSHA).To(Equal("abc123"))
			Expect(details.CloneURL).To(Equal("https://forgejo.example.com/acme/app.git"))
			Expect(details.BaseRef).To(Equal("master"))
			Expect(details.HeadRef).To(Equal("fix/thing"))
			Expect(details.HeadRepoFullName).To(Equal("acme/app"))
			Expect(details.BaseRepoFullName).To(Equal("acme/app"))
			Expect(details.AuthorLogin).To(Equal("alice"))
			Expect(details.Additions).To(Equal(12))
			Expect(details.ChangedFiles).To(Equal(3))
			Expect(details.Labels).To(Equal([]string{"override-review"}))
			// Merge state is deliberately unset: Forgejo's boolean mergeable
			// cannot distinguish a conflict from an uncomputed state.
			Expect(details.MergeableState).To(BeEmpty())
		})

		It("errors on a missing PR", func() {
			server := httptest.NewServer(
				http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					w.WriteHeader(http.StatusNotFound)
				}),
			)
			defer server.Close()

			_, err := newClient(server, "acme/app").GetPRDetails(ctx, "acme", "app", 99)
			Expect(err).To(HaveOccurred())
		})
	})

	Describe("ListReviews", func() {
		It("maps Forgejo review states onto the watcher's vocabulary", func() {
			server := httptest.NewServer(
				http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					Expect(r.URL.Path).To(Equal("/api/v1/repos/acme/app/pulls/7/reviews"))
					jsonResponse(w, `[
					{"id": 1, "state": "REQUEST_CHANGES", "body": "nope",
					 "commit_id": "abc123", "user": {"login": "reviewer"}},
					{"id": 2, "state": "COMMENT", "body": "fyi", "user": {"login": "someone"}},
					{"id": 3, "state": "APPROVED", "body": "ok", "dismissed": true,
					 "user": {"login": "reviewer"}},
					{"id": 4, "state": "APPROVED", "body": "lgtm", "user": {"login": "reviewer"}}
				]`)
				}),
			)
			defer server.Close()

			reviews, err := newClient(server, "acme/app").ListReviews(ctx, "acme", "app", 7)
			Expect(err).NotTo(HaveOccurred())
			Expect(reviews).To(HaveLen(4))
			Expect(reviews[0].State).To(Equal(pkg.ReviewStateChangesRequested))
			Expect(reviews[0].CommitID).To(Equal("abc123"))
			Expect(reviews[0].AuthorLogin).To(Equal("reviewer"))
			Expect(reviews[1].State).To(Equal(pkg.ReviewStateCommented))
			Expect(reviews[2].State).To(Equal(pkg.ReviewStateDismissed))
			Expect(reviews[3].State).To(Equal(pkg.ReviewStateApproved))
		})
	})

	Describe("ListPRFiles", func() {
		It("returns filenames and additions with an empty patch", func() {
			server := httptest.NewServer(
				http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					Expect(r.URL.Path).To(Equal("/api/v1/repos/acme/app/pulls/7/files"))
					jsonResponse(w, `[
					{"filename": "main.go", "additions": 5},
					{"filename": "vendor/x.go", "additions": 900}
				]`)
				}),
			)
			defer server.Close()

			files, err := newClient(server, "acme/app").ListPRFiles(ctx, "acme", "app", 7)
			Expect(err).NotTo(HaveOccurred())
			Expect(files).To(HaveLen(2))
			Expect(files[0].Filename).To(Equal("main.go"))
			Expect(files[0].Additions).To(Equal(5))
			Expect(files[0].Patch).To(BeEmpty())
		})
	})

	Describe("GetCommitState", func() {
		It("reports success for a green combined status", func() {
			server := httptest.NewServer(
				http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					Expect(r.URL.Path).To(Equal("/api/v1/repos/acme/app/commits/abc123/status"))
					jsonResponse(w, `{"state": "success", "total_count": 2}`)
				}),
			)
			defer server.Close()

			state, err := newClient(server, "acme/app").GetCommitState(ctx, "acme", "app", "abc123")
			Expect(err).NotTo(HaveOccurred())
			Expect(state).To(Equal("success"))
		})

		It("maps error to failure so a red status never reads green", func() {
			server := httptest.NewServer(
				http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					jsonResponse(w, `{"state": "error"}`)
				}),
			)
			defer server.Close()

			state, err := newClient(server, "acme/app").GetCommitState(ctx, "acme", "app", "abc123")
			Expect(err).NotTo(HaveOccurred())
			Expect(state).To(Equal("failure"))
		})

		It("reports pending when the ref carries no status", func() {
			server := httptest.NewServer(
				http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					w.WriteHeader(http.StatusNotFound)
				}),
			)
			defer server.Close()

			state, err := newClient(server, "acme/app").GetCommitState(ctx, "acme", "app", "abc123")
			Expect(err).NotTo(HaveOccurred())
			Expect(state).To(Equal("pending"))
		})
	})

	Describe("GetReviewIgnore", func() {
		It("parses the repo's .reviewignore", func() {
			server := httptest.NewServer(
				http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					Expect(r.URL.Path).To(Equal("/api/v1/repos/acme/app/raw/.reviewignore"))
					Expect(r.Header.Get("Authorization")).To(Equal("token tok"))
					_, _ = w.Write([]byte("vendor/\n"))
				}),
			)
			defer server.Close()

			matcher, err := newClient(server, "acme/app").GetReviewIgnore(ctx, "acme", "app")
			Expect(err).NotTo(HaveOccurred())
			Expect(matcher.Empty()).To(BeFalse())
			Expect(matcher.Match("vendor/x.go")).To(BeTrue())
			Expect(matcher.Match("main.go")).To(BeFalse())
		})

		It("excludes nothing when the file is absent", func() {
			server := httptest.NewServer(
				http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					w.WriteHeader(http.StatusNotFound)
				}),
			)
			defer server.Close()

			matcher, err := newClient(server, "acme/app").GetReviewIgnore(ctx, "acme", "app")
			Expect(err).NotTo(HaveOccurred())
			Expect(matcher.Empty()).To(BeTrue())
		})
	})

	Describe("GetMaintainerConfig", func() {
		It("parses the repo's .maintainer.yaml", func() {
			server := httptest.NewServer(
				http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					Expect(r.URL.Path).To(Equal("/api/v1/repos/acme/app/raw/.maintainer.yaml"))
					_, _ = w.Write([]byte("prReviewer:\n  autoApprove: true\n"))
				}),
			)
			defer server.Close()

			cfg, err := newClient(server, "acme/app").GetMaintainerConfig(ctx, "acme", "app")
			Expect(err).NotTo(HaveOccurred())
			Expect(cfg.PrReviewer.AutoApprove).To(BeTrue())
		})

		It("returns the zero config when the file is absent", func() {
			server := httptest.NewServer(
				http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					w.WriteHeader(http.StatusNotFound)
				}),
			)
			defer server.Close()

			cfg, err := newClient(server, "acme/app").GetMaintainerConfig(ctx, "acme", "app")
			Expect(err).NotTo(HaveOccurred())
			Expect(cfg.PrReviewer.AutoApprove).To(BeFalse())
		})
	})

	Describe("GitHub-only operations", func() {
		It("report ErrNotSupported rather than a silent success", func() {
			c := newClientAt("https://forgejo.example.com", "acme/app")
			Expect(stderrors.Is(c.EnableAutoMerge(ctx, "acme", "app", 1), forgejo.ErrNotSupported)).
				To(BeTrue())
			Expect(stderrors.Is(c.UpdateBranch(ctx, "acme", "app", 1), forgejo.ErrNotSupported)).
				To(BeTrue())
			Expect(stderrors.Is(c.ClosePR(ctx, "acme", "app", 1, "why"), forgejo.ErrNotSupported)).
				To(BeTrue())
			Expect(stderrors.Is(
				c.PostCommitStatus(ctx, "acme", "app", "sha", pkg.CommitStateSuccess, "ctx"),
				forgejo.ErrNotSupported,
			)).To(BeTrue())
			Expect(stderrors.Is(
				c.SubmitReview(ctx, "acme", "app", 1, "sha", "body", pkg.ReviewEventApprove),
				forgejo.ErrNotSupported,
			)).To(BeTrue())
			Expect(stderrors.Is(
				c.DismissReview(ctx, "acme", "app", 1, 2, "why"),
				forgejo.ErrNotSupported,
			)).To(BeTrue())
		})
	})

	Describe("rate-limit methods", func() {
		It("report zero without touching the API", func() {
			c := newClientAt("https://forgejo.example.com", "acme/app")
			Expect(c.RateLimitRemaining()).To(Equal(0))
			remaining, err := c.GetRateLimitCoreRemaining(ctx)
			Expect(err).NotTo(HaveOccurred())
			Expect(remaining).To(Equal(0))
		})
	})

	Describe("ParseConfig", func() {
		It("is disabled when nothing is set", func() {
			cfg, enabled, err := forgejo.ParseConfig(ctx, "", "", "")
			Expect(err).NotTo(HaveOccurred())
			Expect(enabled).To(BeFalse())
			Expect(cfg).To(Equal(forgejo.Config{}))
		})

		It("errors on a partial configuration and names what is missing", func() {
			_, enabled, err := forgejo.ParseConfig(ctx, "https://forgejo.example.com", "", "")
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("FORGEJO_TOKEN"))
			Expect(err.Error()).To(ContainSubstring("FORGEJO_REPOS"))
			Expect(enabled).To(BeFalse())
		})

		It("parses a full configuration, trimming the base URL and the repo list", func() {
			cfg, enabled, err := forgejo.ParseConfig(
				ctx,
				"https://forgejo.example.com/",
				"tok",
				" acme/app , acme/lib ,",
			)
			Expect(err).NotTo(HaveOccurred())
			Expect(enabled).To(BeTrue())
			Expect(cfg.BaseURL).To(Equal("https://forgejo.example.com"))
			Expect(cfg.Token).To(Equal("tok"))
			Expect(cfg.Repos).To(Equal([]string{"acme/app", "acme/lib"}))
		})

		It("rejects a base URL that is not absolute", func() {
			_, _, err := forgejo.ParseConfig(ctx, "forgejo.example.com", "tok", "acme/app")
			Expect(err).To(HaveOccurred())
		})
	})
})
