package controller

import (
	"context"
	"fmt"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/client-go/tools/record"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	logf "sigs.k8s.io/controller-runtime/pkg/log"

	tunnelsv1alpha1 "github.com/context-labs/cloudflared-operator/api/v1alpha1"
	"github.com/context-labs/cloudflared-operator/internal/cloudflare"
)

const tunnelFinalizer = "tunnels.cloudflare.com/finalizer"

// CloudflareTunnelReconciler reconciles a CloudflareTunnel object.
type CloudflareTunnelReconciler struct {
	client.Client
	Scheme     *runtime.Scheme
	Recorder   record.EventRecorder
	Cloudflare cloudflare.API
	Clients    *ClientResolver
}

// +kubebuilder:rbac:groups=tunnels.cloudflare.com,resources=cloudflaretunnels,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=tunnels.cloudflare.com,resources=cloudflaretunnels/status,verbs=get;update;patch
// +kubebuilder:rbac:groups=tunnels.cloudflare.com,resources=cloudflaretunnels/finalizers,verbs=update
// +kubebuilder:rbac:groups="",resources=secrets,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=apps,resources=deployments,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups="",resources=events,verbs=create;patch

func (r *CloudflareTunnelReconciler) tunnelName(t *tunnelsv1alpha1.CloudflareTunnel) string {
	if t.Spec.TunnelName != "" {
		return t.Spec.TunnelName
	}
	return t.Name
}

func (r *CloudflareTunnelReconciler) tokenSecretName(t *tunnelsv1alpha1.CloudflareTunnel) string {
	return t.Name + "-token"
}

func (r *CloudflareTunnelReconciler) replicas(t *tunnelsv1alpha1.CloudflareTunnel) int32 {
	if t.Spec.Replicas != nil {
		return *t.Spec.Replicas
	}
	return 2
}

func (r *CloudflareTunnelReconciler) image(t *tunnelsv1alpha1.CloudflareTunnel) string {
	if t.Spec.Image != "" {
		return t.Spec.Image
	}
	return "cloudflare/cloudflared:latest"
}

func (r *CloudflareTunnelReconciler) setCondition(t *tunnelsv1alpha1.CloudflareTunnel, condType, status, reason, msg string) {
	apimeta.SetStatusCondition(&t.Status.Conditions, metav1.Condition{
		Type:               condType,
		Status:             metav1.ConditionStatus(status),
		Reason:             reason,
		Message:            msg,
		ObservedGeneration: t.Generation,
	})
}

