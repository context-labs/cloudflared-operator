package controller

import (
	"context"
	"fmt"
	"strconv"
	"time"

	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/record"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	logf "sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	tunnelsv1alpha1 "github.com/context-labs/cloudflared-operator/api/v1alpha1"
	"github.com/context-labs/cloudflared-operator/internal/cloudflare"
)

// Ingress annotations understood by the operator.
const (
	// AnnTunnel (required) names the CloudflareTunnel CR to route through.
	AnnTunnel = "tunnels.cloudflare.com/tunnel"
	// AnnVPCService (optional) creates a Workers VPC service with this name.
	AnnVPCService = "tunnels.cloudflare.com/vpc-service"
	// AnnVPCPort (optional) overrides the VPC service port (default: backend port).
	AnnVPCPort = "tunnels.cloudflare.com/vpc-port"
	// AnnPublic (optional) exposes the hostname publicly when "true".
	AnnPublic = "tunnels.cloudflare.com/public"
	// AnnHostname (optional) overrides the hostname used for the route.
	AnnHostname = "tunnels.cloudflare.com/hostname"

	// Status annotations written back by the controller.
	annHostnameRouteID = "tunnels.cloudflare.com/hostname-route-id"
	annVPCServiceID    = "tunnels.cloudflare.com/vpc-service-id"
	annDNSZoneID       = "tunnels.cloudflare.com/dns-zone-id"
	annDNSRecordID     = "tunnels.cloudflare.com/dns-record-id"

	ingressFinalizer = "tunnels.cloudflare.com/ingress-finalizer"

	// IngressClassName is the ingress class handled by this operator.
	IngressClassName = "cloudflare"
)

// IngressReconciler reconciles Ingresses annotated for Cloudflare tunnels.
type IngressReconciler struct {
	client.Client
	Scheme     *runtime.Scheme
	Recorder   record.EventRecorder
	Cloudflare cloudflare.API
	Clients    *ClientResolver
}

// +kubebuilder:rbac:groups=networking.k8s.io,resources=ingresses,verbs=get;list;watch;update;patch
// +kubebuilder:rbac:groups=tunnels.cloudflare.com,resources=cloudflaretunnels,verbs=get;list;watch

