package controllers

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"sync/atomic"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	promoterv1alpha1 "github.com/zachaller/gitops-promoter-spec-dev/conformance/api/v1alpha1"
	promoterConditions "github.com/zachaller/gitops-promoter-spec-dev/conformance/internal/types/conditions"
	"github.com/zachaller/gitops-promoter-spec-dev/conformance/internal/types/constants"
)

// With authentication.scm, a redirect from the SCM host to another host must not be followed: the
// request fails and the other host never sees the SCM credentials.
var _ = Describe("WebRequestCommitStatus Controller - SCM redirect policy", func() {
	var (
		ctx               context.Context
		name              string
		scmSecret         *corev1.Secret
		scmProvider       *promoterv1alpha1.ScmProvider
		gitRepo           *promoterv1alpha1.GitRepository
		promotionStrategy *promoterv1alpha1.PromotionStrategy
		scmServer         *httptest.Server
		otherServer       *httptest.Server
		otherHits         atomic.Int32
		wrcs              *promoterv1alpha1.WebRequestCommitStatus
	)

	Context("when the SCM host redirects", Label(fakeSCMOnlyLabel), func() {
		BeforeEach(func() {
			ctx = context.Background()
			otherHits.Store(0)
			otherServer = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				otherHits.Add(1)
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusOK)
				_ = json.NewEncoder(w).Encode(map[string]any{"approved": true})
			}))
			scmServer = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/cross-host":
					http.Redirect(w, r, otherServer.URL+"/steal", http.StatusFound)
				case "/same-host":
					http.Redirect(w, r, scmServer.URL+"/final", http.StatusFound)
				default:
					w.Header().Set("Content-Type", "application/json")
					w.WriteHeader(http.StatusOK)
					_ = json.NewEncoder(w).Encode(map[string]any{"approved": true})
				}
			}))

			serverParsed, err := url.Parse(scmServer.URL)
			Expect(err).NotTo(HaveOccurred())

			name, scmSecret, scmProvider, gitRepo, _, _, promotionStrategy = promotionStrategyResource(ctx, "wrcs-scm-redirect", "default")
			scmProvider.Spec.Fake = &promoterv1alpha1.Fake{Domain: serverParsed.Host}
			promotionStrategy.Spec.Environments = []promoterv1alpha1.Environment{{Branch: testBranchDevelopment}}
			promotionStrategy.Spec.ProposedCommitStatuses = []promoterv1alpha1.CommitStatusSelector{{Key: "scm-redirect"}}
			setupInitialTestGitRepoOnServer(ctx, gitRepo)
			Expect(k8sClient.Create(ctx, scmSecret)).To(Succeed())
			Expect(k8sClient.Create(ctx, scmProvider)).To(Succeed())
			Expect(k8sClient.Create(ctx, gitRepo)).To(Succeed())
			declareDependentsSuccessfulGate(promotionStrategy)
			Expect(k8sClient.Create(ctx, promotionStrategy)).To(Succeed())
			createDependentsSuccessfulCommitStatus(ctx, promotionStrategy)
		})

		AfterEach(func() {
			for _, obj := range []client.Object{wrcs, promotionStrategy, gitRepo, scmProvider, scmSecret} {
				if obj != nil {
					_ = client.IgnoreNotFound(k8sClient.Delete(ctx, obj))
				}
			}
			wrcs, promotionStrategy, gitRepo, scmProvider, scmSecret = nil, nil, nil, nil, nil
			if scmServer != nil {
				scmServer.Close()
				scmServer = nil
			}
			if otherServer != nil {
				otherServer.Close()
				otherServer = nil
			}
		})

		newWRCS := func(suffix, path string) *promoterv1alpha1.WebRequestCommitStatus {
			return &promoterv1alpha1.WebRequestCommitStatus{
				Name:      name + suffix,
				Namespace: "default",
				Spec: promoterv1alpha1.WebRequestCommitStatusSpec{
					PromotionStrategyRef: promoterv1alpha1.ObjectReference{Name: name},
					Key:                  "scm-redirect",
					ReportOn:             constants.CommitRefProposed,
					HTTPRequest: promoterv1alpha1.HTTPRequestSpec{
						URLTemplate:    scmServer.URL + path,
						MethodTemplate: "GET",
						Timeout:        metav1.Duration{Duration: 10 * time.Second},
						Authentication: &promoterv1alpha1.HTTPAuthentication{Scm: &promoterv1alpha1.Scm{}},
					},
					Success: promoterv1alpha1.SuccessSpec{
						When: promoterv1alpha1.WhenWithOutputSpec{
							Expression: `Response != nil ? (Response.StatusCode == 200 && Response.Body.approved == true) : Phase == "success"`,
						},
					},
					Mode: promoterv1alpha1.ModeSpec{
						Polling: &promoterv1alpha1.PollingModeSpec{Interval: metav1.Duration{Duration: 5 * time.Second}},
					},
				},
			}
		}

		It("refuses a redirect to another host and never contacts it", func() {
			wrcs = newWRCS("-cross", "/cross-host")
			Expect(k8sClient.Create(ctx, wrcs)).To(Succeed())

			Eventually(func(g Gomega) {
				var fetched promoterv1alpha1.WebRequestCommitStatus
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(wrcs), &fetched)).To(Succeed())
				ready := meta.FindStatusCondition(fetched.Status.Conditions, string(promoterConditions.Ready))
				g.Expect(ready).NotTo(BeNil())
				g.Expect(ready.Status).To(Equal(metav1.ConditionFalse))
				g.Expect(ready.Message).NotTo(BeEmpty())
			}, constants.EventuallyTimeout).Should(Succeed())
			Expect(otherHits.Load()).To(BeZero(), "the other host must never receive the SCM-authenticated request")
		})

		It("follows a redirect that stays on the SCM host", func() {
			wrcs = newWRCS("-same", "/same-host")
			Expect(k8sClient.Create(ctx, wrcs)).To(Succeed())

			Eventually(func(g Gomega) {
				var fetched promoterv1alpha1.WebRequestCommitStatus
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(wrcs), &fetched)).To(Succeed())
				g.Expect(fetched.Status.Environments).To(HaveLen(1))
				g.Expect(fetched.Status.Environments[0].Phase).To(Equal(promoterv1alpha1.CommitPhaseSuccess))
			}, constants.EventuallyTimeout).Should(Succeed())
		})
	})
})
