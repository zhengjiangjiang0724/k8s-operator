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
	"fmt"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	appsv1 "k8s.io/api/apps/v1"
	autoscalingv2 "k8s.io/api/autoscaling/v2"
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	apiequality "k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/tools/record"
	ctrl "sigs.k8s.io/controller-runtime"
	ctrlbuilder "sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller"
	"sigs.k8s.io/controller-runtime/pkg/event"
	logf "sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/predicate"

	myappv1alpha1 "github.com/example/webapp-operator/api/v1alpha1"
	"github.com/example/webapp-operator/internal/pkg/builder"
	"github.com/example/webapp-operator/internal/pkg/condition"
	"github.com/example/webapp-operator/internal/pkg/finalizer"
	"github.com/example/webapp-operator/internal/pkg/k8sutil"
	appmetrics "github.com/example/webapp-operator/internal/pkg/metrics"
)

// WebAppReconciler reconciles a WebApp object.
//
// The reconcile loop is level-triggered and idempotent: every iteration
// re-computes the full desired state and applies it via Server-Side Apply.
// We never read-modify-write the spec of owned resources, which avoids
// conflicts with other controllers/users that may share ownership of fields.
type WebAppReconciler struct {
	client.Client
	Scheme *runtime.Scheme
	// Recorder emits Kubernetes Events so operators see lifecycle progress
	// (kubectl describe webapp <name>) without needing controller logs.
	Recorder record.EventRecorder
	// MaxConcurrentReconciles limits how many WebApps the controller can
	// reconcile in parallel. Tune from metrics: increase when the workqueue
	// depth (controller_runtime_workqueue_depth) is consistently > 0.
	// Setting 0 falls back to the default (3).
	MaxConcurrentReconciles int
}

// +kubebuilder:rbac:groups=myapp.example.com,resources=webapps,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=myapp.example.com,resources=webapps/status,verbs=get;update;patch
// +kubebuilder:rbac:groups=myapp.example.com,resources=webapps/finalizers,verbs=update
// +kubebuilder:rbac:groups=apps,resources=deployments,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups="",resources=services,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=networking.k8s.io,resources=ingresses,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=autoscaling,resources=horizontalpodautoscalers,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups="",resources=events,verbs=create;patch

// Metric label values for success/error outcomes — used across
// reconcile / sub-resource operation metrics.
const (
	resultSuccess                  = "success"
	resultError                    = "error"
	reasonProgressDeadlineExceeded = "ProgressDeadlineExceeded"
)

// Reconcile performs a full reconciliation for a WebApp resource.
//
// The flow is: Get CR → deletion check → finalizer → sub-resource SSA →
// status patch → metrics. Each step short-circuits on error and is safe
// to retry; controller-runtime will requeue.
func (r *WebAppReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	log := logf.FromContext(ctx)
	startTime := time.Now()

	// 1. Get the WebApp CR
	webapp := &myappv1alpha1.WebApp{}
	if err := r.Get(ctx, req.NamespacedName, webapp); err != nil {
		if apierrors.IsNotFound(err) {
			log.Info("WebApp resource not found, skipping reconcile")
			return ctrl.Result{}, nil
		}
		return ctrl.Result{}, fmt.Errorf("failed to get WebApp: %w", err)
	}

	// 2. Handle deletion with Finalizer
	if !webapp.DeletionTimestamp.IsZero() {
		return r.handleDeletion(ctx, webapp)
	}

	// 3. Ensure Finalizer is present. Proceed directly in the same reconcile
	// instead of returning the deprecated ctrl.Result{Requeue: true}:
	// EnsureFinalizer updates webapp in-place with the new ResourceVersion,
	// and our predicate intentionally ignores metadata-only updates.
	if added, err := finalizer.EnsureFinalizer(ctx, r.Client, webapp); err != nil {
		return ctrl.Result{}, fmt.Errorf("failed to ensure finalizer: %w", err)
	} else if added {
		log.Info("Added finalizer to WebApp")
	}

	// 4. Reconcile sub-resources
	if err := r.reconcileDeployment(ctx, webapp); err != nil {
		r.Recorder.Eventf(webapp, corev1.EventTypeWarning, "ReconcileDeploymentFailed",
			"Failed to reconcile Deployment: %v", err)
		r.recordMetrics(webapp, startTime, resultError)
		return ctrl.Result{}, r.setDegradedAndReturn(ctx, webapp, "ReconcileDeploymentFailed", err)
	}

	if err := r.reconcileService(ctx, webapp); err != nil {
		r.Recorder.Eventf(webapp, corev1.EventTypeWarning, "ReconcileServiceFailed",
			"Failed to reconcile Service: %v", err)
		r.recordMetrics(webapp, startTime, resultError)
		return ctrl.Result{}, r.setDegradedAndReturn(ctx, webapp, "ReconcileServiceFailed", err)
	}

	if err := r.reconcileIngress(ctx, webapp); err != nil {
		r.Recorder.Eventf(webapp, corev1.EventTypeWarning, "ReconcileIngressFailed",
			"Failed to reconcile Ingress: %v", err)
		r.recordMetrics(webapp, startTime, resultError)
		return ctrl.Result{}, r.setDegradedAndReturn(ctx, webapp, "ReconcileIngressFailed", err)
	}

	if err := r.reconcileHPA(ctx, webapp); err != nil {
		r.Recorder.Eventf(webapp, corev1.EventTypeWarning, "ReconcileHPAFailed",
			"Failed to reconcile HPA: %v", err)
		r.recordMetrics(webapp, startTime, resultError)
		return ctrl.Result{}, r.setDegradedAndReturn(ctx, webapp, "ReconcileHPAFailed", err)
	}

	// 5. Update status from Deployment state
	if err := r.updateStatusFromDeployment(ctx, webapp); err != nil {
		return ctrl.Result{}, fmt.Errorf("failed to update status: %w", err)
	}

	// 6. Record metrics
	r.recordMetrics(webapp, startTime, resultSuccess)

	// Rely on Owns() watches and controller-runtime's Informer periodic resync
	// rather than an unconditional periodic full-SSA requeue loop.
	log.Info("Reconcile completed successfully")
	return ctrl.Result{}, nil
}

