/*
Copyright 2021.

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
	"testing"

	"github.com/medik8s/common/pkg/boundary"
	. "github.com/onsi/gomega"

	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
)

func TestIgnoreUntrustedNamespace(t *testing.T) {
	g := NewWithT(t)
	trust, err := boundary.NewTrust("operator")
	g.Expect(err).NotTo(HaveOccurred())
	// No client is provided. Ignored requests must return before any API call.
	for _, r := range []reconcile.Reconciler{
		&FenceAgentsRemediationReconciler{trust: trust},
		&FenceAgentsRemediationTemplateReconciler{trust: trust},
	} {
		req := ctrl.Request{NamespacedName: client.ObjectKey{Namespace: "tenant", Name: "test"}}
		result, err := r.Reconcile(t.Context(), req)
		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(result).To(Equal(ctrl.Result{}))
	}
}

func TestTrustedNamespaces(t *testing.T) {
	g := NewWithT(t)
	// MachineHealthCheck creates remediation requests in openshift-machine-api.
	trust, err := newNamespaceTrust("operator")
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(trust.IsTrusted("openshift-machine-api")).To(BeTrue())
	g.Expect(trust.IsTrusted("openshift-machine-api-other")).To(BeFalse())
}
