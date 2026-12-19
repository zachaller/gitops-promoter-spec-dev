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

// Black-box scenarios for ScmProvider / ClusterScmProvider Secret handling, provider resolution without a Secret,
// and the Argo CD Application cache. They port these white-box tests of the original:
//
//   - clusterscmprovider_controller_test.go "reports a missing secretRef for providers that need a secret" and
//     "resolves workloadIdentity without a secret": seen through a PullRequest that resolves its provider
//     (common.md C-82, C-83; pull-request.md PR-3).
//   - scmprovider_controller_test.go "keeps the ScmProvider around until the Secret finalizer removal actually
//     succeeds" (scm-provider.md SP-5, SP-10) and finalizer_utils_test.go "keeps cleaning up the other Secrets when
//     one update fails" (SP-8). The failing Secret update is made by a ValidatingAdmissionPolicy that refuses to
//     remove the Secret finalizer from one named Secret, so the implementation's own write is refused by the API
//     server exactly as the original's fake client refused it.
//   - finalizer_secret_cache_test.go "adds/removes the finalizer without dropping non-promoter data keys" (SP-10,
//     C-84).
//   - cache_application_crd_test.go "lists Application unfiltered when the CRD is installed on the host cluster"
//     (C-72, C-27, argocd-commit-status.md ACS-3, ACS-16) and "omits Application and still builds a cache when the
//     CRD is absent" (C-72, C-9, ACS-14): the second starts its own API server without the Application CRD and its
//     own copy of the implementation.
//
// Not portable:
//   - controllerconfiguration_controller_test.go "applies the setting to recorded metrics": metrics are optional
//     (common.md C-4) and spec.metrics MAY be ignored (C-16); no metric name or label is specified.
//   - controllerconfiguration_controller_test.go "leaves resourceVersion alone when an unchanged reconcile repeats":
//     rule C-38 is a SHOULD, and an outside client cannot make the ControllerConfiguration be evaluated again without
//     a change: by CC-1 it is evaluated only at start-up and on a generation change (which changes
//     status.observedGeneration), and an evaluation that writes nothing cannot be told apart from no evaluation.

import (
	"context"
	"net"
	"path/filepath"
	"strconv"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	admissionregistrationv1 "k8s.io/api/admissionregistration/v1"
	v1 "k8s.io/api/core/v1"
	k8serrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/rest"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"

	promoterv1alpha1 "github.com/zachaller/gitops-promoter-spec-dev/conformance/api/v1alpha1"
	"github.com/zachaller/gitops-promoter-spec-dev/conformance/internal/settings"
	"github.com/zachaller/gitops-promoter-spec-dev/conformance/internal/types/argocd"
	"github.com/zachaller/gitops-promoter-spec-dev/conformance/internal/types/conditions"
	"github.com/zachaller/gitops-promoter-spec-dev/conformance/internal/types/constants"
	"github.com/zachaller/gitops-promoter-spec-dev/conformance/internal/utils"
)

// misc2Name returns a unique object name starting with stem.
func misc2Name(stem string) string {
	return stem + "-" + utils.KubeSafeUniqueName(randomString(10))
}

// misc2Ready returns the Ready condition of conds, failing g when there is none.
func misc2Ready(g Gomega, conds []metav1.Condition, generation int64) *metav1.Condition {
	ready := meta.FindStatusCondition(conds, string(conditions.Ready))
	g.Expect(ready).NotTo(BeNil(), "no Ready condition yet")
	g.Expect(ready.ObservedGeneration).To(Equal(generation), "Ready condition is for another generation")
	return ready
}

// misc2SecretData is the data of the Secrets the scenarios create: a credential key and keys the promoter never
// reads, which rule C-84 says must survive every finalizer write.
func misc2SecretData() map[string][]byte {
	return map[string][]byte{
		"token":         []byte("scm-token"),
		"unrelated-key": []byte("keep-me"),
		"other.json":    []byte(`{"a":1}`),
	}
}

// misc2CreateSecret creates a Secret with misc2SecretData, a label and an annotation the promoter does not use, and
// the given finalizers, and removes those finalizers and the Secret when the spec ends.
func misc2CreateSecret(ctx context.Context, namespace, name string, finalizers ...string) *v1.Secret {
	GinkgoHelper()
	secret := &v1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name:        name,
			Namespace:   namespace,
			Labels:      map[string]string{"misc2.example.com/label": "keep"},
			Annotations: map[string]string{"misc2.example.com/annotation": "keep"},
			Finalizers:  finalizers,
		},
		Type: v1.SecretTypeOpaque,
		Data: misc2SecretData(),
	}
	Expect(k8sClient.Create(ctx, secret)).To(Succeed())
	DeferCleanup(func(ctx SpecContext) {
		Eventually(func(g Gomega) {
			var s v1.Secret
			err := k8sClient.Get(ctx, client.ObjectKeyFromObject(secret), &s)
			if k8serrors.IsNotFound(err) {
				return
			}
			g.Expect(err).NotTo(HaveOccurred())
			if len(s.Finalizers) > 0 {
				base := s.DeepCopy()
				s.Finalizers = nil
				g.Expect(k8sClient.Patch(ctx, &s, client.MergeFromWithOptions(base, client.MergeFromWithOptimisticLock{}))).To(Succeed())
			}
			g.Expect(client.IgnoreNotFound(k8sClient.Delete(ctx, &s))).To(Succeed())
		}, constants.EventuallyTimeout).Should(Succeed())
	})
	return secret
}

