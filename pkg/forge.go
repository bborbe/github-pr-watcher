// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg

// DefaultForgeHost is the host every GitHub pull request lives on. A
// PullRequest whose Host is empty is a GitHub PR, which is what keeps every
// GitHub code path byte-identical to the behaviour that shipped before the
// Forgejo source existed: the helpers below resolve an empty Host back to this
// constant, so the provider segment, the repo key, the repo URL and the task
// identifier are unchanged.
const DefaultForgeHost = "github.com"

// The provider segments of a task title. The segment is what keeps two
// same-numbered PRs of the same `owner/repo` on distinct title paths, so a
// Forgejo PR never dedupes against its GitHub sibling on a mirrored repo.
const (
	// ProviderGitHub is the provider segment for a GitHub PR.
	ProviderGitHub = "github"
	// ProviderForgejo is the provider segment for a Forgejo (Gitea-compatible)
	// PR.
	ProviderForgejo = "forgejo"
)

// ForgeHost returns the host the PR lives on, defaulting to github.com.
func (p PullRequest) ForgeHost() string {
	if p.Host == "" {
		return DefaultForgeHost
	}
	return p.Host
}

// RepoKey is the host-qualified `host/owner/repo` key the repo-allowlist
// filter matches against. Qualifying by host is what lets one watcher poll
// both forges: a `REPO_ALLOWLIST` entry names the forge the repo belongs to.
func (p PullRequest) RepoKey() string {
	return p.ForgeHost() + "/" + p.Owner + "/" + p.Repo
}

// Provider is the forge segment of the task title. Only github.com is GitHub;
// every other host this watcher polls is Forgejo, which is the only other
// source that exists.
func (p PullRequest) Provider() string {
	if p.ForgeHost() == DefaultForgeHost {
		return ProviderGitHub
	}
	return ProviderForgejo
}

// RepoURL is the browsable repository URL the task body links to.
func (p PullRequest) RepoURL() string {
	return "https://" + p.ForgeHost() + "/" + p.Owner + "/" + p.Repo
}
