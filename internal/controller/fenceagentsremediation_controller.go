/*
Copyright 2022.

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
	"errors"
	"fmt"
	"maps"
	"slices"
	"time"

	"github.com/go-logr/logr"
	commonAnnotations "github.com/medik8s/common/pkg/annotations"
	"github.com/medik8s/common/pkg/boundary"
	commonConditions "github.com/medik8s/common/pkg/conditions"
	commonEvents "github.com/medik8s/common/pkg/events"
	commonResources "github.com/medik8s/common/pkg/resources"

	corev1 "k8s.io/api/core/v1"
	apiErrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	utilErrors "k8s.io/apimachinery/pkg/util/errors"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/client-go/tools/record"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"

	"github.com/medik8s/fence-agents-remediation/v5/api/v1alpha1"
	"github.com/medik8s/fence-agents-remediation/v5/pkg/cli"
	"github.com/medik8s/fence-agents-remediation/v5/pkg/utils"
)

// FenceAgentsRemediationReconciler reconciles a FenceAgentsRemediation object
type FenceAgentsRemediationReconciler struct {
	client.Client
	Log      logr.Logger
	Scheme   *runtime.Scheme
	Recorder record.EventRecorder
	Executor *cli.Executer
	// Gate enforces the trusted-namespace boundary (CVE-2026-133354):
	// FenceAgentsRemediation CRs outside the trusted namespaces (the
	// operator's own namespace plus the openshift-workload-availability
	// prefix) are ignored before any side effect. It is required; the
	// GatedReconciler installed by SetupWithManager fails closed if it is
	// not wired.
	Gate *boundary.Gate
}

// SetupWithManager sets up the controller with the Manager. The reconciler is
// wrapped in a GatedReconciler so the trusted-namespace boundary runs before
// any side effect while Reconcile itself stays unmodified (see
// gated_reconciler.go for why that matters for backports).
func (r *FenceAgentsRemediationReconciler) SetupWithManager(mgr ctrl.Manager) error {
	return ctrl.NewControllerManagedBy(mgr).
		For(&v1alpha1.FenceAgentsRemediation{}).
		Complete(&GatedReconciler[*v1alpha1.FenceAgentsRemediation]{
			Gate:   r.Gate,
			Reader: r.Client,
			New:    func() *v1alpha1.FenceAgentsRemediation { return &v1alpha1.FenceAgentsRemediation{} },
			Next:   r,
		})
}

// +kubebuilder:rbac:groups=storage.k8s.io,resources=volumeattachments,verbs=get;list;watch;delete
// +kubebuilder:rbac:groups=core,resources=pods/exec,verbs=create
// +kubebuilder:rbac:groups=core,resources=pods,verbs=get;list;watch;update;delete;deletecollection
// +kubebuilder:rbac:groups="",resources=secrets,verbs=get;list;watch,namespace=system
// +kubebuilder:rbac:groups="",resources=nodes,verbs=get;list;watch;update
// +kubebuilder:rbac:groups="",resources=namespaces,verbs=get;list;watch
// +kubebuilder:rbac:groups=fence-agents-remediation.medik8s.io,resources=fenceagentsremediations,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=fence-agents-remediation.medik8s.io,resources=fenceagentsremediations/status,verbs=get;update;patch
// +kubebuilder:rbac:groups=fence-agents-remediation.medik8s.io,resources=fenceagentsremediations/finalizers,verbs=update
// +kubebuilder:rbac:groups=core,resources=events,verbs=create;patch

// Reconcile is part of the main kubernetes reconciliation loop which aims to
// move the current state of the cluster closer to the desired state.
// TODO(user): Modify the Reconcile function to compare the state specified by
// the FenceAgentsRemediation object against the actual cluster state, and then
// perform operations to make the cluster state reflect the state specified by
// the user.
//
// For more details, check Reconcile and its Result here:
// - https://pkg.go.dev/sigs.k8s.io/controller-runtime@v0.11.2/pkg/reconcile
func (r *FenceAgentsRemediationReconciler) Reconcile(ctx context.Context, req ctrl.Request) (finalResult ctrl.Result, finalErr error) {
	r.Log.Info("Begin FenceAgentsRemediation Reconcile")
	defer r.Log.Info("Finish FenceAgentsRemediation Reconcile")
	// Reconcile requeue results
	emptyResult := ctrl.Result{}
	requeueImmediately := ctrl.Result{Requeue: true}

	// Get the FenceAgentsRemediation instance
	far := &v1alpha1.FenceAgentsRemediation{}
	if err := r.Get(ctx, req.NamespacedName, far); err != nil {
		if apiErrors.IsNotFound(err) {
			// FenceAgentsRemediation CR was not found, and it could have been deleted after reconcile request.
			// Return and don't requeue
			r.Log.Info("FenceAgentsRemediation CR was not found", "CR Name", req.Name, "CR Namespace", req.Namespace)
			return emptyResult, nil
		}
		r.Log.Error(err, "Failed to get FenceAgentsRemediation CR")
		return emptyResult, err
	}

	// At the end of each Reconcile we try to update CR's status
	defer func() {
		if updateErr := r.updateStatus(ctx, far); updateErr != nil {
			if apiErrors.IsConflict(updateErr) {
				r.Log.Info("Conflict has occurred on updating the CR status")
			}
			finalErr = utilErrors.NewAggregate([]error{updateErr, finalErr})
		}
	}()

	// Validate FAR CR name to match a nodeName from the cluster
	r.Log.Info("Check FAR CR's name")
	node, err := utils.GetNodeWithName(r.Client, v1alpha1.GetNodeName(far))
	if err != nil {
		r.Log.Error(err, "Unexpected error when validating CR's name with nodes' names", "CR's Name", req.Name)
		return emptyResult, err
	}

	// Handle deletion first - this is the standard reconcile pattern
	// Check if CR is being deleted (has DeletionTimestamp)
	if !far.ObjectMeta.DeletionTimestamp.IsZero() {
		r.Log.Info("CR deletion timestamp is set", "CR Name", req.Name)

		// Log remediation state if it didn't complete successfully
		if !meta.IsStatusConditionPresentAndEqual(far.Status.Conditions, commonConditions.SucceededType, metav1.ConditionTrue) {
			processingCondition := meta.FindStatusCondition(far.Status.Conditions, commonConditions.ProcessingType).Status
			fenceAgentActionSucceededCondition := meta.FindStatusCondition(far.Status.Conditions, utils.FenceAgentActionSucceededType).Status
			succeededCondition := meta.FindStatusCondition(far.Status.Conditions, commonConditions.SucceededType).Status
			r.Log.Info("FAR didn't finish remediate the node", "CR Name", req.Name, "processing condition", processingCondition,
				"fenceAgentActionSucceeded condition", fenceAgentActionSucceededCondition, "succeeded condition", succeededCondition)
		}

		// Always stop the executor on deletion - it's a no-op if already stopped
		// This ensures cleanup even if conditions are corrupted/missing
		r.Executor.Remove(far.GetUID())

		// handleFARDeletion is nil-safe: if node is missing (e.g., deleted by MDR or another remediator),
		// it skips taint removal and proceeds directly to finalizer removal
		return r.handleFARDeletion(ctx, far, node)
	}

	// Check NHC timeout annotation
	// When NHC times out a remediation, it annotates and then deletes the CR
	if isTimedOutByNHC(far) {
		r.Log.Info(utils.EventMessageRemediationStoppedByNHC)
		r.Executor.Remove(far.GetUID())
		utils.UpdateConditions(utils.RemediationInterruptedByNHC, far, r.Log)
		commonEvents.RemediationStoppedByNHC(r.Recorder, far)
		return emptyResult, nil
	}

	// Check if node exists
	// The FAR CR must be removable even when the node no longer exists (handled in deletion path above)
	// Here we only deal with non-deleting CRs that reference a missing node
	// If the node was deleted (e.g., by MDR or manually), the remediation is no longer relevant
	if node == nil {
		r.Log.Info("couldn't find node matching remediation, remediation skipped", "CR Name", req.Name, "Expected node name", v1alpha1.GetNodeName(far))
		utils.UpdateConditions(utils.RemediationFinishedNodeNotFound, far, r.Log)
		commonEvents.WarningEvent(r.Recorder, far, utils.EventReasonCrNodeNotFound, utils.EventMessageCrNodeNotFound)
		// Return without error and without requeue - the node is gone, no point in retrying
		return emptyResult, nil
	}

	// Add finalizer when the CR is created
	if !controllerutil.ContainsFinalizer(far, v1alpha1.FARFinalizer) {
		controllerutil.AddFinalizer(far, v1alpha1.FARFinalizer)
		if err := r.Client.Update(context.Background(), far); err != nil {
			return emptyResult, fmt.Errorf("failed to add finalizer to the CR - %w", err)
		}
		commonEvents.RemediationStarted(r.Recorder, far)

		r.Log.Info("Finalizer was added", "CR Name", req.Name)
		utils.UpdateConditions(utils.RemediationStarted, far, r.Log)
		commonEvents.NormalEvent(r.Recorder, far, utils.EventReasonAddFinalizer, utils.EventMessageAddFinalizer)
		return requeueImmediately, nil
	}

	// Add FAR (medik8s) remediation taint
	taintAdded, err := utils.AppendTaint(r.Client, node.Name, utils.CreateRemediationTaint())
	if err != nil {
		return emptyResult, err
	} else if taintAdded {
		r.Log.Info("FAR remediation taint was added", "Node Name", node.Name)
		commonEvents.NormalEvent(r.Recorder, node, utils.EventReasonAddRemediationTaint, utils.EventMessageAddRemediationTaint)
	}

	if meta.IsStatusConditionTrue(far.Status.Conditions, commonConditions.ProcessingType) &&
		!meta.IsStatusConditionTrue(far.Status.Conditions, utils.FenceAgentActionSucceededType) {
		// The remeditation has already been processed, thus we can begin with executing the FA for the node

		if r.Executor.Exists(far.GetUID()) {
			r.Log.Info("A Fence Agent is already running", "Fence Agent", far.Spec.Agent, "Node Name", node.Name, "FAR uid", far.GetUID())
			return emptyResult, nil
		}

		r.Log.Info("Build fence agent command line", "Fence Agent", far.Spec.Agent, "Node Name", node.Name)
		faParams, isRetryRequired, err := v1alpha1.BuildFenceAgentParams(ctx, r.Client, far)
		if err != nil {
			if !isRetryRequired {
				if err.Error() == v1alpha1.ErrorUnsupportedAction {
					commonEvents.WarningEvent(r.Recorder, far, utils.EventReasonCrUnsupportedAction, utils.EventMessageCrUnsupportedAction)
				}
				return emptyResult, nil
			}
			return emptyResult, err
		}

		cmd := append([]string{far.Spec.Agent}, mapToSliceConvert(faParams)...)
		r.Log.Info("Execute the fence agent", "Fence Agent", far.Spec.Agent, "Node Name", node.Name, "FAR uid", far.GetUID(), "Parameters", slices.Collect(maps.Keys(faParams)))
		r.Executor.AsyncExecute(ctx, far.GetUID(), cmd, far.Spec.RetryCount, far.Spec.RetryInterval.Duration, far.Spec.Timeout.Duration)
		commonEvents.NormalEvent(r.Recorder, far, utils.EventReasonFenceAgentExecuted, utils.EventMessageFenceAgentExecuted)
		return emptyResult, nil
	}

	if meta.IsStatusConditionTrue(far.Status.Conditions, utils.FenceAgentActionSucceededType) &&
		!meta.IsStatusConditionTrue(far.Status.Conditions, commonConditions.SucceededType) {
		// Fence agent action succeeded
		// - try to remove workloads
		// - clean up Executor routine

		switch far.Spec.RemediationStrategy {
		case v1alpha1.ResourceDeletionRemediationStrategy, "":
			// Basically RemediationStrategy should be set to ResourceDeletion strategy as the default strategy.
			// However, it will be empty when the CS was created when ResourceDeletion strategy was the only strategy.
			// In this case, the empty strategy should be treated as if ResourceDeletion strategy selected.
			r.Log.Info("Remediation strategy is ResourceDeletion which explicitly deletes resources - manually deleting workload", "Node Name", req.Name)
			commonEvents.NormalEvent(r.Recorder, node, utils.EventReasonDeleteResources, utils.EventMessageDeleteResources)
			if err := commonResources.DeletePods(ctx, r.Client, node.Name); err != nil {
				r.Log.Error(err, "Resource deletion has failed", "CR's Name", node.Name)
				return emptyResult, err
			}
		case v1alpha1.OutOfServiceTaintRemediationStrategy:
			r.Log.Info("Remediation strategy is OutOfServiceTaint which implicitly deletes resources - adding out-of-service taint", "Node Name", req.Name)
			taintAdded, err := utils.AppendTaint(r.Client, node.Name, utils.CreateOutOfServiceTaint())
			if err != nil {
				r.Log.Error(err, "Failed to add out-of-service taint", "CR's Name", node.Name)
				return emptyResult, err
			} else if taintAdded {
				r.Log.Info("out-of-service taint was added", "Node Name", node.Name)
				commonEvents.NormalEvent(r.Recorder, node, utils.EventReasonAddOutOfServiceTaint, utils.EventMessageAddOutOfServiceTaint)
			}
		default:
			// this should never happen since we enforce valid values with kubebuilder
			err := errors.New("unsupported remediation strategy")
			r.Log.Error(err, "Encountered unsupported remediation strategy. Please check template spec", "strategy", far.Spec.RemediationStrategy)
			return emptyResult, nil
		}
		utils.UpdateConditions(utils.RemediationFinishedSuccessfully, far, r.Log)

		r.Executor.Remove(far.GetUID())
		r.Log.Info("FenceAgentsRemediation CR has completed to remediate the node", "Node Name", node.Name)
		commonEvents.NormalEvent(r.Recorder, node, utils.EventReasonNodeRemediationCompleted, utils.EventMessageNodeRemediationCompleted)
		commonEvents.RemediationFinished(r.Recorder, far)
	}

	return emptyResult, nil
}

// handleFARDeletion handles the cleanup logic when a FenceAgentsRemediation CR is being deleted
func (r *FenceAgentsRemediationReconciler) handleFARDeletion(ctx context.Context, far *v1alpha1.FenceAgentsRemediation, node *corev1.Node) (ctrl.Result, error) {
	emptyResult := ctrl.Result{}

	// Only attempt taint removal if node still exists (it may have been deleted by MDR or another remediator)
	if node != nil {
		// remove out-of-service taint when using OutOfServiceTaint remediation
		if far.Spec.RemediationStrategy == v1alpha1.OutOfServiceTaintRemediationStrategy {
			r.Log.Info("Removing out-of-service taint", "Fence Agent", far.Spec.Agent, "Node Name", node.Name)
			taint := utils.CreateOutOfServiceTaint()
			if err := utils.RemoveTaint(r.Client, node.Name, taint); err != nil {
				if apiErrors.IsConflict(err) {
					r.Log.Error(err, "Failed to remove taint from node due to node update, retrying... ,", "node name", node.Name, "taint key", taint.Key, "taint effect", taint.Effect)
					return ctrl.Result{RequeueAfter: time.Second}, nil
				} else if !apiErrors.IsNotFound(err) {
					r.Log.Error(err, "Failed to remove taint from node,", "node name", node.Name, "taint key", taint.Key, "taint effect", taint.Effect)
					return emptyResult, err
				}
			}
			r.Log.Info("out-of-service taint was removed", "Node Name", node.Name)
			commonEvents.NormalEvent(r.Recorder, node, utils.EventReasonRemoveOutOfServiceTaint, utils.EventMessageRemoveOutOfServiceTaint)
		}

		// remove node's taints
		taint := utils.CreateRemediationTaint()
		if err := utils.RemoveTaint(r.Client, node.Name, taint); err != nil {
			if apiErrors.IsConflict(err) {
				r.Log.Info("Failed to remove taint from node due to node update, retrying... ,", "node name", node.Name, "taint key", taint.Key, "taint effect", taint.Effect)
				return ctrl.Result{RequeueAfter: time.Second}, nil

			} else if !apiErrors.IsNotFound(err) {
				r.Log.Error(err, "Failed to remove taint from node,", "node name", node.Name, "taint key", taint.Key, "taint effect", taint.Effect)
				return emptyResult, err
			}
		}

		r.Log.Info("FAR remediation taint was removed", "Node Name", node.Name)
		commonEvents.NormalEvent(r.Recorder, node, utils.EventReasonRemoveRemediationTaint, utils.EventMessageRemoveRemediationTaint)
	} else {
		r.Log.Info("Node already deleted, skipping taint removal", "CR Name", far.Name)
	}

	// remove finalizer
	controllerutil.RemoveFinalizer(far, v1alpha1.FARFinalizer)
	if err := r.Client.Update(ctx, far); err != nil {
		return emptyResult, fmt.Errorf("failed to remove finalizer from CR - %w", err)
	}
	r.Log.Info("Finalizer was removed", "CR Name", far.Name)
	commonEvents.NormalEvent(r.Recorder, far, utils.EventReasonRemoveFinalizer, utils.EventMessageRemoveFinalizer)
	return emptyResult, nil
}

// mapToSliceConvert converts param value map to slice
func mapToSliceConvert(fenceAgentParams map[v1alpha1.ParameterName]string) []string {
	fenceAgentParamsSlice := make([]string, 0, len(fenceAgentParams))
	for paramName, paramVal := range fenceAgentParams {
		fenceAgentParamsSlice = appendParamToSlice(fenceAgentParamsSlice, paramName, paramVal)
	}
	return fenceAgentParamsSlice
}

// isTimedOutByNHC checks if NHC set a timeout annotation on the CR
func isTimedOutByNHC(far *v1alpha1.FenceAgentsRemediation) bool {
	if far != nil && far.Annotations != nil {
		_, isTimeoutIssued := far.Annotations[commonAnnotations.NhcTimedOut]
		return isTimeoutIssued
	}
	return false
}

// updateStatus updates the CR status, and returns an error if it fails
func (r *FenceAgentsRemediationReconciler) updateStatus(ctx context.Context, far *v1alpha1.FenceAgentsRemediation) error {
	// When CR doesn't include a finalizer and the CR deletionTimestamp exists
	// then we can skip update, since it will be removed soon.
	if !controllerutil.ContainsFinalizer(far, v1alpha1.FARFinalizer) && !far.ObjectMeta.DeletionTimestamp.IsZero() {
		return nil
	}
	if err := r.Client.Status().Update(ctx, far); err != nil {
		if !apiErrors.IsConflict(err) {
			r.Log.Error(err, "failed to update far status in case on a non conflict")
		}
		return err
	}
	// Wait until the cache is updated in order to prevent reading a stale status in the next reconcile
	// and making wrong decisions based on it.
	pollingTimeout := 5 * time.Second
	pollErr := wait.PollUntilContextTimeout(ctx, 200*time.Millisecond, pollingTimeout, true, func(ctx context.Context) (bool, error) {
		tmpFar := &v1alpha1.FenceAgentsRemediation{}
		if err := r.Client.Get(ctx, client.ObjectKeyFromObject(far), tmpFar); err != nil {
			if apiErrors.IsNotFound(err) {
				// nothing we can do anymore
				return true, nil
			}
			return false, nil
		}
		return tmpFar.Status.LastUpdateTime != nil && (tmpFar.Status.LastUpdateTime.Equal(far.Status.LastUpdateTime) || tmpFar.Status.LastUpdateTime.After(far.Status.LastUpdateTime.Time)), nil
	})
	if pollErr != nil {
		return fmt.Errorf("failed to wait for updated cache to be updated in status update after %f seconds of timeout - %w", pollingTimeout.Seconds(), pollErr)
	}
	return nil
}

// appendParamToSlice appends parameters in a key-value manner, when value can be empty
func appendParamToSlice(fenceAgentParams []string, paramName v1alpha1.ParameterName, paramVal string) []string {
	stringParam := string(paramName)
	if paramVal != "" {
		fenceAgentParams = append(fenceAgentParams, fmt.Sprintf("%s=%s", stringParam, paramVal))
	} else {
		fenceAgentParams = append(fenceAgentParams, stringParam)
	}
	return fenceAgentParams
}