func (r *IngressReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	log := logf.FromContext(ctx)

	ing := &networkingv1.Ingress{}
	if err := r.Get(ctx, req.NamespacedName, ing); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}

	if !isCloudflareIngress(ing) {
		return ctrl.Result{}, nil
	}

	tunnelRef := ing.Annotations[AnnTunnel]
	if tunnelRef == "" {
		r.Recorder.Event(ing, corev1.EventTypeWarning, "MissingTunnelAnnotation",
			fmt.Sprintf("ingress class %q handled by cloudflared-operator but annotation %q is missing; no default tunnel exists", IngressClassName, AnnTunnel))
		log.Info("skipping ingress: missing tunnel annotation", "annotation", AnnTunnel)
		return ctrl.Result{}, nil
	}

	// Resolve the CloudflareTunnel CR (cluster-wide by name).
	tunnel := &tunnelsv1alpha1.CloudflareTunnel{}
	if err := r.Get(ctx, types.NamespacedName{Name: tunnelRef, Namespace: ing.Namespace}, tunnel); err != nil {
		r.Recorder.Eventf(ing, corev1.EventTypeWarning, "TunnelNotFound",
			"CloudflareTunnel %q not found", tunnelRef)
		return ctrl.Result{RequeueAfter: 30 * time.Second}, nil
	}
	if tunnel.Status.TunnelID == "" {
		r.Recorder.Eventf(ing, corev1.EventTypeWarning, "TunnelNotReady",
			"CloudflareTunnel %q has no tunnel ID yet", tunnelRef)
		return ctrl.Result{RequeueAfter: 15 * time.Second}, nil
	}
	tunnelID := tunnel.Status.TunnelID

	cf, err := r.Clients.ClientFor(ctx, tunnel.Namespace, tunnel.Spec.CredentialsSecretRef)
	if err != nil {
		r.Recorder.Event(ing, corev1.EventTypeWarning, "CredentialsError", err.Error())
		return ctrl.Result{RequeueAfter: 30 * time.Second}, err
	}

	// Deletion path: remove CF-side resources, then the finalizer.
	if !ing.DeletionTimestamp.IsZero() {
		return r.reconcileDelete(ctx, ing)
	}
	if !controllerutil.ContainsFinalizer(ing, ingressFinalizer) {
		controllerutil.AddFinalizer(ing, ingressFinalizer)
		if err := r.Update(ctx, ing); err != nil {
			return ctrl.Result{}, err
		}
	}

	hostname := resolveHostname(ing)
	backendSvc, backendPort, err := resolveBackend(ing, hostname)
	if err != nil {
		r.Recorder.Event(ing, corev1.EventTypeWarning, "InvalidIngress", err.Error())
		return ctrl.Result{}, nil
	}

	// 1. Private hostname route (always).
	routeID, err := cf.EnsureHostnameRoute(ctx, hostname, tunnelID)
	if err != nil {
		r.Recorder.Event(ing, corev1.EventTypeWarning, "HostnameRouteFailed", err.Error())
		return ctrl.Result{RequeueAfter: 30 * time.Second}, fmt.Errorf("ensuring hostname route: %w", err)
	}

	annotations := map[string]string{annHostnameRouteID: routeID}

	// 2. Optional Workers VPC service.
	if svcName, ok := ing.Annotations[AnnVPCService]; ok {
		if svcName == "" || svcName == "true" || svcName == "false" {
			r.Recorder.Event(ing, corev1.EventTypeWarning, "InvalidVPCServiceName",
				fmt.Sprintf("annotation %q must be an actual service name, got %q", AnnVPCService, svcName))
			return ctrl.Result{}, nil
		}
		port := int64(backendPort)
		if p, ok := ing.Annotations[AnnVPCPort]; ok {
			v, err := strconv.ParseInt(p, 10, 64)
			if err != nil || v <= 0 || v > 65535 {
				r.Recorder.Event(ing, corev1.EventTypeWarning, "InvalidVPCPort",
					fmt.Sprintf("annotation %q value %q is not a valid port", AnnVPCPort, p))
				return ctrl.Result{}, nil
			}
			port = v
		}
		svcID, err := cf.EnsureVPCService(ctx, svcName, hostname, tunnelID, port)
		if err != nil {
			r.Recorder.Event(ing, corev1.EventTypeWarning, "VPCServiceFailed", err.Error())
			return ctrl.Result{RequeueAfter: 30 * time.Second}, fmt.Errorf("ensuring vpc service: %w", err)
		}
		annotations[annVPCServiceID] = svcID
	} else if oldID := ing.Annotations[annVPCServiceID]; oldID != "" {
		// VPC service annotation removed: clean up.
		if err := cf.DeleteVPCService(ctx, oldID); err != nil {
			return ctrl.Result{RequeueAfter: 30 * time.Second}, err
		}
	}

	// 3. Optional public exposure.
	public := ing.Annotations[AnnPublic] == "true"
	if public {
		zoneID, recordID, err := cf.EnsurePublicCNAME(ctx, hostname, tunnelID)
		if err != nil {
			r.Recorder.Event(ing, corev1.EventTypeWarning, "PublicDNSFailed", err.Error())
			return ctrl.Result{RequeueAfter: 30 * time.Second}, fmt.Errorf("ensuring public DNS: %w", err)
		}
		service := fmt.Sprintf("http://%s.%s.svc:%d", backendSvc, ing.Namespace, backendPort)
		if err := cf.EnsureIngressRule(ctx, tunnelID, hostname, service); err != nil {
			r.Recorder.Event(ing, corev1.EventTypeWarning, "IngressRuleFailed", err.Error())
			return ctrl.Result{RequeueAfter: 30 * time.Second}, fmt.Errorf("ensuring ingress rule: %w", err)
		}
		annotations[annDNSZoneID] = zoneID
		annotations[annDNSRecordID] = recordID
	} else if zoneID, recordID := ing.Annotations[annDNSZoneID], ing.Annotations[annDNSRecordID]; recordID != "" {
		// Public annotation removed: clean up DNS + ingress rule.
		if err := cf.DeleteDNSRecord(ctx, zoneID, recordID); err != nil {
			return ctrl.Result{RequeueAfter: 30 * time.Second}, err
		}
		if err := cf.RemoveIngressRule(ctx, tunnelID, hostname); err != nil {
			return ctrl.Result{RequeueAfter: 30 * time.Second}, err
		}
	}

	if err := r.patchStatusAnnotations(ctx, ing, annotations); err != nil {
		return ctrl.Result{}, err
	}
	log.Info("reconciled ingress", "hostname", hostname, "tunnelID", tunnelID)
	return ctrl.Result{}, nil
}

