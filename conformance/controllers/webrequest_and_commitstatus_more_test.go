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

// Black-box ports of white-box tests of the original project:
//
//   - webrequestcommitstatus_controller_test.go, "WebRequestCommitStatus namespace metadata": the WRCS namespace's
//     labels and annotations reach templates and expressions when spec.webRequestCommitStatus.namespaceMetadata is
//     Enabled, and both are empty when it is Disabled (WRCS-4, WRCS-12, WRCS-43, WRCS-46, C-11).
//   - commitstatus_controller_test.go, "commitStatusAlreadyPublished": when a CommitStatus counts as already
//     published (CS-2), checked through the one evaluation an outside client can cause without changing
//     metadata.generation: the evaluation of every existing CommitStatus at process start (CS-20). A CommitStatus
//     that is already published is not sent to the SCM again and gets no CommitStatusSet Event (CS-5, CS-8); one
//     whose generation, sha, phase or Ready condition says otherwise is published again.
//
// Not ported:
//
//   - "returns empty metadata without reading the Namespace when namespace metadata is disabled": the empty
//     metadata is checked below; that the Namespace is not read is not observable (the suite cannot see the
//     implementation's API reads, and the role of C-85 always allows reading Namespaces, so a read cannot be made
//     to fail either).
//   - webrequestcommitstatus_scm_redirect_test.go "follows a redirect on the allowed host and refuses one to another
//     host": covered by webrequestcommitstatus_scm_redirect_test.go ("follows a redirect that stays on the SCM host",
//     "refuses a redirect to another host and never contacts it").
//   - "refuses a redirect from https to http on the allowed host" (WRCS-67): with authentication.scm the URL host must
//     be the allowed host of the PromotionStrategy's provider. Every provider the suite can run points at the
//     scm-server listener (a domain with a port, which never redirects), so a scm-authenticated request cannot reach
//     a test server that redirects; the fake provider, whose domain could name a test server, is not usable by the
//     suite (scm.md: the suite always uses one of the real providers; fake-scm-only specs are skipped). An https
//     test server would also need a certificate the implementation trusts, and the suite does not have the
//     scm-server CA's key.
//   - "leaves the base client untouched": internal (a Go http.Client value); no observable consequence.

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	promoterv1alpha1 "github.com/zachaller/gitops-promoter-spec-dev/conformance/api/v1alpha1"
	"github.com/zachaller/gitops-promoter-spec-dev/conformance/internal/settings"
	promoterConditions "github.com/zachaller/gitops-promoter-spec-dev/conformance/internal/types/conditions"
	"github.com/zachaller/gitops-promoter-spec-dev/conformance/internal/types/constants"
	"github.com/zachaller/gitops-promoter-spec-dev/conformance/internal/utils"
	"github.com/zachaller/gitops-promoter-spec-dev/conformance/scmserver"
)

const (
	// wrcsMoreNSMetaKey is the commit status key of the namespace metadata scenarios.
	wrcsMoreNSMetaKey = "wrcs-more-ns-metadata"
	// wrcsMoreNSMetaQuery renders the WRCS namespace's label "team" and annotation "cost-center" into the request
	// query (WRCS-43), or "none" when the value is empty or missing.
	wrcsMoreNSMetaQuery = `?team={{ with index .NamespaceMetadata.Labels "team" }}{{ . }}{{ else }}none{{ end }}` +
		`&cost={{ with index .NamespaceMetadata.Annotations "cost-center" }}{{ . }}{{ else }}none{{ end }}`

	// wrcsMoreCSInstanceID and wrcsMoreCSControllerNamespace give the copies of the implementation that the
	// CommitStatus scenario starts and stops their own partition (C-20 to C-22), so that the main copy never
	// evaluates the scenario's objects.
	wrcsMoreCSInstanceID          = "wrcs-more-cs"
	wrcsMoreCSControllerNamespace = "wrcs-more-cs-controller"
)

// wrcsMoreRecorder records the URLs of the requests a test HTTP server receives.
type wrcsMoreRecorder struct {
	mu   sync.Mutex
	urls []*url.URL
}

func (r *wrcsMoreRecorder) record(u *url.URL) {
	r.mu.Lock()
	defer r.mu.Unlock()
	c := *u
	r.urls = append(r.urls, &c)
}