// handleDeletion handles the finalizer cleanup when the WebApp is being deleted.
func (r *WebAppReconciler) handleDeletion(ctx context.Context, webapp *myappv1alpha1.WebApp) (ctrl.Result, error) {
	log := logf.FromContext(ctx)

	if !finalizer.HasFinalizer(webapp) {
		return ctrl.Result{}, nil
	}

	log.Info("Performing cleanup for WebApp deletion")

	// Update phase to Deleting
	_ = r.updateStatus(ctx, webapp, func(s *myappv1alpha1.WebAppStatus) {
		s.Phase = myappv1alpha1.PhaseDeleting
	})

	// Perform cleanup (owned resources are garbage collected via OwnerReference,
	// but we can do additional cleanup here for external resources if needed)
	r.Recorder.Event(webapp, corev1.EventTypeNormal, "CleanupComplete", "External resources cleaned up")

	// Remove finalizer to allow deletion
	if err := finalizer.RemoveFinalizer(ctx, r.Client, webapp); err != nil {
		return ctrl.Result{}, fmt.Errorf("failed to remove finalizer: %w", err)
	}

	// Drop per-WebApp metric series so deleted objects don't keep emitting
	// stale gauges to Prometheus / VictoriaMetrics scrapes.
	clearMetricsForWebApp(webapp.Name, webapp.Namespace)

	log.Info("Finalizer removed, WebApp will be deleted")
	return ctrl.Result{}, nil
}

const fieldManager = "webapp-operator"

// reconcileDeployment ensures the Deployment matches the desired state using Server-Side Apply.
func (r *WebAppReconciler) reconcileDeployment(ctx context.Context, webapp *myappv1alpha1.WebApp) error {
	desired, err := builder.BuildDeployment(webapp)
	if err != nil {
		return fmt.Errorf("failed to build Deployment: %w", err)
	}
	if err := k8sutil.SetOwnerReference(webapp, desired, r.Scheme); err != nil {
		return err
	}

	return r.ssaApply(ctx, webapp, desired, "Deployment")
}

// reconcileService ensures the Service matches the desired state using Server-Side Apply.
func (r *WebAppReconciler) reconcileService(ctx context.Context, webapp *myappv1alpha1.WebApp) error {
	desired := builder.BuildService(webapp)
	if err := k8sutil.SetOwnerReference(webapp, desired, r.Scheme); err != nil {
		return err
	}

	return r.ssaApply(ctx, webapp, desired, "Service")
}

