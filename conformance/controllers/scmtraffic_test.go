/*
Copyright 2024.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package controllers

// Helpers for scenarios that act on the SCM outside the promoter (merge, close or delete a pull request, change its
// labels) through the scmserver admin API, and that check which pull request operations (scm.md) the promoter called,
// from the scmserver request log. The log is shared by every Ginkgo process, so the helpers always narrow it to one
// repository (each scenario has its own) and a start time; they never clear it.

import (
	"context"
	"strconv"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	promoterv1alpha1 "github.com/zachaller/gitops-promoter-spec-dev/conformance/api/v1alpha1"
	"github.com/zachaller/gitops-promoter-spec-dev/conformance/scmserver"
)

// pullRequest operation names, as the scmserver request log tags them.
const (
	scmOpFindOpen = scmserver.OpFindOpen
	scmOpGet      = scmserver.OpGet
	scmOpCreate   = scmserver.OpCreate
	scmOpUpdate   = scmserver.OpUpdate
	scmOpMerge    = scmserver.OpMerge
	scmOpClose    = scmserver.OpClose
	scmOpLabels   = scmserver.OpLabels
)

// scmWriteOps are the operations that change a pull request on the SCM.
var scmWriteOps = []string{scmOpCreate, scmOpUpdate, scmOpMerge, scmOpClose, scmOpLabels}

// scmRepoID returns the scmserver ID of the repository gitRepo points at.
func scmRepoID(gitRepo *promoterv1alpha1.GitRepository) int64 {
	GinkgoHelper()
	owner, name := scmTarget.repoOwnerName(gitRepo)
	id, ok := scmTarget.repoIDs.Load(owner + "/" + name)
	Expect(ok).To(BeTrue(), "repository %s/%s was not created by this suite", owner, name)
	return id.(int64) //nolint:forcetypeassert // only int64 values are stored
}

// scmPRNumber returns the scmserver number of the pull request a PullRequest object tracks (its status.id).
func scmPRNumber(pr *promoterv1alpha1.PullRequest) int {
	GinkgoHelper()
	n, err := strconv.Atoi(pr.Status.ID)
	Expect(err).NotTo(HaveOccurred(), "PullRequest %s has no numeric status.id", pr.Name)
	return n
}

// scmPullRequest returns the SCM's record of the pull request pr tracks.
func scmPullRequest(ctx context.Context, gitRepo *promoterv1alpha1.GitRepository, pr *promoterv1alpha1.PullRequest) (scmserver.PullRequestInfo, error) {
	GinkgoHelper()
	return scmTarget.admin.PullRequest(ctx, scmRepoID(gitRepo), scmPRNumber(pr)) //nolint:wrapcheck // test helper
}

// scmPullRequestAction acts on the pull request pr tracks as someone using the SCM would (merge, close, set-labels,
// delete, hide, ...), and returns the SCM's record of it afterwards (empty for delete).
func scmPullRequestAction(ctx context.Context, gitRepo *promoterv1alpha1.GitRepository, pr *promoterv1alpha1.PullRequest, action scmserver.PullRequestAction) scmserver.PullRequestInfo {
	GinkgoHelper()
	info, err := scmTarget.admin.PullRequestAction(ctx, scmRepoID(gitRepo), scmPRNumber(pr), action)
	Expect(err).NotTo(HaveOccurred(), "scmserver pull request action %q", action.Action)
	return info
}

// scmOps returns the pull request operations the promoter called on gitRepo's repository since the given time, oldest
// first.
func scmOps(ctx context.Context, gitRepo *promoterv1alpha1.GitRepository, since time.Time) ([]scmserver.RequestRecord, error) {
	return scmTarget.admin.RequestsMatching(ctx, scmserver.RequestFilter{ //nolint:wrapcheck // test helper
		RepoID: scmRepoID(gitRepo),
		Since:  since,
		Op:     "any",
	})
}

// countOps counts the records whose operation is one of ops (every record when ops is empty).
func countOps(records []scmserver.RequestRecord, ops ...string) int {
	n := 0
	for _, r := range records {
		if len(ops) == 0 {
			n++
			continue
		}
		for _, op := range ops {
			if r.Op == op {
				n++
				break
			}
		}
	}
	return n
}

// scmOpCount returns how many requests of the given operations the promoter sent to gitRepo's repository since the
// given time (all pull request operations when ops is empty). Use it inside Eventually or Consistently with g.
func scmOpCount(g Gomega, ctx context.Context, gitRepo *promoterv1alpha1.GitRepository, since time.Time, ops ...string) int {
	records, err := scmOps(ctx, gitRepo, since)
	g.Expect(err).NotTo(HaveOccurred())
	return countOps(records, ops...)
}

// scmSupportsLabels reports whether the selected provider has pull request labels (scm.md: Bitbucket Cloud and
// Bitbucket Data Center do not).
func scmSupportsLabels() bool {
	return scmTarget.provider != scmserver.BitbucketCloud && scmTarget.provider != scmserver.BitbucketDataCenter
}

// scmBranchHead returns the SHA gitRepo's branch points at on the SCM.
func scmBranchHead(ctx context.Context, gitRepo *promoterv1alpha1.GitRepository, branch string) string {
	GinkgoHelper()
	info, err := scmTarget.admin.Repo(ctx, scmRepoID(gitRepo))
	Expect(err).NotTo(HaveOccurred())
	sha := info.Branches[branch]
	Expect(sha).NotTo(BeEmpty(), "branch %s missing on the SCM", branch)
	return sha
}

// scmReportsLabels reports whether find open pull request reports the pull request's labels on the selected provider
// (scm.md: not on Azure DevOps, Bitbucket Cloud or Bitbucket Data Center), which pull-request.md PR-40 needs to notice
// labels removed on the SCM.
func scmReportsLabels() bool {
	return scmSupportsLabels() && scmTarget.provider != scmserver.AzureDevOps
}