// queries returns the query of every recorded request to path, oldest first.
func (r *wrcsMoreRecorder) queries(path string) []url.Values {
	r.mu.Lock()
	defer r.mu.Unlock()
	var out []url.Values
	for _, u := range r.urls {
		if u.Path == path {
			out = append(out, u.Query())
		}
	}
	return out
}

// wrcsMoreSetNamespaceMetadata sets spec.webRequestCommitStatus.namespaceMetadata of the shared
// ControllerConfiguration (a live setting, C-11) and restores the previous value when the spec ends.
func wrcsMoreSetNamespaceMetadata(ctx context.Context, mode promoterv1alpha1.FeatureMode) {
	GinkgoHelper()
	key := types.NamespacedName{Namespace: "default", Name: settings.ControllerConfigurationName}
	// The promoter writes the ControllerConfiguration's status, so an update can lose the optimistic-lock race:
	// re-read and apply the change again on conflict.
	set := func(ctx context.Context, change func(*promoterv1alpha1.ControllerConfiguration)) {
		Eventually(func(g Gomega) {
			var cc promoterv1alpha1.ControllerConfiguration
			g.Expect(k8sClient.Get(ctx, key, &cc)).To(Succeed())
			change(&cc)
			g.Expect(k8sClient.Update(ctx, &cc)).To(Succeed())
		}, constants.EventuallyTimeout).Should(Succeed())
	}
	var original promoterv1alpha1.FeatureMode
	set(ctx, func(cc *promoterv1alpha1.ControllerConfiguration) {
		original = cc.Spec.WebRequestCommitStatus.NamespaceMetadata
		cc.Spec.WebRequestCommitStatus.NamespaceMetadata = mode
	})
	DeferCleanup(func(ctx SpecContext) {
		set(ctx, func(cc *promoterv1alpha1.ControllerConfiguration) {
			cc.Spec.WebRequestCommitStatus.NamespaceMetadata = original
		})
	})
}

// wrcsMoreNSMetaWRCS returns a polling WebRequestCommitStatus for wrcsMoreNSMetaKey.
func wrcsMoreNSMetaWRCS(name, namespace, psName, urlTemplate, expression string) *promoterv1alpha1.WebRequestCommitStatus {
	return &promoterv1alpha1.WebRequestCommitStatus{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: namespace},
		Spec: promoterv1alpha1.WebRequestCommitStatusSpec{
			PromotionStrategyRef: promoterv1alpha1.ObjectReference{Name: psName},
			Key:                  wrcsMoreNSMetaKey,
			ReportOn:             constants.CommitRefProposed,
			HTTPRequest: promoterv1alpha1.HTTPRequestSpec{
				URLTemplate:    urlTemplate,
				MethodTemplate: "GET",
				Timeout:        metav1.Duration{Duration: 10 * time.Second},
			},
			Success: promoterv1alpha1.SuccessSpec{
				When: promoterv1alpha1.WhenWithOutputSpec{Expression: expression},
			},
			Mode: promoterv1alpha1.ModeSpec{
				Polling: &promoterv1alpha1.PollingModeSpec{Interval: metav1.Duration{Duration: 5 * time.Second}},
			},
		},
	}
}

// wrcsMoreEnvStatus returns the status.environments entry of the WRCS at key for branch.
func wrcsMoreEnvStatus(g Gomega, ctx context.Context, key types.NamespacedName, branch string) promoterv1alpha1.WebRequestCommitStatusEnvironmentStatus {
	var wrcs promoterv1alpha1.WebRequestCommitStatus
	g.Expect(k8sClient.Get(ctx, key, &wrcs)).To(Succeed())
	for _, env := range wrcs.Status.Environments {
		if env.Branch == branch {
			return env
		}
	}
	g.Expect(wrcs.Status.Environments).To(ContainElement(HaveField("Branch", branch)))
	return promoterv1alpha1.WebRequestCommitStatusEnvironmentStatus{}
}

// wrcsMoreCSFixture is one CommitStatus of the readiness scenario, with its own repository on the SCM (so the SCM
// request log can tell its requests apart) and the Secret, ScmProvider and GitRepository that publish to it.
type wrcsMoreCSFixture struct {
	repoID  int64
	objects []client.Object
	cs      *promoterv1alpha1.CommitStatus
}