// reconcileIngress ensures the Ingress matches the desired state.
func (r *WebAppReconciler) reconcileIngress(ctx context.Context, webapp *myappv1alpha1.WebApp) error {
	desired := builder.BuildIngress(webapp)

	existing := &networkingv1.Ingress{}
	key := client.ObjectKey{Name: webapp.Name, Namespace: webapp.Namespace}
	err := r.Get(ctx, key, existing)

	if desired == nil {
		// Ingress not enabled — delete if it exists
		if err == nil {
			r.Recorder.Eventf(webapp, corev1.EventTypeNormal, "DeletingIngress",
				"Deleting Ingress %s", existing.Name)
			start := time.Now()
			delErr := r.Delete(ctx, existing)
			appmetrics.SubresourceOperationDuration.WithLabelValues("Ingress", "delete").Observe(time.Since(start).Seconds())
			result := resultSuccess
			if delErr != nil {
				result = resultError
			}
			appmetrics.SubresourceOperations.WithLabelValues("Ingress", "delete", result).Inc()
			return delErr
		}
		if apierrors.IsNotFound(err) {
			return nil
		}
		return fmt.Errorf("failed to get Ingress: %w", err)
	}

	if err := k8sutil.SetOwnerReference(webapp, desired, r.Scheme); err != nil {
		return err
	}

	return r.ssaApply(ctx, webapp, desired, "Ingress")
}

// reconcileHPA ensures the HorizontalPodAutoscaler matches the desired state.
// When spec.autoscaling is nil, deletes any existing HPA — mirrors the Ingress
// enable/disable lifecycle. When set, the HPA takes over Deployment.replicas.
func (r *WebAppReconciler) reconcileHPA(ctx context.Context, webapp *myappv1alpha1.WebApp) error {
	desired := builder.BuildHPA(webapp)

	existing := &autoscalingv2.HorizontalPodAutoscaler{}
	key := client.ObjectKey{Name: webapp.Name, Namespace: webapp.Namespace}
	err := r.Get(ctx, key, existing)

	if desired == nil {
		if err == nil {
			r.Recorder.Eventf(webapp, corev1.EventTypeNormal, "DeletingHPA",
				"Deleting HPA %s", existing.Name)
			start := time.Now()
			delErr := r.Delete(ctx, existing)
			appmetrics.SubresourceOperationDuration.WithLabelValues("HPA", "delete").Observe(time.Since(start).Seconds())
			result := resultSuccess
			if delErr != nil {
				result = resultError
			}
			appmetrics.SubresourceOperations.WithLabelValues("HPA", "delete", result).Inc()
			return delErr
		}
		if apierrors.IsNotFound(err) {
			return nil
		}
		return fmt.Errorf("failed to get HPA: %w", err)
	}

	if err := k8sutil.SetOwnerReference(webapp, desired, r.Scheme); err != nil {
		return err
	}

	return r.ssaApply(ctx, webapp, desired, "HorizontalPodAutoscaler")
}

// ssaApply performs a Server-Side Apply using controller-runtime's
// dedicated Apply() method (the older Patch(client.Apply) form was
// deprecated in controller-runtime v0.23).
//
// SSA is preferred over Get-then-Update because it:
//   - is conflict-free for fields owned by this controller (the field
//     manager tracks ownership at the field level, not the object level);
//   - is naturally idempotent — no need to diff desired vs existing;
//   - avoids the lost-update race window between Get and Update.
//
// ForceOwnership lets us take ownership of fields that may have been set
// previously by another manager (e.g. a kubectl apply by a human operator).
//
// Implementation note: we convert our typed builder output to an
// Unstructured first, then wrap it via ApplyConfigurationFromUnstructured.
// The controller-runtime docs warn this loses the "explicit zero vs unset"
// distinction, but our builders always set every field we care about, so
// there is no ambiguity. Migrating to typed apply configurations (e.g.
// appsv1apply.Deployment(...)) would remove this caveat but is a much
// larger refactor.
func (r *WebAppReconciler) ssaApply(ctx context.Context, _ *myappv1alpha1.WebApp, obj client.Object, kind string) error {
	start := time.Now()

	unstrMap, err := runtime.DefaultUnstructuredConverter.ToUnstructured(obj)
	if err != nil {
		appmetrics.SubresourceOperations.WithLabelValues(kind, "apply", resultError).Inc()
		return fmt.Errorf("failed to convert %s to unstructured: %w", kind, err)
	}
	u := &unstructured.Unstructured{Object: unstrMap}
	ac := client.ApplyConfigurationFromUnstructured(u)

	err = r.Apply(ctx, ac,
		client.FieldOwner(fieldManager),
		client.ForceOwnership,
	)
	appmetrics.SubresourceOperationDuration.WithLabelValues(kind, "apply").Observe(time.Since(start).Seconds())
	if err != nil {
		appmetrics.SubresourceOperations.WithLabelValues(kind, "apply", resultError).Inc()
		return fmt.Errorf("failed to apply %s: %w", kind, err)
	}
	appmetrics.SubresourceOperations.WithLabelValues(kind, "apply", resultSuccess).Inc()
	return nil
}

