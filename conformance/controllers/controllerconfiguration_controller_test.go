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

import (
	"context"
	_ "embed"
	"net"
	"strconv"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	promoterv1alpha1 "github.com/zachaller/gitops-promoter-spec-dev/conformance/api/v1alpha1"
	"github.com/zachaller/gitops-promoter-spec-dev/conformance/internal/settings"
	"github.com/zachaller/gitops-promoter-spec-dev/conformance/internal/types/constants"
)

//go:embed testdata/ControllerConfiguration.yaml
var testControllerConfigurationYAML string

var _ = Describe("ControllerConfiguration Controller", func() {
	Context("When unmarshalling the test data", func() {
		It("should unmarshal the ControllerConfiguration resource", func() {
			err := unmarshalYamlStrict(testControllerConfigurationYAML, &promoterv1alpha1.ControllerConfiguration{})
			Expect(err).ToNot(HaveOccurred())
		})
	})

	Context("When validating spec.<controller>.workQueue.rateLimiter", func() {
		ctx := context.Background()

		invalidConfiguration := func(name string, mutate func(rl *promoterv1alpha1.RateLimiter)) *promoterv1alpha1.ControllerConfiguration {
			cc, err := loadShippedControllerConfigurationForTests(name)
			Expect(err).NotTo(HaveOccurred())
			mutate(&cc.Spec.CommitStatus.WorkQueue.RateLimiter)
			return cc
		}

		It("rejects a rate limiter with no strategy", func() {
			cc := invalidConfiguration("rate-limiter-empty", func(rl *promoterv1alpha1.RateLimiter) {
				*rl = promoterv1alpha1.RateLimiter{}
			})
			err := k8sClient.Create(ctx, cc)
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("exactly one of the fields in [fastSlow exponentialFailure bucket maxOf] must be set"))
		})

		It("rejects an empty maxOf list", func() {
			cc := invalidConfiguration("rate-limiter-empty-maxof-list", func(rl *promoterv1alpha1.RateLimiter) {
				*rl = promoterv1alpha1.RateLimiter{}
			})
			// omitempty drops an empty slice, so send the literal empty list the way a YAML author would.
			u := &unstructured.Unstructured{}
			Expect(scheme.Convert(cc, u, nil)).To(Succeed())
			Expect(unstructured.SetNestedSlice(u.Object, []any{}, "spec", "commitStatus", "workQueue", "rateLimiter", "maxOf")).To(Succeed())
			err := k8sClient.Create(ctx, u)
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("should have at least 1 items"))
		})

		It("rejects a maxOf entry with no strategy", func() {
			cc := invalidConfiguration("rate-limiter-empty-maxof", func(rl *promoterv1alpha1.RateLimiter) {
				*rl = promoterv1alpha1.RateLimiter{MaxOf: []promoterv1alpha1.RateLimiterTypes{{}}}
			})
			err := k8sClient.Create(ctx, cc)
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("exactly one of fastSlow, exponentialFailure or bucket must be specified"))
		})
	})

	// Each spec starts its own copy of the implementation whose controller namespace (and therefore
	// ControllerConfiguration) is private to the spec, so the copy shutting down does not affect the
	// main implementation, and observes whether that process exits.
	Context("When spec.instanceID drifts from startup", func() {
		ctx := context.Background()

		// startWithControllerConfiguration creates the shipped ControllerConfiguration in namespace with
		// spec.instanceID set to startupInstanceID, then starts a copy of the implementation there.
		startWithControllerConfiguration := func(namespace string, startupInstanceID *string) (types.NamespacedName, *implProcess) {
			ensureNamespace(ctx, namespace)
			cc, err := loadShippedControllerConfigurationForTests(settings.ControllerConfigurationName)
			Expect(err).NotTo(HaveOccurred())
			cc.Namespace = namespace
			cc.Spec.InstanceID = startupInstanceID
			Expect(k8sClient.Create(ctx, cc)).To(Succeed())
			DeferCleanup(func() {
				Expect(client.IgnoreNotFound(k8sClient.Delete(ctx, cc))).To(Succeed())
			})
			return client.ObjectKeyFromObject(cc), startInstanceIDDriftImpl(ctx, namespace)
		}
		setSpecInstanceID := func(key types.NamespacedName, instanceID *string) {
			cc := &promoterv1alpha1.ControllerConfiguration{}
			Expect(k8sClient.Get(ctx, key, cc)).To(Succeed())
			base := cc.DeepCopy()
			cc.Spec.InstanceID = instanceID
			Expect(k8sClient.Patch(ctx, cc, client.MergeFrom(base))).To(Succeed())
		}
		expectShutdown := func(p *implProcess) {
			GinkgoHelper()
			Eventually(p.exited, constants.EventuallyTimeout, 250*time.Millisecond).Should(BeTrue(),
				"the implementation should shut down when spec.instanceID differs from its startup value")
		}
		expectNoShutdown := func(p *implProcess) {
			GinkgoHelper()
			Consistently(p.exited, 10*time.Second, 250*time.Millisecond).Should(BeFalse(),
				"the implementation should keep running; log tail:\n%s", p.logTail(4000))
		}

		It("does not shut down when startup and spec instanceID match", func() {
			_, p := startWithControllerConfiguration("ccdrift-match-default", nil)
			expectNoShutdown(p)
		})

		It("shuts down when spec.instanceID changes from default install", func() {
			wave0 := "wave-0"
			key, p := startWithControllerConfiguration("ccdrift-default-to-wave0", nil)
			setSpecInstanceID(key, &wave0)
			expectShutdown(p)
		})

		It("does not shut down when startup and spec instanceID are the same non-empty value", func() {
			wave0 := "wave-0"
			key, p := startWithControllerConfiguration("ccdrift-match-wave0", &wave0)
			setSpecInstanceID(key, &wave0)
			expectNoShutdown(p)
		})

		It("shuts down when spec.instanceID changes between non-empty values", func() {
			wave0 := "wave-0"
			wave1 := "wave-1"
			key, p := startWithControllerConfiguration("ccdrift-wave0-to-wave1", &wave0)
			setSpecInstanceID(key, &wave1)
			expectShutdown(p)
		})

		It("shuts down when spec.instanceID is cleared after multi-install startup", func() {
			wave0 := "wave-0"
			key, p := startWithControllerConfiguration("ccdrift-wave0-to-default", &wave0)
			setSpecInstanceID(key, nil)
			expectShutdown(p)
		})

		It("no-ops when the shipped ControllerConfiguration does not exist", func() {
			wave0 := "wave-0"
			const namespace = "ccdrift-other-objects"
			const otherNamespace = "ccdrift-other-namespace"
			_, p := startWithControllerConfiguration(namespace, nil)

			By("creating a ControllerConfiguration with another name in the controller namespace")
			otherName, err := loadShippedControllerConfigurationForTests("other-config")
			Expect(err).NotTo(HaveOccurred())
			otherName.Namespace = namespace
			otherName.Spec.InstanceID = &wave0
			Expect(k8sClient.Create(ctx, otherName)).To(Succeed())
			DeferCleanup(func() {
				Expect(client.IgnoreNotFound(k8sClient.Delete(ctx, otherName))).To(Succeed())
			})
			expectNoShutdown(p)

			By("creating the shipped ControllerConfiguration name in another namespace")
			ensureNamespace(ctx, otherNamespace)
			otherNS, err := loadShippedControllerConfigurationForTests(settings.ControllerConfigurationName)
			Expect(err).NotTo(HaveOccurred())
			otherNS.Namespace = otherNamespace
			otherNS.Spec.InstanceID = &wave0
			Expect(k8sClient.Create(ctx, otherNS)).To(Succeed())
			DeferCleanup(func() {
				Expect(client.IgnoreNotFound(k8sClient.Delete(ctx, otherNS))).To(Succeed())
			})
			expectNoShutdown(p)
		})
	})
})

// startInstanceIDDriftImpl starts another copy of the implementation against the main cluster with
// namespace as its controller namespace (like startExtraImpl, but it returns the process so a spec can
// observe it exiting) and waits until its webhook receiver accepts connections, which happens after it
// has read spec.instanceID at startup. The copy is stopped when the spec ends.
func startInstanceIDDriftImpl(ctx context.Context, namespace string) *implProcess {
	GinkgoHelper()
	extraImplSeq++
	port := webhookReceiverPort + 100*extraImplSeq
	p := startImpl(ctx, "drift-"+namespace, cfg, namespace, port)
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