// wrcsMoreNewCSFixture creates a repository with one commit on the SCM and returns the objects (not yet created,
// all labelled with wrcsMoreCSInstanceID) of a CommitStatus with phase success on that commit.
func wrcsMoreNewCSFixture(ctx context.Context, stem string) *wrcsMoreCSFixture {
	GinkgoHelper()
	name := "wrcs-more-" + stem + "-" + utils.KubeSafeUniqueName(randomString(8))
	repo := scmTarget.newRepo(ctx, name)
	commit, err := scmTarget.admin.Commit(ctx, repo.ID, scmserver.CommitRequest{
		Branch: "main",
		Files:  map[string]string{"README.md": name},
	})
	Expect(err).NotTo(HaveOccurred())
	objMeta := func() metav1.ObjectMeta {
		return metav1.ObjectMeta{Name: name, Namespace: "default",
			Labels: map[string]string{promoterv1alpha1.InstanceIDLabel: wrcsMoreCSInstanceID}}
	}
	secret := &corev1.Secret{ObjectMeta: objMeta(), Data: scmTarget.secretData(repo)}
	provider := &promoterv1alpha1.ScmProvider{ObjectMeta: objMeta(), Spec: scmTarget.scmProviderSpec(repo, name)}
	gitRepo := &promoterv1alpha1.GitRepository{
		ObjectMeta: objMeta(),
		Spec: scmTarget.gitRepositorySpec(repo, promoterv1alpha1.ScmProviderObjectReference{
			Kind: promoterv1alpha1.ScmProviderKind,
			Name: name,
		}),
	}
	cs := &promoterv1alpha1.CommitStatus{
		ObjectMeta: objMeta(),
		Spec: promoterv1alpha1.CommitStatusSpec{
			RepositoryReference: promoterv1alpha1.ObjectReference{Name: name},
			Sha:                 commit.SHA,
			Name:                "wrcs-more-readiness",
			Description:         "published before the restart",
			Phase:               promoterv1alpha1.CommitPhaseSuccess,
		},
	}
	return &wrcsMoreCSFixture{repoID: repo.ID, objects: []client.Object{secret, provider, gitRepo, cs}, cs: cs}
}

// wrcsMoreExpectPublished checks that the CommitStatus is published and Ready for its current generation: the
// state CS-2 calls already published. It returns the CommitStatus as read.
func wrcsMoreExpectPublished(g Gomega, ctx context.Context, cs *promoterv1alpha1.CommitStatus) promoterv1alpha1.CommitStatus {
	var got promoterv1alpha1.CommitStatus
	g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(cs), &got)).To(Succeed())
	g.Expect(got.Status.ObservedGeneration).To(Equal(got.Generation), "CommitStatus %s: observedGeneration", got.Name)
	g.Expect(got.Status.Sha).To(Equal(got.Spec.Sha), "CommitStatus %s: status.sha", got.Name)
	g.Expect(got.Status.Phase).To(Equal(got.Spec.Phase), "CommitStatus %s: status.phase", got.Name)
	ready := meta.FindStatusCondition(got.Status.Conditions, string(promoterConditions.Ready))
	g.Expect(ready).NotTo(BeNil(), "CommitStatus %s: Ready condition", got.Name)
	g.Expect(ready.Status).To(Equal(metav1.ConditionTrue), "CommitStatus %s: Ready: %s", got.Name, ready.Message)
	return got
}

// wrcsMoreStatusRequests counts the commit status requests (check runs on GitHub) the SCM received for the
// repository since the given time. With writesOnly, only requests that can set a status count.
func wrcsMoreStatusRequests(g Gomega, ctx context.Context, repoID int64, since time.Time, writesOnly bool) int {
	records, err := scmTarget.admin.RequestsMatching(ctx, scmserver.RequestFilter{RepoID: repoID, Since: since})
	g.Expect(err).NotTo(HaveOccurred())
	n := 0
	for _, r := range records {
		route := strings.ToLower(r.Route)
		if r.Git || !(strings.Contains(route, "status") || strings.Contains(route, "check-runs")) {
			continue
		}
		if writesOnly && r.Method == http.MethodGet {
			continue
		}
		n++
	}
	return n
}