func (r *CloudflareTunnelReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	log := logf.FromContext(ctx)

	tunnel := &tunnelsv1alpha1.CloudflareTunnel{}
	if err := r.Get(ctx, req.NamespacedName, tunnel); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}

	// Resolve the Cloudflare client: per-CR credentialsSecretRef override or
	// the operator-wide default.
	cf, err := r.Clients.ClientFor(ctx, tunnel.Namespace, tunnel.Spec.CredentialsSecretRef)
	if err != nil {
		r.Recorder.Event(tunnel, corev1.EventTypeWarning, "CredentialsError", err.Error())
		return ctrl.Result{RequeueAfter: 30 * time.Second}, err
	}

	// Handle deletion.
	if !tunnel.DeletionTimestamp.IsZero() {
		return r.reconcileDelete(ctx, tunnel, cf)
	}

	if !controllerutil.ContainsFinalizer(tunnel, tunnelFinalizer) {
		controllerutil.AddFinalizer(tunnel, tunnelFinalizer)
		if err := r.Update(ctx, tunnel); err != nil {
			return ctrl.Result{}, err
		}
	}

	// Ensure the Cloudflare-side tunnel exists.
	name := r.tunnelName(tunnel)
	cfTunnel, err := cf.EnsureTunnel(ctx, name)
	if err != nil {
		r.setCondition(tunnel, "Ready", "False", "CloudflareError", err.Error())
		_ = r.Status().Update(ctx, tunnel)
		r.Recorder.Event(tunnel, corev1.EventTypeWarning, "EnsureTunnelFailed", err.Error())
		return ctrl.Result{RequeueAfter: 30 * time.Second}, fmt.Errorf("ensuring tunnel: %w", err)
	}

	tunnel.Status.TunnelID = cfTunnel.ID
	tunnel.Status.TunnelName = cfTunnel.Name
	tunnel.Status.Connections = cfTunnel.Connections
	tunnel.Status.TokenSecretName = r.tokenSecretName(tunnel)

	// Fetch the run token and store it in a Secret.
	token, err := cf.GetTunnelToken(ctx, cfTunnel.ID)
	if err != nil {
		r.setCondition(tunnel, "Ready", "False", "CloudflareError", err.Error())
		_ = r.Status().Update(ctx, tunnel)
		r.Recorder.Event(tunnel, corev1.EventTypeWarning, "TokenFetchFailed", err.Error())
		return ctrl.Result{RequeueAfter: 30 * time.Second}, fmt.Errorf("getting tunnel token: %w", err)
	}

	if err := r.ensureTokenSecret(ctx, tunnel, token); err != nil {
		return ctrl.Result{}, fmt.Errorf("ensuring token secret: %w", err)
	}
	r.setCondition(tunnel, "TokenStored", "True", "SecretReady", "tunnel token stored in secret")

	// Ensure the cloudflared Deployment.
	if err := r.ensureDeployment(ctx, tunnel); err != nil {
		return ctrl.Result{}, fmt.Errorf("ensuring deployment: %w", err)
	}
	r.setCondition(tunnel, "Ready", "True", "Reconciled", "tunnel provisioned")

	if err := r.Status().Update(ctx, tunnel); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}
	log.Info("reconciled tunnel", "tunnelID", cfTunnel.ID, "connections", cfTunnel.Connections)
	return ctrl.Result{RequeueAfter: 5 * time.Minute}, nil
}

func (r *CloudflareTunnelReconciler) reconcileDelete(ctx context.Context, tunnel *tunnelsv1alpha1.CloudflareTunnel, cf cloudflare.API) (ctrl.Result, error) {
	log := logf.FromContext(ctx)

	if controllerutil.ContainsFinalizer(tunnel, tunnelFinalizer) {
		// Refuse deletion while Ingresses still reference this tunnel.
		inUse, err := r.ingressesInUse(ctx, tunnel)
		if err != nil {
			return ctrl.Result{}, err
		}
		if len(inUse) > 0 {
			msg := fmt.Sprintf("tunnel still referenced by Ingresses: %v; delete them first", inUse)
			r.Recorder.Event(tunnel, corev1.EventTypeWarning, "TunnelInUse", msg)
			log.Info("refusing to delete tunnel in use", "ingresses", inUse)
			return ctrl.Result{RequeueAfter: 30 * time.Second}, nil
		}

		deleteOnRemove := tunnel.Spec.DeleteTunnelOnRemove == nil || *tunnel.Spec.DeleteTunnelOnRemove
		if deleteOnRemove && tunnel.Status.TunnelID != "" {
			if err := cf.DeleteTunnel(ctx, tunnel.Status.TunnelID); err != nil {
				r.Recorder.Event(tunnel, corev1.EventTypeWarning, "DeleteTunnelFailed", err.Error())
				return ctrl.Result{RequeueAfter: 30 * time.Second}, fmt.Errorf("deleting cloudflare tunnel: %w", err)
			}
			log.Info("deleted cloudflare tunnel", "tunnelID", tunnel.Status.TunnelID)
		}
		// Secret and Deployment are removed by owner-reference garbage collection.
		controllerutil.RemoveFinalizer(tunnel, tunnelFinalizer)
		if err := r.Update(ctx, tunnel); err != nil {
			return ctrl.Result{}, err
		}
	}
	return ctrl.Result{}, nil
}

// ingressesInUse lists namespaced names of Ingresses referencing this tunnel.
func (r *CloudflareTunnelReconciler) ingressesInUse(ctx context.Context, tunnel *tunnelsv1alpha1.CloudflareTunnel) ([]string, error) {
	ingList := &networkingv1.IngressList{}
	if err := r.List(ctx, ingList, client.InNamespace(tunnel.Namespace)); err != nil {
		return nil, err
	}
	var inUse []string
	for _, ing := range ingList.Items {
		if !ing.DeletionTimestamp.IsZero() {
			continue
		}
		if isCloudflareIngress(&ing) && ing.Annotations[AnnTunnel] == tunnel.Name {
			inUse = append(inUse, ing.Namespace+"/"+ing.Name)
		}
	}
	return inUse, nil
}