// misc2ExpectSecretUntouched checks that everything but metadata.finalizers is as misc2CreateSecret wrote it
// (scm-provider.md SP-10, common.md C-84).
func misc2ExpectSecretUntouched(g Gomega, s *v1.Secret) {
	g.Expect(s.Data).To(Equal(misc2SecretData()), "the Secret's data changed")
	g.Expect(s.Type).To(Equal(v1.SecretTypeOpaque))
	g.Expect(s.Labels).To(HaveKeyWithValue("misc2.example.com/label", "keep"))
	g.Expect(s.Annotations).To(HaveKeyWithValue("misc2.example.com/annotation", "keep"))
}

// misc2RefuseFinalizerRemoval installs a ValidatingAdmissionPolicy (and its binding) that makes the API server
// refuse every update of the named Secrets that removes finalizer, whoever sends it. It waits until the policy is
// in force, and returns a function that removes it and waits until the API server allows the removal again. The
// policy is also removed when the spec ends (before the Secrets' own cleanup, which was registered earlier).
func misc2RefuseFinalizerRemoval(ctx context.Context, namespace string, secretNames []string, finalizer string) (allow func()) {
	GinkgoHelper()
	name := misc2Name("misc2-refuse-finalizer-removal")
	failurePolicy := admissionregistrationv1.Fail
	policy := &admissionregistrationv1.ValidatingAdmissionPolicy{
		ObjectMeta: metav1.ObjectMeta{Name: name},
		Spec: admissionregistrationv1.ValidatingAdmissionPolicySpec{
			FailurePolicy: &failurePolicy,
			MatchConstraints: &admissionregistrationv1.MatchResources{
				ResourceRules: []admissionregistrationv1.NamedRuleWithOperations{{
					ResourceNames: secretNames,
					RuleWithOperations: admissionregistrationv1.RuleWithOperations{
						Operations: []admissionregistrationv1.OperationType{admissionregistrationv1.Update},
						Rule: admissionregistrationv1.Rule{
							APIGroups:   []string{""},
							APIVersions: []string{"v1"},
							Resources:   []string{"secrets"},
						},
					},
				}},
			},
			Validations: []admissionregistrationv1.Validation{{
				Expression: "!has(oldObject.metadata.finalizers) || !('" + finalizer + "' in oldObject.metadata.finalizers) || " +
					"(has(object.metadata.finalizers) && '" + finalizer + "' in object.metadata.finalizers)",
				Message: "conformance suite: removing " + finalizer + " from this Secret is refused",
			}},
		},
	}
	binding := &admissionregistrationv1.ValidatingAdmissionPolicyBinding{
		ObjectMeta: metav1.ObjectMeta{Name: name},
		Spec: admissionregistrationv1.ValidatingAdmissionPolicyBindingSpec{
			PolicyName:        name,
			ValidationActions: []admissionregistrationv1.ValidationAction{admissionregistrationv1.Deny},
			MatchResources: &admissionregistrationv1.MatchResources{
				NamespaceSelector: &metav1.LabelSelector{
					MatchLabels: map[string]string{"kubernetes.io/metadata.name": namespace},
				},
			},
		},
	}
	Expect(k8sClient.Create(ctx, policy)).To(Succeed())
	Expect(k8sClient.Create(ctx, binding)).To(Succeed())

	// probe tries, as a dry run, to remove the finalizer from the first Secret, which must carry it.
	probe := func(g Gomega) error {
		var s v1.Secret
		g.Expect(k8sClient.Get(ctx, types.NamespacedName{Namespace: namespace, Name: secretNames[0]}, &s)).To(Succeed())
		g.Expect(s.Finalizers).To(ContainElement(finalizer), "the probe Secret must carry the finalizer")
		controllerutil.RemoveFinalizer(&s, finalizer)
		return k8sClient.Update(ctx, &s, client.DryRunAll)
	}
	By("waiting until the API server refuses to remove the finalizer")
	Eventually(func(g Gomega) {
		err := probe(g)
		g.Expect(err).To(HaveOccurred())
		g.Expect(err.Error()).To(ContainSubstring("is refused"))
	}, constants.EventuallyTimeout).Should(Succeed())

	removed := false
	allow = func() {
		GinkgoHelper()
		if removed {
			return
		}
		removed = true
		Expect(client.IgnoreNotFound(k8sClient.Delete(ctx, binding))).To(Succeed())
		Expect(client.IgnoreNotFound(k8sClient.Delete(ctx, policy))).To(Succeed())
		Eventually(func(g Gomega) {
			var s v1.Secret
			err := k8sClient.Get(ctx, types.NamespacedName{Namespace: namespace, Name: secretNames[0]}, &s)
			if k8serrors.IsNotFound(err) {
				return
			}
			g.Expect(err).NotTo(HaveOccurred())
			if !controllerutil.ContainsFinalizer(&s, finalizer) {
				return
			}
			controllerutil.RemoveFinalizer(&s, finalizer)
			g.Expect(k8sClient.Update(ctx, &s, client.DryRunAll)).To(Succeed())
		}, constants.EventuallyTimeout).Should(Succeed())
	}
	DeferCleanup(func() { allow() })
	return allow
}