// desiredReplicas returns the authoritative desired replica count for a WebApp.
// When autoscaling is enabled, HPA owns Deployment.Spec.Replicas so we read
// the HPA-managed target from the Deployment when present.
func desiredReplicas(webapp *myappv1alpha1.WebApp, deploy *appsv1.Deployment) int32 {
	if webapp.Spec.Autoscaling != nil && deploy != nil && deploy.Spec.Replicas != nil {
		return *deploy.Spec.Replicas
	}
	return webapp.GetReplicas()
}

func findDeploymentCondition(
	conditions []appsv1.DeploymentCondition,
	condType appsv1.DeploymentConditionType,
) *appsv1.DeploymentCondition {
	for i := range conditions {
		if conditions[i].Type == condType {
			return &conditions[i]
		}
	}
	return nil
}

func setAvailabilityCondition(conditions *[]metav1.Condition, available, desired int32, generation int64) {
	if desired > 0 && available < desired {
		condition.SetCondition(conditions, condition.TypeAvailable,
			metav1.ConditionFalse, "DeploymentUnavailable",
			fmt.Sprintf("Deployment has %d/%d available replicas", available, desired), generation)
		return
	}
	condition.SetCondition(conditions, condition.TypeAvailable,
		metav1.ConditionTrue, "DeploymentAvailable",
		fmt.Sprintf("Deployment has %d/%d available replicas", available, desired), generation)
}

// updateStatusFromDeployment reads the Deployment state and updates the WebApp status.
func (r *WebAppReconciler) updateStatusFromDeployment(ctx context.Context, webapp *myappv1alpha1.WebApp) error {
	deploy := &appsv1.Deployment{}
	key := client.ObjectKey{Name: webapp.Name, Namespace: webapp.Namespace}
	if err := r.Get(ctx, key, deploy); err != nil {
		if apierrors.IsNotFound(err) {
			return r.updateStatus(ctx, webapp, func(s *myappv1alpha1.WebAppStatus) {
				s.Phase = myappv1alpha1.PhaseCreating
				s.ReadyReplicas = 0
				s.DesiredReplicas = webapp.GetReplicas()
				condition.SetCondition(&s.Conditions, condition.TypeAvailable,
					metav1.ConditionFalse, "DeploymentNotFound",
					"Deployment has not been created yet", webapp.Generation)
				condition.SetCondition(&s.Conditions, condition.TypeProgressing,
					metav1.ConditionTrue, "DeploymentCreating",
					"Waiting for Deployment to be created", webapp.Generation)
			})
		}
		return fmt.Errorf("failed to get Deployment for status: %w", err)
	}

	desired := desiredReplicas(webapp, deploy)
	progressingCond := findDeploymentCondition(deploy.Status.Conditions, appsv1.DeploymentProgressing)
	progressDeadlineExceeded := progressingCond != nil &&
		progressingCond.Status == corev1.ConditionFalse &&
		progressingCond.Reason == reasonProgressDeadlineExceeded

	rolledOut := deploy.Status.ObservedGeneration >= deploy.Generation &&
		deploy.Status.UpdatedReplicas == desired &&
		deploy.Status.AvailableReplicas == desired &&
		deploy.Status.ReadyReplicas == desired

	return r.updateStatus(ctx, webapp, func(s *myappv1alpha1.WebAppStatus) {
		s.ReadyReplicas = deploy.Status.ReadyReplicas
		s.DesiredReplicas = desired
		s.ServiceName = webapp.Name
		s.ObservedGeneration = webapp.Generation

		if webapp.Spec.EnableIngress && webapp.Spec.IngressHost != "" {
			s.IngressURL = "http://" + webapp.Spec.IngressHost
		} else {
			s.IngressURL = ""
		}

		if progressDeadlineExceeded {
			msg := progressingCond.Message
			if msg == "" {
				msg = "Deployment exceeded its progress deadline"
			}
			s.Phase = myappv1alpha1.PhaseFailed
			condition.SetCondition(&s.Conditions, condition.TypeDegraded,
				metav1.ConditionTrue, reasonProgressDeadlineExceeded, msg, webapp.Generation)
			condition.SetCondition(&s.Conditions, condition.TypeProgressing,
				metav1.ConditionFalse, reasonProgressDeadlineExceeded, msg, webapp.Generation)
			setAvailabilityCondition(&s.Conditions, deploy.Status.AvailableReplicas, desired, webapp.Generation)
			return
		}

		if rolledOut {
			s.Phase = myappv1alpha1.PhaseRunning
			availReason := "DeploymentReady"
			availMsg := "Deployment has minimum availability"
			if desired == 0 {
				availReason = "ScaledToZero"
				availMsg = "Deployment is scaled to 0 replicas"
			}
			condition.SetCondition(&s.Conditions, condition.TypeAvailable,
				metav1.ConditionTrue, availReason, availMsg, webapp.Generation)
			condition.SetCondition(&s.Conditions, condition.TypeProgressing,
				metav1.ConditionFalse, "DeploymentComplete",
				"Deployment completed", webapp.Generation)
			condition.SetCondition(&s.Conditions, condition.TypeDegraded,
				metav1.ConditionFalse, "NotDegraded",
				"WebApp is running normally", webapp.Generation)
			return
		}

		setAvailabilityCondition(&s.Conditions, deploy.Status.AvailableReplicas, desired, webapp.Generation)
		condition.SetCondition(&s.Conditions, condition.TypeDegraded,
			metav1.ConditionFalse, "NotDegraded",
			"WebApp is progressing normally", webapp.Generation)

		isUpdating := (deploy.Status.UpdatedReplicas > 0 && deploy.Status.UpdatedReplicas < desired) ||
			deploy.Generation > 1 ||
			s.Phase == myappv1alpha1.PhaseRunning ||
			s.Phase == myappv1alpha1.PhaseUpdating

		if isUpdating {
			s.Phase = myappv1alpha1.PhaseUpdating
			condition.SetCondition(&s.Conditions, condition.TypeProgressing,
				metav1.ConditionTrue, "DeploymentUpdating",
				fmt.Sprintf("Deployment updating: %d/%d replicas ready",
					deploy.Status.ReadyReplicas, desired), webapp.Generation)
		} else {
			s.Phase = myappv1alpha1.PhaseCreating
			condition.SetCondition(&s.Conditions, condition.TypeProgressing,
				metav1.ConditionTrue, "DeploymentProgressing",
				fmt.Sprintf("Deployment progressing: %d/%d replicas ready",
					deploy.Status.ReadyReplicas, desired), webapp.Generation)
		}
	})
}