// wrcsMoreCSSetEvents returns the CommitStatusSet Events (CS-8) about the CommitStatus, by Event name, with their
// counts (Events may be folded, C-41).
func wrcsMoreCSSetEvents(g Gomega, ctx context.Context, cs *promoterv1alpha1.CommitStatus) map[string]corev1.Event {
	var list corev1.EventList
	g.Expect(k8sClient.List(ctx, &list, client.InNamespace(cs.Namespace))).To(Succeed())
	out := map[string]corev1.Event{}
	for _, e := range list.Items {
		if e.InvolvedObject.Name == cs.Name && e.Reason == constants.CommitStatusSetReason {
			out[e.Name] = e
		}
	}
	return out
}

// wrcsMoreEventCount is the number of occurrences an Event stands for.
func wrcsMoreEventCount(e corev1.Event) int32 {
	n := max(e.Count, 1)
	if e.Series != nil {
		n = max(n, e.Series.Count)
	}
	return n
}

// wrcsMoreNewCSSetEvents returns the CommitStatusSet Events about the CommitStatus that are new, or occurred again,
// since before was taken.
func wrcsMoreNewCSSetEvents(g Gomega, ctx context.Context, cs *promoterv1alpha1.CommitStatus, before map[string]corev1.Event) []corev1.Event {
	var out []corev1.Event
	for name, e := range wrcsMoreCSSetEvents(g, ctx, cs) {
		if old, ok := before[name]; !ok || wrcsMoreEventCount(e) > wrcsMoreEventCount(old) {
			out = append(out, e)
		}
	}
	return out
}

// wrcsMoreForceDelete deletes the objects, last first, removing any finalizers. Call it only when no copy of the
// implementation that manages them runs any more.
func wrcsMoreForceDelete(ctx context.Context, objs ...client.Object) {
	GinkgoHelper()
	for i := len(objs) - 1; i >= 0; i-- {
		obj := objs[i]
		Eventually(func(g Gomega) {
			err := k8sClient.Get(ctx, client.ObjectKeyFromObject(obj), obj)
			if client.IgnoreNotFound(err) == nil && err != nil {
				return
			}
			g.Expect(err).NotTo(HaveOccurred())
			if len(obj.GetFinalizers()) > 0 {
				obj.SetFinalizers(nil)
				g.Expect(k8sClient.Update(ctx, obj)).To(Succeed())
			}
			g.Expect(client.IgnoreNotFound(k8sClient.Delete(ctx, obj))).To(Succeed())
		}, constants.EventuallyTimeout).Should(Succeed())
	}
}