// misc2BumpGitHubAppID changes spec.github.appID of a ScmProvider, which changes its metadata.generation and so
// triggers an evaluation (scm-provider.md SP-2), also while it is being deleted.
func misc2BumpGitHubAppID(ctx context.Context, key types.NamespacedName) {
	GinkgoHelper()
	Eventually(func(g Gomega) {
		var p promoterv1alpha1.ScmProvider
		g.Expect(k8sClient.Get(ctx, key, &p)).To(Succeed())
		p.Spec.GitHub.AppID++
		g.Expect(k8sClient.Update(ctx, &p)).To(Succeed())
	}, constants.EventuallyTimeout).Should(Succeed())
}

// misc2DeleteAndWaitGone deletes obj (if it exists) and waits until it has left the API server.
func misc2DeleteAndWaitGone(ctx context.Context, obj client.Object) {
	GinkgoHelper()
	Expect(client.IgnoreNotFound(k8sClient.Delete(ctx, obj))).To(Succeed())
	Eventually(func(g Gomega) {
		err := k8sClient.Get(ctx, client.ObjectKeyFromObject(obj), obj)
		g.Expect(k8serrors.IsNotFound(err)).To(BeTrue(), "%s still exists", obj.GetName())
	}, constants.EventuallyTimeout).Should(Succeed())
}

// misc2PullRequest creates a GitRepository with spec and a PullRequest using it in namespace default, and deletes
// both when the spec ends. The PullRequest never gets an SCM pull request (status.id stays empty), so its deletion
// needs no SCM call (pull-request.md PR-11).
func misc2PullRequest(ctx context.Context, name string, repoSpec promoterv1alpha1.GitRepositorySpec) types.NamespacedName {
	GinkgoHelper()
	gitRepo := &promoterv1alpha1.GitRepository{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "default"},
		Spec:       repoSpec,
	}
	Expect(k8sClient.Create(ctx, gitRepo)).To(Succeed())
	DeferCleanup(func(ctx SpecContext) { misc2DeleteAndWaitGone(ctx, gitRepo) })

	pr := &promoterv1alpha1.PullRequest{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "default"},
		Spec: promoterv1alpha1.PullRequestSpec{
			RepositoryReference: promoterv1alpha1.ObjectReference{Name: name},
			Title:               "misc2 title",
			Description:         "misc2 description",
			TargetBranch:        testBranchDevelopment,
			SourceBranch:        testBranchDevelopmentNext,
			MergeSha:            "abc123def456789012345678901234567890abcd",
			State:               "open",
		},
	}
	Expect(k8sClient.Create(ctx, pr)).To(Succeed())
	key := client.ObjectKeyFromObject(pr)
	DeferCleanup(func(ctx SpecContext) {
		misc2DeleteAndWaitGone(ctx, &promoterv1alpha1.PullRequest{ObjectMeta: metav1.ObjectMeta{Name: key.Name, Namespace: key.Namespace}})
	})
	return key
}

// misc2PullRequestReady waits for the PullRequest's Ready condition for its current generation and returns it.
func misc2PullRequestReady(ctx context.Context, key types.NamespacedName) metav1.Condition {
	GinkgoHelper()
	var ready metav1.Condition
	Eventually(func(g Gomega) {
		var pr promoterv1alpha1.PullRequest
		g.Expect(k8sClient.Get(ctx, key, &pr)).To(Succeed())
		ready = *misc2Ready(g, pr.Status.Conditions, pr.Generation)
	}, constants.EventuallyTimeout).Should(Succeed())
	return ready
}

// misc2ExpectProviderReady waits until the provider reports Ready True for its current generation.
func misc2ExpectProviderReady(ctx context.Context, obj client.Object, conds func() []metav1.Condition) {
	GinkgoHelper()
	Eventually(func(g Gomega) {
		g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(obj), obj)).To(Succeed())
		ready := misc2Ready(g, conds(), obj.GetGeneration())
		g.Expect(ready.Status).To(Equal(metav1.ConditionTrue))
		g.Expect(ready.Reason).To(Equal(string(conditions.ReconciliationSuccess)))
	}, constants.EventuallyTimeout).Should(Succeed())
}