func (r *IngressReconciler) reconcileDelete(ctx context.Context, ing *networkingv1.Ingress) (ctrl.Result, error) {
	log := logf.FromContext(ctx)
	if !controllerutil.ContainsFinalizer(ing, ingressFinalizer) {
		return ctrl.Result{}, nil
	}

	// Use the referenced tunnel's client (credentials may be overridden).
	cf := r.Clients.API
	if tunnelRef := ing.Annotations[AnnTunnel]; tunnelRef != "" {
		tunnel := &tunnelsv1alpha1.CloudflareTunnel{}
		if err := r.Get(ctx, types.NamespacedName{Name: tunnelRef, Namespace: ing.Namespace}, tunnel); err == nil {
			if c, err := r.Clients.ClientFor(ctx, tunnel.Namespace, tunnel.Spec.CredentialsSecretRef); err == nil {
				cf = c
			}
		}
	}

	var reterr error
	if id := ing.Annotations[annVPCServiceID]; id != "" {
		if err := cf.DeleteVPCService(ctx, id); err != nil {
			r.Recorder.Event(ing, corev1.EventTypeWarning, "DeleteVPCServiceFailed", err.Error())
			reterr = err
		}
	}
	if zoneID, recordID := ing.Annotations[annDNSZoneID], ing.Annotations[annDNSRecordID]; recordID != "" {
		if err := cf.DeleteDNSRecord(ctx, zoneID, recordID); err != nil {
			reterr = err
		}
		// Best-effort: remove the ingress rule. Tunnel ID is unknown only if
		// the CR is already gone; skip on error.
		if tunnelRef := ing.Annotations[AnnTunnel]; tunnelRef != "" {
			tunnel := &tunnelsv1alpha1.CloudflareTunnel{}
			if err := r.Get(ctx, types.NamespacedName{Name: tunnelRef, Namespace: ing.Namespace}, tunnel); err == nil && tunnel.Status.TunnelID != "" {
				_ = cf.RemoveIngressRule(ctx, tunnel.Status.TunnelID, resolveHostname(ing))
			}
		}
	}
	if id := ing.Annotations[annHostnameRouteID]; id != "" {
		if err := cf.DeleteHostnameRoute(ctx, id); err != nil {
			r.Recorder.Event(ing, corev1.EventTypeWarning, "DeleteHostnameRouteFailed", err.Error())
			reterr = err
		}
	}
	if reterr != nil {
		return ctrl.Result{RequeueAfter: 30 * time.Second}, reterr
	}

	controllerutil.RemoveFinalizer(ing, ingressFinalizer)
	if err := r.Update(ctx, ing); err != nil {
		return ctrl.Result{}, err
	}
	log.Info("cleaned up ingress resources")
	return ctrl.Result{}, nil
}

func (r *IngressReconciler) patchStatusAnnotations(ctx context.Context, ing *networkingv1.Ingress, desired map[string]string) error {
	if ing.Annotations == nil {
		ing.Annotations = map[string]string{}
	}
	changed := false
	for _, k := range []string{annHostnameRouteID, annVPCServiceID, annDNSZoneID, annDNSRecordID} {
		if v, ok := desired[k]; ok {
			if ing.Annotations[k] != v {
				ing.Annotations[k] = v
				changed = true
			}
		} else if _, exists := ing.Annotations[k]; exists {
			delete(ing.Annotations, k)
			changed = true
		}
	}
	if !changed {
		return nil
	}
	return r.Update(ctx, ing)
}