var _ = Describe("WebRequestCommitStatus metadata and redirects, and CommitStatus readiness", func() {
	Context("NamespaceMetadata of the WebRequestCommitStatus namespace", Ordered, func() {
		var (
			ctx      context.Context
			ns       string
			psName   string
			srv      *httptest.Server
			recorder *wrcsMoreRecorder
		)

		BeforeAll(func() {
			ctx = context.Background()
			recorder = &wrcsMoreRecorder{}
			srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				recorder.record(r.URL)
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusOK)
				_ = json.NewEncoder(w).Encode(map[string]any{"ok": true})
			}))
			DeferCleanup(srv.Close)

			// The WRCS lives in its own namespace, whose labels and annotations the scenarios read.
			ns = "wrcs-more-nsmeta-" + strings.ToLower(randomString(8))
			namespace := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{
				Name:        ns,
				Labels:      map[string]string{"team": "payments"},
				Annotations: map[string]string{"cost-center": "42"},
			}}
			Expect(k8sClient.Create(ctx, namespace)).To(Succeed())
			DeferCleanup(func(ctx SpecContext) {
				Expect(client.IgnoreNotFound(k8sClient.Delete(ctx, namespace))).To(Succeed())
			})

			var (
				scmSecret   *corev1.Secret
				scmProvider *promoterv1alpha1.ScmProvider
				gitRepo     *promoterv1alpha1.GitRepository
				ps          *promoterv1alpha1.PromotionStrategy
			)
			psName, scmSecret, scmProvider, gitRepo, _, _, ps = promotionStrategyResource(ctx, "wrcs-more-nsmeta", ns)
			ps.Spec.Environments = []promoterv1alpha1.Environment{{Branch: testBranchDevelopment}}
			ps.Spec.ProposedCommitStatuses = []promoterv1alpha1.CommitStatusSelector{{Key: wrcsMoreNSMetaKey}}
			setupInitialTestGitRepoOnServer(ctx, gitRepo)
			Expect(k8sClient.Create(ctx, scmSecret)).To(Succeed())
			Expect(k8sClient.Create(ctx, scmProvider)).To(Succeed())
			Expect(k8sClient.Create(ctx, gitRepo)).To(Succeed())
			declareDependentsSuccessfulGate(ps)
			Expect(k8sClient.Create(ctx, ps)).To(Succeed())
			createDependentsSuccessfulCommitStatus(ctx, ps)
			dscs := &promoterv1alpha1.DependentsSuccessfulCommitStatus{
				ObjectMeta: metav1.ObjectMeta{Name: ps.Spec.OrderCommitStatusRef.Name, Namespace: ns},
			}
			DeferCleanup(func(ctx SpecContext) {
				for _, obj := range []client.Object{dscs, ps, gitRepo, scmProvider, scmSecret} {
					_ = client.IgnoreNotFound(k8sClient.Delete(ctx, obj))
				}
			})
		})

		It("renders and evaluates the namespace's labels and annotations when namespaceMetadata is Enabled (WRCS-4, WRCS-12, WRCS-43, WRCS-46)", func() {
			wrcsMoreSetNamespaceMetadata(ctx, promoterv1alpha1.FeatureModeEnabled)
			wrcs := wrcsMoreNSMetaWRCS(psName+"-enabled", ns, psName, srv.URL+"/enabled"+wrcsMoreNSMetaQuery,
				`Response != nil ? (Response.StatusCode == 200 && NamespaceMetadata.Labels["team"] == "payments" && NamespaceMetadata.Annotations["cost-center"] == "42") : Phase == "success"`)
			Expect(k8sClient.Create(ctx, wrcs)).To(Succeed())
			DeferCleanup(func(ctx SpecContext) {
				Expect(client.IgnoreNotFound(k8sClient.Delete(ctx, wrcs))).To(Succeed())
			})

			Eventually(func(g Gomega) {
				env := wrcsMoreEnvStatus(g, ctx, client.ObjectKeyFromObject(wrcs), testBranchDevelopment)
				g.Expect(env.Phase).To(Equal(promoterv1alpha1.CommitPhaseSuccess),
					"the success expression sees the namespace's label and annotation (WRCS-46)")
				g.Expect(env.LastRequest.URL).To(HaveSuffix("/enabled?team=payments&cost=42"))
				queries := recorder.queries("/enabled")
				g.Expect(queries).NotTo(BeEmpty())
				for _, q := range queries {
					g.Expect(q.Get("team")).To(Equal("payments"), "the URL template sees the namespace's label (WRCS-43)")
					g.Expect(q.Get("cost")).To(Equal("42"), "the URL template sees the namespace's annotation (WRCS-43)")
				}
			}, constants.EventuallyTimeout).Should(Succeed())
		})

		It("prints the zero value of a map of strings for index on a missing key, whatever the options (TPL-1, WRCS-43)", func() {
			wrcsMoreSetNamespaceMetadata(ctx, promoterv1alpha1.FeatureModeEnabled)
			wrcs := wrcsMoreNSMetaWRCS(psName+"-missingkey", ns, psName,
				srv.URL+`/missingkey?v=x{{ index .NamespaceMetadata.Labels "absent" }}x`,
				`Response != nil ? Response.StatusCode == 200 : Phase == "success"`)
			Expect(k8sClient.Create(ctx, wrcs)).To(Succeed())
			DeferCleanup(func(ctx SpecContext) {
				Expect(client.IgnoreNotFound(k8sClient.Delete(ctx, wrcs))).To(Succeed())
			})

			Eventually(func(g Gomega) {
				env := wrcsMoreEnvStatus(g, ctx, client.ObjectKeyFromObject(wrcs), testBranchDevelopment)
				g.Expect(env.Phase).To(Equal(promoterv1alpha1.CommitPhaseSuccess))
				g.Expect(env.LastRequest.URL).To(HaveSuffix("/missingkey?v=xx"))
				queries := recorder.queries("/missingkey")
				g.Expect(queries).NotTo(BeEmpty())
				for _, q := range queries {
					g.Expect(q.Get("v")).To(Equal("xx"), "index on a missing key of a map of strings prints \"\" (TPL-1)")
				}
			}, constants.EventuallyTimeout).Should(Succeed())
		})

		It("gives empty NamespaceMetadata to templates and expressions when namespaceMetadata is Disabled (WRCS-4, C-11)", func() {
			wrcsMoreSetNamespaceMetadata(ctx, promoterv1alpha1.FeatureModeDisabled)
			wrcs := wrcsMoreNSMetaWRCS(psName+"-disabled", ns, psName, srv.URL+"/disabled"+wrcsMoreNSMetaQuery,
				`Response != nil ? (Response.StatusCode == 200 && NamespaceMetadata.Labels["team"] == "" && NamespaceMetadata.Annotations["cost-center"] == "") : Phase == "success"`)
			Expect(k8sClient.Create(ctx, wrcs)).To(Succeed())
			DeferCleanup(func(ctx SpecContext) {
				Expect(client.IgnoreNotFound(k8sClient.Delete(ctx, wrcs))).To(Succeed())
			})

			// The setting is live (C-11): it applies no later than the next evaluation that needs it. A watch-based
			// implementation may see the change one evaluation late, so the polling interval gives it another one.
			Eventually(func(g Gomega) {
				env := wrcsMoreEnvStatus(g, ctx, client.ObjectKeyFromObject(wrcs), testBranchDevelopment)
				g.Expect(env.Phase).To(Equal(promoterv1alpha1.CommitPhaseSuccess),
					"with namespaceMetadata Disabled the expression sees empty labels and annotations (WRCS-4, WRCS-46)")
				g.Expect(env.LastRequest.URL).To(HaveSuffix("/disabled?team=none&cost=none"))
				queries := recorder.queries("/disabled")
				g.Expect(queries).NotTo(BeEmpty())
				last := queries[len(queries)-1]
				g.Expect(last.Get("team")).To(Equal("none"), "the URL template sees no namespace label (WRCS-4)")
				g.Expect(last.Get("cost")).To(Equal("none"), "the URL template sees no namespace annotation (WRCS-4)")
			}, constants.EventuallyTimeout).Should(Succeed())
		})
	})

	Context("CommitStatus already published for its current generation", func() {
		// The original checked commitStatusAlreadyPublished directly. From outside, the only evaluation of a
		// CommitStatus that does not follow a change to it is the one at process start (CS-20), so this scenario
		// publishes six CommitStatuses with one copy of the implementation, stops it, changes five of them in one
		// way each while nothing runs, and starts another copy.
		It("publishes again at process start exactly the CommitStatuses not already published (CS-2, CS-5, CS-8, CS-20)", func() {
			if scmTarget.isFake() {
				Skip("needs the scm-server request log")
			}
			ctx := context.Background()

			ensureNamespace(ctx, wrcsMoreCSControllerNamespace)
			cc := controllerConfigurationForTests()
			cc.Namespace = wrcsMoreCSControllerNamespace
			instanceID := wrcsMoreCSInstanceID
			cc.Spec.InstanceID = &instanceID
			Expect(k8sClient.Create(ctx, cc)).To(Succeed())
			DeferCleanup(func(ctx SpecContext) {
				Expect(client.IgnoreNotFound(k8sClient.Delete(ctx, cc))).To(Succeed())
			})

			const (
				published    = "published"     // stays as published: must not be sent again
				specEdited   = "spec-edited"   // description changed: generation moved
				shaMoved     = "sha-moved"     // status.sha differs from spec.sha
				phaseMoved   = "phase-moved"   // status.phase differs from spec.phase
				readyFalse   = "ready-false"   // Ready is False for this generation
				readyMissing = "ready-missing" // no Ready condition
			)
			cases := []string{published, specEdited, shaMoved, phaseMoved, readyFalse, readyMissing}
			republished := cases[1:]
			fixtures := map[string]*wrcsMoreCSFixture{}
			for _, c := range cases {
				fixtures[c] = wrcsMoreNewCSFixture(ctx, c)
			}

			var stops []func()
			startCopy := func() { stops = append(stops, startExtraImpl(ctx, wrcsMoreCSControllerNamespace)) }
			DeferCleanup(func(ctx SpecContext) {
				for _, stop := range stops {
					stop()
				}
				for _, c := range cases {
					wrcsMoreForceDelete(ctx, fixtures[c].objects...)
				}
			})

			By("publishing every CommitStatus with a first copy of the implementation")
			for _, c := range cases {
				for _, obj := range fixtures[c].objects {
					Expect(k8sClient.Create(ctx, obj)).To(Succeed())
				}
			}
			startCopy()
			Eventually(func(g Gomega) {
				for _, c := range cases {
					wrcsMoreExpectPublished(g, ctx, fixtures[c].cs)
				}
			}, constants.EventuallyTimeout).Should(Succeed())
			stops[0]()

			By("changing five of them while no copy runs")
			Eventually(func(g Gomega) {
				var cs promoterv1alpha1.CommitStatus
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(fixtures[specEdited].cs), &cs)).To(Succeed())
				generation := cs.Generation
				cs.Spec.Description = "edited while no controller ran" // sha and phase stay the same
				g.Expect(k8sClient.Update(ctx, &cs)).To(Succeed())
				g.Expect(cs.Generation).To(BeNumerically(">", generation))
			}, constants.EventuallyTimeout).Should(Succeed())
			updateStatus := func(c string, change func(*promoterv1alpha1.CommitStatus)) {
				Eventually(func(g Gomega) {
					var cs promoterv1alpha1.CommitStatus
					g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(fixtures[c].cs), &cs)).To(Succeed())
					change(&cs)
					g.Expect(k8sClient.Status().Update(ctx, &cs)).To(Succeed())
				}, constants.EventuallyTimeout).Should(Succeed())
			}
			updateStatus(shaMoved, func(cs *promoterv1alpha1.CommitStatus) {
				cs.Status.Sha = strings.Repeat("0", 39) + "1"
			})
			updateStatus(phaseMoved, func(cs *promoterv1alpha1.CommitStatus) {
				cs.Status.Phase = promoterv1alpha1.CommitPhasePending
			})
			updateStatus(readyFalse, func(cs *promoterv1alpha1.CommitStatus) {
				meta.SetStatusCondition(&cs.Status.Conditions, metav1.Condition{
					Type:               string(promoterConditions.Ready),
					Status:             metav1.ConditionFalse,
					Reason:             string(promoterConditions.ReconciliationError),
					Message:            "set by the conformance suite",
					ObservedGeneration: cs.Generation,
				})
			})
			updateStatus(readyMissing, func(cs *promoterv1alpha1.CommitStatus) {
				cs.Status.Conditions = nil
			})

			since := time.Now()
			eventsBefore := map[string]map[string]corev1.Event{}
			for _, c := range cases {
				eventsBefore[c] = wrcsMoreCSSetEvents(Default, ctx, fixtures[c].cs)
			}
			var before promoterv1alpha1.CommitStatus
			Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(fixtures[published].cs), &before)).To(Succeed())

			By("starting a second copy, which evaluates every existing CommitStatus (CS-20)")
			startCopy()
			Eventually(func(g Gomega) {
				for _, c := range republished {
					f := fixtures[c]
					got := wrcsMoreExpectPublished(g, ctx, f.cs)
					g.Expect(wrcsMoreStatusRequests(g, ctx, f.repoID, since, true)).To(BeNumerically(">", 0),
						"%s: not already published (CS-2), so it is sent to the SCM again (CS-7)", c)
					want := fmt.Sprintf("Commit status %s set to %s for hash %s", got.Name, got.Spec.Phase, got.Spec.Sha)
					found := false
					for _, e := range wrcsMoreNewCSSetEvents(g, ctx, f.cs, eventsBefore[c]) {
						found = found || e.Message == want
					}
					expectEventEmitted(g, found)
				}
			}, constants.EventuallyTimeout).Should(Succeed())

			By("checking that the CommitStatus that was already published is left alone (CS-5)")
			Consistently(func(g Gomega) {
				f := fixtures[published]
				g.Expect(wrcsMoreStatusRequests(g, ctx, f.repoID, since, false)).To(BeZero(),
					"already published (CS-2): nothing is sent to the SCM (CS-5)")
				g.Expect(wrcsMoreNewCSSetEvents(g, ctx, f.cs, eventsBefore[published])).To(BeEmpty(),
					"already published: no CommitStatusSet Event (CS-5, CS-8)")
				got := wrcsMoreExpectPublished(g, ctx, f.cs)
				g.Expect(got.Status.Id).To(Equal(before.Status.Id))
			}, 5*time.Second, 500*time.Millisecond).Should(Succeed())
		})
	})
})
