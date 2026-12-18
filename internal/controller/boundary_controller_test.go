/*
Copyright 2026.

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
package controller

import (
	"context"
	"strings"
	"time"

	"github.com/medik8s/common/pkg/boundary"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/intstr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"

	"github.com/medik8s/fence-agents-remediation/v5/api/v1alpha1"
	"github.com/medik8s/fence-agents-remediation/v5/pkg/utils"
)

// The trusted-namespace boundary (CVE-2026-133354): FenceAgentsRemediation and
// FenceAgentsRemediationTemplate CRs outside the trusted namespaces (the
// operator's own namespace - defaultNamespace in this suite - plus the
// openshift-workload-availability prefix) are ignored before any side effect.
var _ = Describe("FAR trusted-namespace boundary", func() {
	const foreignNamespace = "far-boundary-tenant-ns"
	const trustedPrefixNamespace = "openshift-workload-availability-eu"

	// Parameters a fully honored FAR CR would run the fence agent with.
	boundaryShareParam := map[v1alpha1.ParameterName]string{
		"--username": "admin",
		"--password": "password",
		"--action":   "reboot",
		"--ip":       "192.168.111.1",
		"--lanplus":  "",
	}
	boundaryNodeParam := map[v1alpha1.ParameterName]map[v1alpha1.NodeName]string{
		"--ipport": {workerNode: "6230"},
	}

	var node *corev1.Node
	var boundaryFAR *v1alpha1.FenceAgentsRemediation

	ensureNamespace := func(name string) {
		ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: name}}
		if err := k8sClient.Create(context.Background(), ns); err != nil {
			Expect(apierrors.IsAlreadyExists(err)).To(BeTrue(), "failed to create namespace %s: %v", name, err)
		}
	}

	// createBoundaryFAR builds a FAR CR that the controller would fully act on
	// (a valid target node, an existing agent) if the boundary were not
	// enforced.
	createBoundaryFAR := func(namespace string) *v1alpha1.FenceAgentsRemediation {
		far := getFenceAgentsRemediation(workerNode, fenceAgentIPMI, boundaryShareParam, boundaryNodeParam,
			v1alpha1.ResourceDeletionRemediationStrategy)
		far.Namespace = namespace
		return far
	}

	ensureNode := func() {
		node = utils.GetNode("", workerNode)
		Expect(k8sClient.Create(context.Background(), node)).To(Succeed())
		DeferCleanup(func() {
			if err := k8sClient.Delete(context.Background(), node); err != nil && !apierrors.IsNotFound(err) {
				Expect(err).NotTo(HaveOccurred())
			}
		})
	}

	cleanupBoundaryFAR := func(far *v1alpha1.FenceAgentsRemediation) {
		DeferCleanup(func() {
			// Delete first; for a trusted CR the operator's own deletion path
			// may or may not complete under the fake executor, so any
			// surviving finalizer is force-stripped and the delete retried.
			current := &v1alpha1.FenceAgentsRemediation{}
			if err := k8sClient.Get(context.Background(), client.ObjectKeyFromObject(far), current); err != nil {
				Expect(apierrors.IsNotFound(err)).To(BeTrue())
				clearEvents()
				return
			}
			var force client.GracePeriodSeconds = 0
			Expect(k8sClient.Delete(context.Background(), current, force)).To(Succeed())

			Eventually(func() bool {
				check := &v1alpha1.FenceAgentsRemediation{}
				err := k8sClient.Get(context.Background(), client.ObjectKeyFromObject(far), check)
				if apierrors.IsNotFound(err) {
					return true
				}
				if err != nil {
					return false
				}
				if controllerutil.ContainsFinalizer(check, v1alpha1.FARFinalizer) {
					stripped := check.DeepCopy()
					controllerutil.RemoveFinalizer(stripped, v1alpha1.FARFinalizer)
					if updateErr := k8sClient.Update(context.Background(), stripped); updateErr != nil {
						return false
					}
					_ = k8sClient.Delete(context.Background(), stripped, force)
				}
				return false
			}, 15*time.Second, 250*time.Millisecond).Should(BeTrue(),
				"boundary test FAR CR must be deleted during cleanup")
			clearEvents()
		})
	}

	BeforeEach(func() {
		ensureNamespace(foreignNamespace)
		ensureNamespace(trustedPrefixNamespace)
		clearEvents()
	})

	Context("FAR CR created in an untrusted namespace", func() {
		remediationTaint := utils.CreateRemediationTaint()

		BeforeEach(func() {
			ensureNode()
			boundaryFAR = createBoundaryFAR(foreignNamespace)
			Expect(k8sClient.Create(context.Background(), boundaryFAR)).To(Succeed())
			cleanupBoundaryFAR(boundaryFAR)
		})

		It("is ignored: no finalizer, no remediation, boundary warning event", func() {
			By("no finalizer is ever added")
			Consistently(func() ([]string, error) {
				err := k8sClient.Get(context.Background(), client.ObjectKeyFromObject(boundaryFAR), boundaryFAR)
				return boundaryFAR.Finalizers, err
			}, 5*time.Second, 250*time.Millisecond).Should(BeEmpty())

			By("the node is never tainted")
			Consistently(func() (bool, error) {
				currentNode := &corev1.Node{}
				err := k8sClient.Get(context.Background(), client.ObjectKey{Name: workerNode}, currentNode)
				if err != nil {
					return false, err
				}
				return utils.TaintExists(currentNode.Spec.Taints, &remediationTaint), nil
			}, 5*time.Second, 250*time.Millisecond).Should(BeFalse())

			By("no remediation event is emitted")
			verifyNoEvent(corev1.EventTypeNormal, utils.EventReasonAddFinalizer, utils.EventMessageAddFinalizer)
			verifyNoEvent(corev1.EventTypeNormal, utils.EventReasonRemediationStarted, utils.EventMessageRemediationStarted)

			By("a boundary warning event is emitted on the CR")
			verifyBoundaryEvent(boundary.EventReasonUntrustedNamespace, "only trusted namespaces are allowed")
		})
	})

	Context("terminating foreign FAR CR with the operator's finalizer", func() {
		BeforeEach(func() {
			ensureNode()
			boundaryFAR = createBoundaryFAR(foreignNamespace)
			boundaryFAR.Finalizers = []string{v1alpha1.FARFinalizer}
			Expect(k8sClient.Create(context.Background(), boundaryFAR)).To(Succeed())
			Expect(k8sClient.Delete(context.Background(), boundaryFAR)).To(Succeed())
			cleanupBoundaryFAR(boundaryFAR)
		})

		It("gets its finalizer released so it can finish deleting", func() {
			Eventually(func() bool {
				return apierrors.IsNotFound(k8sClient.Get(context.Background(),
					client.ObjectKeyFromObject(boundaryFAR), boundaryFAR))
			}, 10*time.Second, 250*time.Millisecond).Should(BeTrue(),
				"terminating foreign CR should be garbage collected after finalizer release")
		})
	})

	Context("FAR CR created in a trusted platform prefix namespace", func() {
		BeforeEach(func() {
			ensureNode()
			boundaryFAR = createBoundaryFAR(trustedPrefixNamespace)
			Expect(k8sClient.Create(context.Background(), boundaryFAR)).To(Succeed())
			cleanupBoundaryFAR(boundaryFAR)
		})

		It("is honored like the operator namespace", func() {
			By("the operator's finalizer is added")
			Eventually(func(g Gomega) {
				current := &v1alpha1.FenceAgentsRemediation{}
				g.Expect(k8sClient.Get(context.Background(), client.ObjectKeyFromObject(boundaryFAR), current)).To(Succeed())
				g.Expect(controllerutil.ContainsFinalizer(current, v1alpha1.FARFinalizer)).To(BeTrue())
			}, timeoutPreRemediation, pollInterval).Should(Succeed())

			By("the finalizer event is emitted, proving the reconciler acted")
			// Reconcile persists the finalizer before it emits the event, so
			// the finalizer assertion above can succeed while the event has
			// not been emitted yet. Await the event instead of checking the
			// recorder once: the non-blocking matcher restores unmatched
			// events on every poll, so late arrivals from other causes are
			// not lost either.
			Eventually(func() bool {
				return isEventOccurred(corev1.EventTypeNormal, utils.EventReasonAddFinalizer, utils.EventMessageAddFinalizer)
			}, 5*time.Second, 250*time.Millisecond).Should(BeTrue())
		})
	})

	Context("FenceAgentsRemediationTemplate created in an untrusted namespace", func() {
		var boundaryFART *v1alpha1.FenceAgentsRemediationTemplate

		BeforeEach(func() {
			boundaryFART = &v1alpha1.FenceAgentsRemediationTemplate{
				ObjectMeta: metav1.ObjectMeta{Name: workerNode, Namespace: foreignNamespace},
				Spec: v1alpha1.FenceAgentsRemediationTemplateSpec{
					Template: v1alpha1.FenceAgentsRemediationTemplateResource{
						Spec: v1alpha1.FenceAgentsRemediationSpec{
							Agent:               fenceAgentIPMI,
							RemediationStrategy: v1alpha1.ResourceDeletionRemediationStrategy,
							SharedParameters:    boundaryShareParam,
							NodeParameters:      boundaryNodeParam,
						},
					},
				},
			}
			// Status validation would execute the template's agent against
			// sampled nodes; ask for one sample so the reconciler has a
			// reason to run it if the boundary were not enforced.
			boundaryFART.Spec.StatusValidationSample = &intstr.IntOrString{Type: intstr.Int, IntVal: 1}
			Expect(k8sClient.Create(context.Background(), boundaryFART)).To(Succeed())
			DeferCleanup(func() {
				_ = k8sClient.Delete(context.Background(), boundaryFART)
				clearEvents()
			})
		})

		It("is ignored: no status validation runs, boundary warning event", func() {
			By("no validation status is ever set")
			Consistently(func() ([]metav1.Condition, error) {
				current := &v1alpha1.FenceAgentsRemediationTemplate{}
				err := k8sClient.Get(context.Background(), client.ObjectKeyFromObject(boundaryFART), current)
				return current.Status.Conditions, err
			}, 5*time.Second, 250*time.Millisecond).Should(BeEmpty())

			By("a boundary warning event is emitted on the template")
			verifyBoundaryEvent(boundary.EventReasonUntrustedNamespace, "only trusted namespaces are allowed")
		})
	})
})

// verifyBoundaryEvent matches events emitted by the boundary gate, which
// (unlike FAR's own events) do not carry the "[remediation]" message prefix.
func verifyBoundaryEvent(reason, messageSubstring string) {
	EventuallyWithOffset(1, func() bool {
		return isBoundaryEventOccurred(reason, messageSubstring)
	}, 5*time.Second, 250*time.Millisecond).Should(BeTrue())
}

func isBoundaryEventOccurred(reason, messageSubstring string) bool {
	match := false
	// Unmatched events are collected in test-owned storage: sizing a buffer
	// from a live channel would deadlock the drain loop if the recorder
	// emits more events while we are draining it.
	var unmatched []string
	for {
		select {
		case event := <-fakeRecorder.Events:
			if strings.Contains(event, reason) && strings.Contains(event, messageSubstring) {
				match = true
			} else {
				unmatched = append(unmatched, event)
			}
		default:
			// Restore non-blockingly: the channel was just drained of exactly
			// these events, so this only hits the default branch if a
			// concurrent producer filled it again mid-restore.
			for _, e := range unmatched {
				select {
				case fakeRecorder.Events <- e:
				default:
				}
			}
			return match
		}
	}
}