// updateStatus patches the WebApp status using MergePatch, skipping the API
// call when the status did not change.
//
// We use Patch rather than Update because the status subresource and the
// spec can be modified concurrently (the user mutates spec, we mutate
// status). MergeFrom captures the resourceVersion baseline, so the patch
// is rejected with a Conflict if the object has changed underneath us —
// at which point controller-runtime requeues and we read fresh state.
func (r *WebAppReconciler) updateStatus(
	ctx context.Context,
	webapp *myappv1alpha1.WebApp,
	patchFn func(*myappv1alpha1.WebAppStatus),
) error {
	before := webapp.DeepCopy()
	patchFn(&webapp.Status)
	if apiequality.Semantic.DeepEqual(&before.Status, &webapp.Status) {
		return nil
	}

	return r.Status().Patch(ctx, webapp, client.MergeFrom(before))
}

// setDegradedAndReturn sets the Degraded condition and returns the original error.
func (r *WebAppReconciler) setDegradedAndReturn(ctx context.Context, webapp *myappv1alpha1.WebApp, reason string, originalErr error) error {
	log := logf.FromContext(ctx)
	if statusErr := r.updateStatus(ctx, webapp, func(s *myappv1alpha1.WebAppStatus) {
		s.Phase = myappv1alpha1.PhaseFailed
		condition.SetCondition(&s.Conditions, condition.TypeDegraded,
			metav1.ConditionTrue, reason, originalErr.Error(), webapp.Generation)
	}); statusErr != nil {
		log.Error(statusErr, "Failed to update degraded status")
	}
	return originalErr
}