// misc2StartImplOn starts another copy of the implementation against the API server at restCfg, with namespace
// default as its controller namespace, waits until its webhook receiver accepts connections (start-up done, C-9),
// and stops it when the spec ends.
func misc2StartImplOn(ctx context.Context, name string, restCfg *rest.Config) *implProcess {
	GinkgoHelper()
	extraImplSeq++
	port := webhookReceiverPort + 100*extraImplSeq
	p := startImpl(ctx, name, restCfg, "default", port)
	DeferCleanup(p.stop)
	Eventually(func() error {
		if p.exited() {
			return StopTrying("the implementation exited:\n" + p.logTail(4000))
		}
		conn, err := net.DialTimeout("tcp", "127.0.0.1:"+strconv.Itoa(port), time.Second)
		if err != nil {
			return err //nolint:wrapcheck // polled by Eventually
		}
		return conn.Close() //nolint:wrapcheck // polled by Eventually
	}, 2*time.Minute, 250*time.Millisecond).Should(Succeed())
	return p
}

var _ = Describe("ScmProvider Secrets, ControllerConfiguration and caches", func() {
	var ctx context.Context

	BeforeEach(func() {
		ctx = context.Background()
	})

	Context("Secret finalizer writes", func() {
		DescribeTable("adds and removes the Secret finalizer without changing anything else in the Secret (SP-7, SP-5, SP-10, C-84)",
			func(kind string) {
				name := misc2Name("misc2-secret-keys")
				secret := misc2CreateSecret(ctx, "default", name)

				var provider client.Object
				var providerFinalizer, secretFinalizer string
				var conds func() []metav1.Condition
				if kind == promoterv1alpha1.ScmProviderKind {
					p := &promoterv1alpha1.ScmProvider{
						ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "default"},
						Spec: promoterv1alpha1.ScmProviderSpec{ScmProviderSpecCommon: promoterv1alpha1.ScmProviderSpecCommon{
							SecretRef: &v1.LocalObjectReference{Name: secret.Name},
							GitHub:    &promoterv1alpha1.GitHub{AppID: 1},
						}},
					}
					provider, conds = p, func() []metav1.Condition { return p.Status.Conditions }
					providerFinalizer, secretFinalizer = promoterv1alpha1.ScmProviderFinalizer, promoterv1alpha1.ScmProviderSecretFinalizer
				} else {
					// A ClusterScmProvider's Secret lives in the controller namespace, default in the suite.
					p := &promoterv1alpha1.ClusterScmProvider{
						ObjectMeta: metav1.ObjectMeta{Name: name},
						Spec: promoterv1alpha1.ClusterScmProviderSpec{ScmProviderSpecCommon: promoterv1alpha1.ScmProviderSpecCommon{
							SecretRef: &v1.LocalObjectReference{Name: secret.Name},
							GitHub:    &promoterv1alpha1.GitHub{AppID: 1},
						}},
					}
					provider, conds = p, func() []metav1.Condition { return p.Status.Conditions }
					providerFinalizer, secretFinalizer = promoterv1alpha1.ClusterScmProviderFinalizer, promoterv1alpha1.ClusterScmProviderSecretFinalizer
				}
				Expect(k8sClient.Create(ctx, provider)).To(Succeed())
				DeferCleanup(func(ctx SpecContext) { misc2DeleteAndWaitGone(ctx, provider) })

				By("the provider adds its finalizer to the Secret and leaves the rest of the Secret alone")
				misc2ExpectProviderReady(ctx, provider, conds)
				Eventually(func(g Gomega) {
					g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(provider), provider)).To(Succeed())
					g.Expect(provider.GetFinalizers()).To(ContainElement(providerFinalizer))
					var s v1.Secret
					g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(secret), &s)).To(Succeed())
					g.Expect(s.Finalizers).To(ContainElement(secretFinalizer))
					misc2ExpectSecretUntouched(g, &s)
				}, constants.EventuallyTimeout).Should(Succeed())

				By("deleting the provider removes the Secret finalizer and again leaves the rest of the Secret alone")
				misc2DeleteAndWaitGone(ctx, provider)
				var s v1.Secret
				Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(secret), &s)).To(Succeed())
				Expect(s.Finalizers).NotTo(ContainElement(secretFinalizer))
				Expect(s.DeletionTimestamp).To(BeNil())
				misc2ExpectSecretUntouched(Default, &s)
			},
			Entry("ScmProvider", promoterv1alpha1.ScmProviderKind),
			Entry("ClusterScmProvider", promoterv1alpha1.ClusterScmProviderKind),
		)

		It("keeps the ScmProvider and its finalizer while the Secret finalizer cannot be removed, and finishes deleting once it can (SP-5, SP-10, SP-20)", func() {
			const namespace = "misc2-secret-finalizer-stuck"
			ensureNamespace(ctx, namespace)
			name := misc2Name("misc2-stuck")
			secret := misc2CreateSecret(ctx, namespace, name)
			provider := &promoterv1alpha1.ScmProvider{
				ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: namespace},
				Spec: promoterv1alpha1.ScmProviderSpec{ScmProviderSpecCommon: promoterv1alpha1.ScmProviderSpecCommon{
					SecretRef: &v1.LocalObjectReference{Name: secret.Name},
					GitHub:    &promoterv1alpha1.GitHub{AppID: 1},
				}},
			}
			Expect(k8sClient.Create(ctx, provider)).To(Succeed())
			key := client.ObjectKeyFromObject(provider)
			DeferCleanup(func(ctx SpecContext) {
				misc2DeleteAndWaitGone(ctx, &promoterv1alpha1.ScmProvider{ObjectMeta: metav1.ObjectMeta{Name: key.Name, Namespace: key.Namespace}})
			})

			Eventually(func(g Gomega) {
				g.Expect(k8sClient.Get(ctx, key, provider)).To(Succeed())
				g.Expect(provider.Finalizers).To(ContainElement(promoterv1alpha1.ScmProviderFinalizer))
				var s v1.Secret
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(secret), &s)).To(Succeed())
				g.Expect(s.Finalizers).To(ContainElement(promoterv1alpha1.ScmProviderSecretFinalizer))
			}, constants.EventuallyTimeout).Should(Succeed())

			allow := misc2RefuseFinalizerRemoval(ctx, namespace, []string{secret.Name}, promoterv1alpha1.ScmProviderSecretFinalizer)

			By("deleting the ScmProvider while the API server refuses to remove the Secret finalizer")
			Expect(k8sClient.Delete(ctx, provider)).To(Succeed())
			Eventually(func(g Gomega) {
				g.Expect(k8sClient.Get(ctx, key, provider)).To(Succeed())
				g.Expect(provider.DeletionTimestamp).NotTo(BeNil())
				ready := misc2Ready(g, provider.Status.Conditions, provider.Generation)
				g.Expect(ready.Status).To(Equal(metav1.ConditionFalse))
				g.Expect(ready.Reason).To(Equal(string(conditions.ReconciliationError)))
			}, constants.EventuallyTimeout).Should(Succeed())

			By("the ScmProvider keeps its finalizer, so both cleanup steps are retried")
			Consistently(func(g Gomega) {
				g.Expect(k8sClient.Get(ctx, key, provider)).To(Succeed(), "the ScmProvider was deleted before its Secret finalizer was removed")
				g.Expect(provider.Finalizers).To(ContainElement(promoterv1alpha1.ScmProviderFinalizer))
				var s v1.Secret
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(secret), &s)).To(Succeed())
				g.Expect(s.Finalizers).To(ContainElement(promoterv1alpha1.ScmProviderSecretFinalizer))
			}, 5*time.Second, 250*time.Millisecond).Should(Succeed())

			By("once the removal is allowed, the next evaluation removes the Secret finalizer and then the ScmProvider")
			allow()
			// The failed evaluations may have backed off (C-35); a spec change triggers an evaluation (SP-2).
			misc2BumpGitHubAppID(ctx, key)
			Eventually(func(g Gomega) {
				err := k8sClient.Get(ctx, key, &promoterv1alpha1.ScmProvider{})
				g.Expect(k8serrors.IsNotFound(err)).To(BeTrue(), "the ScmProvider still exists")
			}, constants.EventuallyTimeout).Should(Succeed())
			var s v1.Secret
			Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(secret), &s)).To(Succeed())
			Expect(s.Finalizers).NotTo(ContainElement(promoterv1alpha1.ScmProviderSecretFinalizer))
			misc2ExpectSecretUntouched(Default, &s)
		})

		It("releases the other stale Secrets when removing the finalizer from one of them fails, and reports the failure (SP-8, SP-10)", func() {
			const namespace = "misc2-secret-finalizer-stale"
			ensureNamespace(ctx, namespace)
			stem := misc2Name("misc2-stale")
			fin := promoterv1alpha1.ScmProviderSecretFinalizer
			// Two Secrets carry the Secret finalizer but no ScmProvider in the namespace names them; the third is
			// the one the ScmProvider names.
			stuck := misc2CreateSecret(ctx, namespace, stem+"-a-stuck", fin)
			stale := misc2CreateSecret(ctx, namespace, stem+"-b-stale", fin)
			referenced := misc2CreateSecret(ctx, namespace, stem+"-c-referenced")

			allow := misc2RefuseFinalizerRemoval(ctx, namespace, []string{stuck.Name}, fin)

			provider := &promoterv1alpha1.ScmProvider{
				ObjectMeta: metav1.ObjectMeta{Name: stem, Namespace: namespace},
				Spec: promoterv1alpha1.ScmProviderSpec{ScmProviderSpecCommon: promoterv1alpha1.ScmProviderSpecCommon{
					SecretRef: &v1.LocalObjectReference{Name: referenced.Name},
					GitHub:    &promoterv1alpha1.GitHub{AppID: 1},
				}},
			}
			Expect(k8sClient.Create(ctx, provider)).To(Succeed())
			key := client.ObjectKeyFromObject(provider)
			DeferCleanup(func(ctx SpecContext) {
				allow()
				misc2DeleteAndWaitGone(ctx, &promoterv1alpha1.ScmProvider{ObjectMeta: metav1.ObjectMeta{Name: key.Name, Namespace: key.Namespace}})
			})

			finalizersOf := func(g Gomega, s *v1.Secret) []string {
				var got v1.Secret
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(s), &got)).To(Succeed())
				misc2ExpectSecretUntouched(g, &got)
				return got.Finalizers
			}

			By("the evaluation fails because of the refused Secret, after releasing the other stale Secret")
			Eventually(func(g Gomega) {
				g.Expect(k8sClient.Get(ctx, key, provider)).To(Succeed())
				ready := misc2Ready(g, provider.Status.Conditions, provider.Generation)
				g.Expect(ready.Status).To(Equal(metav1.ConditionFalse))
				g.Expect(ready.Reason).To(Equal(string(conditions.ReconciliationError)))
				g.Expect(ready.Message).To(ContainSubstring("failed to remove stale Secret finalizers"))
				g.Expect(finalizersOf(g, stale)).NotTo(ContainElement(fin), "the other stale Secret was not released")
				g.Expect(finalizersOf(g, referenced)).To(ContainElement(fin), "the referenced Secret did not get the finalizer")
				g.Expect(finalizersOf(g, stuck)).To(ContainElement(fin))
			}, constants.EventuallyTimeout).Should(Succeed())

			By("once the update is allowed, the next evaluation releases the last stale Secret and succeeds")
			allow()
			// The failed evaluations may have backed off (C-35); a spec change triggers an evaluation (SP-2).
			misc2BumpGitHubAppID(ctx, key)
			Eventually(func(g Gomega) {
				g.Expect(k8sClient.Get(ctx, key, provider)).To(Succeed())
				ready := misc2Ready(g, provider.Status.Conditions, provider.Generation)
				g.Expect(ready.Status).To(Equal(metav1.ConditionTrue))
				g.Expect(finalizersOf(g, stuck)).NotTo(ContainElement(fin))
				g.Expect(finalizersOf(g, stale)).NotTo(ContainElement(fin))
				g.Expect(finalizersOf(g, referenced)).To(ContainElement(fin))
			}, constants.EventuallyTimeout).Should(Succeed())
		})
	})

	Context("provider resolution without a Secret", func() {
		DescribeTable("reports a missing secretRef for a provider type that needs a Secret (C-82, PR-3)",
			func(kind string) {
				name := misc2Name("misc2-no-secretref")
				var provider client.Object
				var conds func() []metav1.Condition
				if kind == promoterv1alpha1.ScmProviderKind {
					p := &promoterv1alpha1.ScmProvider{
						ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "default"},
						Spec: promoterv1alpha1.ScmProviderSpec{ScmProviderSpecCommon: promoterv1alpha1.ScmProviderSpecCommon{
							GitHub: &promoterv1alpha1.GitHub{AppID: 1},
						}},
					}
					provider, conds = p, func() []metav1.Condition { return p.Status.Conditions }
				} else {
					p := &promoterv1alpha1.ClusterScmProvider{
						ObjectMeta: metav1.ObjectMeta{Name: name},
						Spec: promoterv1alpha1.ClusterScmProviderSpec{ScmProviderSpecCommon: promoterv1alpha1.ScmProviderSpecCommon{
							GitHub: &promoterv1alpha1.GitHub{AppID: 1},
						}},
					}
					provider, conds = p, func() []metav1.Condition { return p.Status.Conditions }
				}
				Expect(k8sClient.Create(ctx, provider)).To(Succeed())
				DeferCleanup(func(ctx SpecContext) { misc2DeleteAndWaitGone(ctx, provider) })

				By("the provider itself is Ready: its controller does not check credentials (SP-7, SP-9)")
				misc2ExpectProviderReady(ctx, provider, conds)

				By("a PullRequest that resolves it fails with the missing-secretRef error")
				key := misc2PullRequest(ctx, name, promoterv1alpha1.GitRepositorySpec{
					ScmProviderRef: promoterv1alpha1.ScmProviderObjectReference{Kind: kind, Name: name},
					GitHub:         &promoterv1alpha1.GitHubRepo{Owner: "misc2-owner", Name: "misc2-repo"},
				})
				Eventually(func(g Gomega) {
					var pr promoterv1alpha1.PullRequest
					g.Expect(k8sClient.Get(ctx, key, &pr)).To(Succeed())
					ready := misc2Ready(g, pr.Status.Conditions, pr.Generation)
					g.Expect(ready.Status).To(Equal(metav1.ConditionFalse))
					g.Expect(ready.Reason).To(Equal(string(conditions.ReconciliationError)))
					g.Expect(ready.Message).To(ContainSubstring(
						`failed to get PullRequest provider: ` + kind + ` "` + name + `" has no secretRef`))
				}, constants.EventuallyTimeout).Should(Succeed())
			},
			Entry("ScmProvider", promoterv1alpha1.ScmProviderKind),
			Entry("ClusterScmProvider", promoterv1alpha1.ClusterScmProviderKind),
		)

		It("resolves an Azure DevOps ClusterScmProvider with workloadIdentity without a Secret (C-83, PR-3, SP-7)", func() {
			name := misc2Name("misc2-azdo-wi")
			provider := &promoterv1alpha1.ClusterScmProvider{
				ObjectMeta: metav1.ObjectMeta{Name: name},
				Spec: promoterv1alpha1.ClusterScmProviderSpec{
					AzureDevOps: &promoterv1alpha1.ClusterAzureDevOps{
						AzureDevOps:      promoterv1alpha1.AzureDevOps{Organization: "misc2-org"},
						WorkloadIdentity: &promoterv1alpha1.AzureWorkloadIdentity{},
					},
				},
			}
			Expect(k8sClient.Create(ctx, provider)).To(Succeed())
			DeferCleanup(func(ctx SpecContext) { misc2DeleteAndWaitGone(ctx, provider) })

			By("the ClusterScmProvider is Ready without any Secret")
			misc2ExpectProviderReady(ctx, provider, func() []metav1.Condition { return provider.Status.Conditions })

			By("a PullRequest using it gets past provider resolution")
			// Workload identity itself is not exercised by the suite (scm-azuredevops.md AZ-2): the controller has no
			// federated token, so what happens after resolution is not checked. Resolution must succeed (C-83), so
			// the error, if any, is not a resolution error (PR-3).
			key := misc2PullRequest(ctx, name, promoterv1alpha1.GitRepositorySpec{
				ScmProviderRef: promoterv1alpha1.ScmProviderObjectReference{Kind: promoterv1alpha1.ClusterScmProviderKind, Name: name},
				AzureDevOps:    &promoterv1alpha1.AzureDevOpsRepo{Project: "misc2-project", Name: "misc2-repo"},
			})
			ready := misc2PullRequestReady(ctx, key)
			Expect(ready.Message).NotTo(ContainSubstring("failed to get PullRequest provider"))
			Expect(ready.Message).NotTo(ContainSubstring("has no secretRef"))
			Expect(ready.Message).NotTo(ContainSubstring("secret from ClusterScmProvider"))
		})
	})

	Context("Argo CD Applications", func() {
		It("reads main-cluster Applications in every namespace whatever their labels, including another instance's instance-id label (C-72, C-27, ACS-3, ACS-16)", func() {
			const otherNamespace = "misc2-argocd-apps"
			ensureNamespace(ctx, otherNamespace)

			name, scmSecret, scmProvider, gitRepo, _, _, promotionStrategy := promotionStrategyResource(ctx, "misc2-local-apps", "default")
			setupInitialTestGitRepoOnServer(ctx, gitRepo)
			promotionStrategy.Spec.Environments = []promoterv1alpha1.Environment{{Branch: testBranchStaging}}
			Expect(k8sClient.Create(ctx, scmSecret)).To(Succeed())
			DeferCleanup(func(ctx SpecContext) { Expect(client.IgnoreNotFound(k8sClient.Delete(ctx, scmSecret))).To(Succeed()) })
			Expect(k8sClient.Create(ctx, scmProvider)).To(Succeed())
			DeferCleanup(func(ctx SpecContext) { Expect(client.IgnoreNotFound(k8sClient.Delete(ctx, scmProvider))).To(Succeed()) })
			Expect(k8sClient.Create(ctx, gitRepo)).To(Succeed())
			DeferCleanup(func(ctx SpecContext) { Expect(client.IgnoreNotFound(k8sClient.Delete(ctx, gitRepo))).To(Succeed()) })
			Expect(k8sClient.Create(ctx, promotionStrategy)).To(Succeed())
			DeferCleanup(func(ctx SpecContext) {
				Expect(client.IgnoreNotFound(k8sClient.Delete(ctx, promotionStrategy))).To(Succeed())
			})

			selectorValue := utils.KubeSafeLabel(name)
			newApp := func(namespace, appName string, extraLabels map[string]string) *argocd.Application {
				labels := map[string]string{"misc2-local-app": selectorValue}
				for k, v := range extraLabels {
					labels[k] = v
				}
				return &argocd.Application{
					TypeMeta:   metav1.TypeMeta{Kind: "Application", APIVersion: "argoproj.io/v1alpha1"},
					ObjectMeta: metav1.ObjectMeta{Name: appName, Namespace: namespace, Labels: labels},
					Spec: argocd.ApplicationSpec{
						Source: &argocd.Source{RepoURL: testGitRepoCloneURL(gitRepo), TargetRevision: testBranchStaging},
					},
				}
			}
			labelled := newApp("default", name+"-labelled", map[string]string{
				promoterv1alpha1.InstanceIDLabel: "misc2-another-instance",
			})
			elsewhere := newApp(otherNamespace, name+"-elsewhere", nil)
			for _, app := range []*argocd.Application{labelled, elsewhere} {
				Expect(k8sClient.Create(ctx, app)).To(Succeed())
				DeferCleanup(func(ctx SpecContext) { Expect(client.IgnoreNotFound(k8sClient.Delete(ctx, app))).To(Succeed()) })
			}

			acs := &promoterv1alpha1.ArgoCDCommitStatus{
				ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "default"},
				Spec: promoterv1alpha1.ArgoCDCommitStatusSpec{
					PromotionStrategyRef: promoterv1alpha1.ObjectReference{Name: name},
					ApplicationSelector: &metav1.LabelSelector{
						MatchLabels: map[string]string{"misc2-local-app": selectorValue},
					},
				},
			}
			Expect(k8sClient.Create(ctx, acs)).To(Succeed())
			DeferCleanup(func(ctx SpecContext) { Expect(client.IgnoreNotFound(k8sClient.Delete(ctx, acs))).To(Succeed()) })

			Eventually(func(g Gomega) {
				var got promoterv1alpha1.ArgoCDCommitStatus
				g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(acs), &got)).To(Succeed())
				type selected struct{ Namespace, Name, Environment, ClusterName string }
				var sel []selected
				for _, a := range got.Status.ApplicationsSelected {
					sel = append(sel, selected{a.Namespace, a.Name, a.Environment, a.ClusterName})
				}
				g.Expect(sel).To(ConsistOf(
					selected{"default", labelled.Name, testBranchStaging, ""},
					selected{otherNamespace, elsewhere.Name, testBranchStaging, ""},
				))
			}, constants.EventuallyTimeout).Should(Succeed())
		})

		It("starts and evaluates without the Application CRD when watchLocalApplications is false, and then searches no main-cluster Applications (C-72, C-9, ACS-2, ACS-14)", func() {
			By("starting an API server with the promoter CRDs only, and a copy of the implementation against it")
			env, noArgoCfg := startTestEnv(filepath.Join("..", "..", "specs", "crds"))
			DeferCleanup(func() { Expect(env.Stop()).To(Succeed()) })
			noArgoClient, err := client.New(noArgoCfg, client.Options{Scheme: scheme})
			Expect(err).NotTo(HaveOccurred())
			cc := controllerConfigurationForTests()
			// The way to run without the Application CRD (C-72): with true and no CRD the program MAY exit.
			cc.Spec.ArgoCDCommitStatus.WatchLocalApplications = false
			Expect(noArgoClient.Create(ctx, cc)).To(Succeed())
			p := misc2StartImplOn(ctx, "misc2-no-argocd-crd", noArgoCfg)

			By("the ControllerConfiguration is evaluated (CC-4)")
			Eventually(func(g Gomega) {
				if p.exited() {
					StopTrying("the implementation exited (C-3, C-72):\n" + p.logTail(4000)).Now()
				}
				var got promoterv1alpha1.ControllerConfiguration
				g.Expect(noArgoClient.Get(ctx, types.NamespacedName{Namespace: "default", Name: settings.ControllerConfigurationName}, &got)).To(Succeed())
				ready := misc2Ready(g, got.Status.Conditions, got.Generation)
				g.Expect(ready.Status).To(Equal(metav1.ConditionTrue))
			}, constants.EventuallyTimeout).Should(Succeed())

			By("an ArgoCDCommitStatus finds no Applications: the main cluster is not searched and there are no remote clusters")
			acs := &promoterv1alpha1.ArgoCDCommitStatus{
				ObjectMeta: metav1.ObjectMeta{Name: "misc2-no-crd", Namespace: "default"},
				Spec: promoterv1alpha1.ArgoCDCommitStatusSpec{
					PromotionStrategyRef: promoterv1alpha1.ObjectReference{Name: "misc2-no-crd"},
					ApplicationSelector: &metav1.LabelSelector{
						MatchLabels: map[string]string{"misc2-app": "absent-crd"},
					},
				},
			}
			Expect(noArgoClient.Create(ctx, acs)).To(Succeed())
			Eventually(func(g Gomega) {
				if p.exited() {
					StopTrying("the implementation exited (C-3, C-72):\n" + p.logTail(4000)).Now()
				}
				var got promoterv1alpha1.ArgoCDCommitStatus
				g.Expect(noArgoClient.Get(ctx, client.ObjectKeyFromObject(acs), &got)).To(Succeed())
				ready := misc2Ready(g, got.Status.Conditions, got.Generation)
				g.Expect(ready.Status).To(Equal(metav1.ConditionFalse))
				g.Expect(ready.Message).To(ContainSubstring(
					"no Argo CD Applications found matching selector misc2-app=absent-crd - check that the clusters successfully engaged"))
				g.Expect(ready.Message).NotTo(ContainSubstring("on the local cluster"))
			}, constants.EventuallyTimeout).Should(Succeed())
			Expect(p.exited()).To(BeFalse(), "the implementation exited:\n%s", p.logTail(4000))
		})
	})
})
