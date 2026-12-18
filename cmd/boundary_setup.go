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

package main

import (
	"context"
	"os"
	"time"

	"github.com/medik8s/common/pkg/boundary"

	"sigs.k8s.io/controller-runtime/pkg/manager"

	"github.com/medik8s/fence-agents-remediation/v5/api/v1alpha1"
	"github.com/medik8s/fence-agents-remediation/v5/pkg/utils"
)

// This file owns every line of the trusted-namespace boundary setup
// (CVE-2026-133354) so that backports only need to add a few-line call in
// main() instead of editing it in place.
//
// The boundary: FenceAgentsRemediation and FenceAgentsRemediationTemplate CRs
// are only honored in trusted namespaces - the operator's own namespace (from
// DEPLOYMENT_NAMESPACE) plus the openshift-workload-availability prefix. Fail
// closed: an operator that cannot build the boundary refuses to start.

// setupBoundary builds the Trust and the controller-side Gates for both CR
// kinds. It exits the process when the boundary cannot be determined (fail
// closed) - an operator running without its boundary would honor
// tenant-created CRs again.
func setupBoundary(mgr manager.Manager) (*boundary.Trust, *boundary.Gate, *boundary.Gate) {
	ns, err := utils.GetDeploymentNamespace()
	if err != nil {
		setupLog.Error(err, "failed to get deployed namespace from env var")
		os.Exit(1)
	}
	trust, err := boundary.NewTrust(ns)
	if err != nil {
		setupLog.Error(err, "failed to build the trusted-namespace boundary")
		os.Exit(1)
	}

	// The FAR gate releases the operator's own finalizer from terminating
	// foreign CRs so pre-fix leftovers can finish deleting.
	farGate, err := boundary.NewGate(trust,
		boundary.WithClient(mgr.GetClient()),
		boundary.WithRecorder(mgr.GetEventRecorderFor("FenceAgentsRemediation")),
		boundary.WithKind("FenceAgentsRemediation"),
		boundary.WithOwnedFinalizers(v1alpha1.FARFinalizer),
	)
	if err != nil {
		setupLog.Error(err, "failed to build the trusted-namespace gate")
		os.Exit(1)
	}

	// The template reconciler holds no finalizers; its gate exists so a
	// foreign template cannot trigger the fence-agent status validation,
	// which executes the template's agent against sampled nodes.
	fartGate, err := boundary.NewGate(trust,
		boundary.WithClient(mgr.GetClient()),
		boundary.WithRecorder(mgr.GetEventRecorderFor("FenceAgentsRemediationTemplate")),
		boundary.WithKind("FenceAgentsRemediationTemplate"),
	)
	if err != nil {
		setupLog.Error(err, "failed to build the trusted-namespace gate")
		os.Exit(1)
	}

	return trust, farGate, fartGate
}

// runBoundaryPreflight reports CRs of both kinds that the boundary is about to
// start ignoring, so an upgrade surfaces them instead of failing as silent
// remediation timeouts.
func runBoundaryPreflight(mgr manager.Manager, trust *boundary.Trust) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	// The API reader reads directly from the API server, so the scan works
	// before the manager's cache has started.
	result, err := boundary.Preflight(ctx, mgr.GetAPIReader(), trust,
		&v1alpha1.FenceAgentsRemediationList{},
		&v1alpha1.FenceAgentsRemediationTemplateList{},
	)
	if err != nil {
		setupLog.Error(err, "failed to scan for CRs outside the trusted namespaces")
		return
	}
	if result.HasIgnored() {
		setupLog.Info(result.String())
	}
}