// recordMetrics records Prometheus metrics for the reconcile loop.
//
// Called at the end of every reconcile (both happy and error paths) to
// keep counter/gauge values in sync with reality. Per-WebApp gauges use
// {name, namespace} as their identity so labels do not pile up over time.
func (r *WebAppReconciler) recordMetrics(webapp *myappv1alpha1.WebApp, startTime time.Time, result string) {
	duration := time.Since(startTime).Seconds()
	appmetrics.ReconcileDuration.WithLabelValues(webapp.Name, webapp.Namespace, result).Observe(duration)
	appmetrics.ReconcileTotal.WithLabelValues(webapp.Name, webapp.Namespace, result).Inc()

	if result == resultError {
		// Kept for backward compatibility with existing dashboards/alerts.
		appmetrics.ReconcileErrors.WithLabelValues(webapp.Name, webapp.Namespace).Inc()
	}

	// Per-WebApp info gauge — labels carry the descriptive state.
	// We delete and re-set rather than overwriting to handle the case where
	// the image or phase label values change (which would otherwise create
	// orphan series with stale label values).
	appmetrics.WebAppInfo.DeletePartialMatch(prometheus.Labels{
		"name": webapp.Name, "namespace": webapp.Namespace,
	})
	appmetrics.WebAppInfo.WithLabelValues(
		webapp.Name, webapp.Namespace,
		string(webapp.Status.Phase), webapp.Spec.Image,
	).Set(1)
	desired := webapp.Status.DesiredReplicas
	if desired == 0 && webapp.Status.ObservedGeneration == 0 {
		desired = webapp.GetReplicas()
	}
	appmetrics.WebAppReplicasDesired.WithLabelValues(webapp.Name, webapp.Namespace).Set(float64(desired))
	appmetrics.WebAppReplicasReady.WithLabelValues(webapp.Name, webapp.Namespace).Set(float64(webapp.Status.ReadyReplicas))

	// Per-phase indicator: 1 for the current phase, 0 for the rest. This
	// keeps `sum by (phase) (webapp_phase)` accurate without leaking series.
	current := string(webapp.Status.Phase)
	for _, p := range appmetrics.AllPhases {
		v := 0.0
		if p == current {
			v = 1.0
		}
		appmetrics.WebAppPhase.WithLabelValues(webapp.Name, webapp.Namespace, p).Set(v)
	}
}

// clearMetricsForWebApp removes all per-WebApp metric series so a deleted
// resource does not leave behind stale gauges that scrape forever.
func clearMetricsForWebApp(name, namespace string) {
	labels := prometheus.Labels{"name": name, "namespace": namespace}
	appmetrics.WebAppInfo.DeletePartialMatch(labels)
	appmetrics.WebAppReplicasDesired.DeletePartialMatch(labels)
	appmetrics.WebAppReplicasReady.DeletePartialMatch(labels)
	appmetrics.WebAppPhase.DeletePartialMatch(labels)
}

// webappPredicate filters WebApp watch events so pure status or finalizer-only
// updates (which bump resourceVersion without changing spec, annotations, or
// DeletionTimestamp) do not re-trigger the reconcile loop.
func webappPredicate() predicate.Predicate {
	return predicate.Or(
		predicate.GenerationChangedPredicate{},
		predicate.AnnotationChangedPredicate{},
		predicate.Funcs{
			UpdateFunc: func(e event.UpdateEvent) bool {
				if e.ObjectOld == nil || e.ObjectNew == nil {
					return false
				}
				return e.ObjectOld.GetDeletionTimestamp().IsZero() && !e.ObjectNew.GetDeletionTimestamp().IsZero()
			},
		},
	)
}

// SetupWithManager wires the controller into the manager.
//
// Owns() registers watches on sub-resources so any drift (manual edits,
// pod restarts, etc.) triggers a reconcile via the OwnerReference. This
// makes the controller level-triggered with respect to owned resources.
//
// MaxConcurrentReconciles allows the controller to process multiple WebApps
// in parallel. Reconciles for the same object are still serialized by
// controller-runtime's work queue, so increasing this is always safe.
func (r *WebAppReconciler) SetupWithManager(mgr ctrl.Manager) error {
	concurrency := r.MaxConcurrentReconciles
	if concurrency <= 0 {
		concurrency = 3
	}
	return ctrl.NewControllerManagedBy(mgr).
		For(&myappv1alpha1.WebApp{}, ctrlbuilder.WithPredicates(webappPredicate())).
		Owns(&appsv1.Deployment{}).
		Owns(&corev1.Service{}).
		Owns(&networkingv1.Ingress{}).
		Owns(&autoscalingv2.HorizontalPodAutoscaler{}).
		WithOptions(controller.Options{
			MaxConcurrentReconciles: concurrency,
		}).
		Named("webapp").
		Complete(r)
}