func (r *CloudflareTunnelReconciler) ensureTokenSecret(ctx context.Context, tunnel *tunnelsv1alpha1.CloudflareTunnel, token string) error {
	secret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name:      r.tokenSecretName(tunnel),
			Namespace: tunnel.Namespace,
		},
	}
	_, err := controllerutil.CreateOrUpdate(ctx, r.Client, secret, func() error {
		secret.Type = corev1.SecretTypeOpaque
		secret.Data = map[string][]byte{"token": []byte(token)}
		return controllerutil.SetControllerReference(tunnel, secret, r.Scheme)
	})
	return err
}

func (r *CloudflareTunnelReconciler) ensureDeployment(ctx context.Context, tunnel *tunnelsv1alpha1.CloudflareTunnel) error {
	replicas := r.replicas(tunnel)
	labels := map[string]string{
		"app.kubernetes.io/name":        "cloudflared",
		"app.kubernetes.io/instance":    tunnel.Name,
		"app.kubernetes.io/managed-by":  "cloudflared-operator",
		"tunnels.cloudflare.com/tunnel": tunnel.Name,
	}

	dep := &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{
			Name:      tunnel.Name,
			Namespace: tunnel.Namespace,
		},
	}
	_, err := controllerutil.CreateOrUpdate(ctx, r.Client, dep, func() error {
		dep.Labels = labels
		dep.Spec.Selector = &metav1.LabelSelector{MatchLabels: labels}
		dep.Spec.Replicas = &replicas
		dep.Spec.Template.ObjectMeta.Labels = labels
		dep.Spec.Template.Spec = corev1.PodSpec{
			NodeSelector: tunnel.Spec.NodeSelector,
			Tolerations:  tunnel.Spec.Tolerations,
			Affinity:     tunnel.Spec.Affinity,
			Containers: []corev1.Container{{
				Name:  "cloudflared",
				Image: r.image(tunnel),
				Args:  []string{"tunnel", "--no-autoupdate", "--metrics", "0.0.0.0:2000", "run", "--token", "$(TUNNEL_TOKEN)"},
				Env: []corev1.EnvVar{{
					Name: "TUNNEL_TOKEN",
					ValueFrom: &corev1.EnvVarSource{
						SecretKeyRef: &corev1.SecretKeySelector{
							LocalObjectReference: corev1.LocalObjectReference{Name: r.tokenSecretName(tunnel)},
							Key:                  "token",
						},
					},
				}},
				ReadinessProbe: &corev1.Probe{
					ProbeHandler: corev1.ProbeHandler{
						HTTPGet: &corev1.HTTPGetAction{
							Path: "/ready",
							Port: intstr.FromInt32(2000),
						},
					},
					PeriodSeconds:    10,
					FailureThreshold: 6,
				},
				LivenessProbe: &corev1.Probe{
					ProbeHandler: corev1.ProbeHandler{
						HTTPGet: &corev1.HTTPGetAction{
							Path: "/ready",
							Port: intstr.FromInt32(2000),
						},
					},
					PeriodSeconds:    30,
					FailureThreshold: 3,
				},
			}},
		}
		return controllerutil.SetControllerReference(tunnel, dep, r.Scheme)
	})
	return err
}

// SetupWithManager sets up the controller with the Manager.
func (r *CloudflareTunnelReconciler) SetupWithManager(mgr ctrl.Manager) error {
	if r.Recorder == nil {
		r.Recorder = mgr.GetEventRecorderFor("cloudflaretunnel-controller")
	}
	return ctrl.NewControllerManagedBy(mgr).
		For(&tunnelsv1alpha1.CloudflareTunnel{}).
		Owns(&appsv1.Deployment{}).
		Owns(&corev1.Secret{}).
		Named("cloudflaretunnel").
		Complete(r)
}
