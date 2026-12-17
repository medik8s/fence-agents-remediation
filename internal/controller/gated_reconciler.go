package controller

import (
	"context"

	"github.com/medik8s/common/pkg/boundary"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	v1alpha1 "github.com/medik8s/fence-agents-remediation/v5/api/v1alpha1"
)

// GatedReconciler wraps a reconciler with the trusted-namespace boundary
// (CVE-2026-133354): a CR outside the trusted namespaces (the operator's own
// namespace plus the openshift-workload-availability prefix) is ignored before
// any side effect. It is generic so both CR kinds - FenceAgentsRemediation and
// FenceAgentsRemediationTemplate - share one implementation.
//
// It lives in its own file so backports do not have to modify the wrapped
// reconcilers' Reconcile: SetupWithManager installs the wrapper and Reconcile
// stays byte-identical to the pre-fix code, which keeps the cherry-pick
// conflict surface to a struct field, this file, and a one-line
// SetupWithManager change.
type GatedReconciler[T client.Object] struct {
	// Gate enforces the trusted-namespace boundary. Required: reconciling
	// without it fails closed rather than trusting everything.
	Gate *boundary.Gate
	// Reader fetches the gated CR. Usually the wrapped reconciler's client.
	Reader client.Reader
	// New returns a fresh, empty object of the gated kind.
	New func() T
	// Next is the wrapped reconciler.
	Next reconcile.Reconciler
}

var _ reconcile.Reconciler = &GatedReconciler[*v1alpha1.FenceAgentsRemediation]{}

// Reconcile enforces the boundary and delegates. A foreign-namespace CR is
// ignored (the Gate already emitted a warning event on it); a terminating
// foreign CR gets the operator's finalizers released so pre-fix leftovers can
// finish deleting.
//
// NotFound returns immediately instead of delegating: the wrapped reconciler
// would re-fetch the CR, and a CR created in that gap would be processed
// ungated. A fresh CREATE event always queues a new reconcile, and that
// reconcile runs the gate first - so nothing is lost by returning here (both
// wrapped paths only log "not found" for a missing CR).
func (r *GatedReconciler[T]) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	if r.Gate == nil {
		return ctrl.Result{}, errGateNotWired
	}
	obj := r.New()
	if err := r.Reader.Get(ctx, req.NamespacedName, obj); err != nil {
		if apierrors.IsNotFound(err) {
			return ctrl.Result{}, nil
		}
		return ctrl.Result{}, err
	}
	if err := r.Gate.Check(ctx, obj); err != nil {
		if isUntrusted(err) {
			return ctrl.Result{}, nil
		}
		return ctrl.Result{}, err
	}
	return r.Next.Reconcile(ctx, req)
}