// isCloudflareIngress reports whether the ingress belongs to this operator.
func isCloudflareIngress(ing *networkingv1.Ingress) bool {
	if ing.Spec.IngressClassName != nil {
		return *ing.Spec.IngressClassName == IngressClassName
	}
	return ing.Annotations["kubernetes.io/ingress.class"] == IngressClassName
}

// resolveHostname picks the hostname: annotation override → first rule host →
// generated <name>.<namespace>.svc.cluster.local.
func resolveHostname(ing *networkingv1.Ingress) string {
	if h := ing.Annotations[AnnHostname]; h != "" {
		return h
	}
	for _, rule := range ing.Spec.Rules {
		if rule.Host != "" {
			return rule.Host
		}
	}
	return fmt.Sprintf("%s.%s.svc.cluster.local", ing.Name, ing.Namespace)
}

// resolveBackend returns the backend service name and port for the hostname's
// rule (or the default backend, or the first path of the first rule).
func resolveBackend(ing *networkingv1.Ingress, hostname string) (string, int32, error) {
	find := func(be *networkingv1.IngressBackend) (string, int32, bool) {
		if be != nil && be.Service != nil {
			port := be.Service.Port.Number
			if port == 0 && be.Service.Port.Name != "" {
				// Named ports unsupported for CF-side config; default to 80.
				port = 80
			}
			if port == 0 {
				port = 80
			}
			return be.Service.Name, port, true
		}
		return "", 0, false
	}
	for _, rule := range ing.Spec.Rules {
		if rule.Host != hostname || rule.HTTP == nil {
			continue
		}
		for _, p := range rule.HTTP.Paths {
			if name, port, ok := find(&p.Backend); ok {
				return name, port, nil
			}
		}
	}
	if name, port, ok := find(ing.Spec.DefaultBackend); ok {
		return name, port, nil
	}
	for _, rule := range ing.Spec.Rules {
		if rule.HTTP == nil {
			continue
		}
		for _, p := range rule.HTTP.Paths {
			if name, port, ok := find(&p.Backend); ok {
				return name, port, nil
			}
		}
	}
	return "", 0, fmt.Errorf("ingress %s/%s has no service backend", ing.Namespace, ing.Name)
}

// ingressesForTunnel maps a CloudflareTunnel to the Ingresses referencing it,
// so they requeue when the tunnel becomes ready or changes.
func (r *IngressReconciler) ingressesForTunnel(ctx context.Context, obj client.Object) []reconcile.Request {
	tunnel, ok := obj.(*tunnelsv1alpha1.CloudflareTunnel)
	if !ok {
		return nil
	}
	ingList := &networkingv1.IngressList{}
	if err := r.List(ctx, ingList, client.InNamespace(tunnel.Namespace)); err != nil {
		return nil
	}
	var reqs []reconcile.Request
	for _, ing := range ingList.Items {
		if isCloudflareIngress(&ing) && ing.Annotations[AnnTunnel] == tunnel.Name {
			reqs = append(reqs, reconcile.Request{
				NamespacedName: types.NamespacedName{Name: ing.Name, Namespace: ing.Namespace},
			})
		}
	}
	return reqs
}

// SetupWithManager sets up the controller with the Manager.
func (r *IngressReconciler) SetupWithManager(mgr ctrl.Manager) error {
	if r.Recorder == nil {
		r.Recorder = mgr.GetEventRecorderFor("ingress-controller")
	}
	return ctrl.NewControllerManagedBy(mgr).
		For(&networkingv1.Ingress{}).
		Watches(&tunnelsv1alpha1.CloudflareTunnel{}, handler.EnqueueRequestsFromMapFunc(r.ingressesForTunnel)).
		Named("ingress").
		Complete(r)
}
