package controller

import (
	"context"
	"testing"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	"k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/record"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	tunnelsv1alpha1 "github.com/context-labs/cloudflared-operator/api/v1alpha1"
)

func newIngress(name string, annotations map[string]string) *networkingv1.Ingress {
	pathType := networkingv1.PathTypePrefix
	class := IngressClassName
	return &networkingv1.Ingress{
		ObjectMeta: metav1.ObjectMeta{
			Name:        name,
			Namespace:   "default",
			Annotations: annotations,
		},
		Spec: networkingv1.IngressSpec{
			IngressClassName: &class,
			Rules: []networkingv1.IngressRule{{
				Host: "app.example.com",
				IngressRuleValue: networkingv1.IngressRuleValue{
					HTTP: &networkingv1.HTTPIngressRuleValue{
						Paths: []networkingv1.HTTPIngressPath{{
							Path:     "/",
							PathType: &pathType,
							Backend: networkingv1.IngressBackend{
								Service: &networkingv1.IngressServiceBackend{
									Name: "app-svc",
									Port: networkingv1.ServiceBackendPort{Number: 8080},
								},
							},
						}},
					},
				},
			}},
		},
	}
}

var _ = Describe("Ingress Controller", func() {
	ctx := context.Background()

	var fake *fakeCloudflare
	var reconciler *IngressReconciler

	BeforeEach(func() {
		fake = newFakeCloudflare()
		reconciler = &IngressReconciler{
			Client:     k8sClient,
			Scheme:     k8sClient.Scheme(),
			Recorder:   record.NewFakeRecorder(64),
			Cloudflare: fake,
			Clients:    fakeResolver(k8sClient, fake, map[string]*fakeCloudflare{}),
		}
	})

	nn := func(name string) types.NamespacedName {
		return types.NamespacedName{Name: name, Namespace: "default"}
	}
	doReconcile := func(name string) error {
		_, err := reconciler.Reconcile(ctx, reconcile.Request{NamespacedName: nn(name)})
		return err
	}
	mkTunnel := func(name string) {
		tun := &tunnelsv1alpha1.CloudflareTunnel{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "default"},
		}
		if err := k8sClient.Create(ctx, tun); err != nil && !errors.IsAlreadyExists(err) {
			Expect(err).NotTo(HaveOccurred())
		}
		// Simulate the tunnel controller having provisioned it.
		Expect(k8sClient.Get(ctx, nn(name), tun)).To(Succeed())
		tun.Status.TunnelID = "tun-" + name
		Expect(k8sClient.Status().Update(ctx, tun)).To(Succeed())
	}
	cleanupIngress := func(name string) {
		ing := &networkingv1.Ingress{}
		if err := k8sClient.Get(ctx, nn(name), ing); err == nil {
			Expect(k8sClient.Delete(ctx, ing)).To(Succeed())
			_ = doReconcile(name)
			Eventually(func() bool {
				return errors.IsNotFound(k8sClient.Get(ctx, nn(name), ing))
			}).Should(BeTrue())
		}
	}

	It("ignores ingresses of other classes", func() {
		ing := newIngress("other-class", nil)
		other := "nginx"
		ing.Spec.IngressClassName = &other
		Expect(k8sClient.Create(ctx, ing)).To(Succeed())
		defer cleanupIngress("other-class")

		Expect(doReconcile("other-class")).To(Succeed())
		Expect(fake.routes).To(BeEmpty())
	})

	It("skips with an event when the tunnel annotation is missing", func() {
		Expect(k8sClient.Create(ctx, newIngress("no-ann", nil))).To(Succeed())
		defer cleanupIngress("no-ann")

		Expect(doReconcile("no-ann")).To(Succeed())
		Expect(fake.routes).To(BeEmpty())
		ing := &networkingv1.Ingress{}
		Expect(k8sClient.Get(ctx, nn("no-ann"), ing)).To(Succeed())
		Expect(ing.Finalizers).To(BeEmpty(), "no finalizer should be set without a tunnel annotation")
	})

	It("creates a private hostname route for an annotated ingress", func() {
		mkTunnel("my-tunnel")
		ing := newIngress("basic", map[string]string{AnnTunnel: "my-tunnel"})
		Expect(k8sClient.Create(ctx, ing)).To(Succeed())
		defer cleanupIngress("basic")

		Expect(doReconcile("basic")).To(Succeed()) // finalizer
		Expect(doReconcile("basic")).To(Succeed()) // provision

		Expect(fake.routes).To(HaveLen(1))
		for _, r := range fake.routes {
			Expect(r.hostname).To(Equal("app.example.com"))
			Expect(r.tunnelID).To(Equal("tun-my-tunnel"))
		}
	})

	It("rejects vpc-service values of true/empty", func() {
		mkTunnel("my-tunnel")
		ing := newIngress("bad-vpc", map[string]string{
			AnnTunnel:     "my-tunnel",
			AnnVPCService: "true",
		})
		Expect(k8sClient.Create(ctx, ing)).To(Succeed())
		defer cleanupIngress("bad-vpc")

		Expect(doReconcile("bad-vpc")).To(Succeed())
		Expect(doReconcile("bad-vpc")).To(Succeed())
		Expect(fake.services).To(BeEmpty(), "literal \"true\" must not create a service")
	})

	It("creates a VPC service with the backend port", func() {
		mkTunnel("my-tunnel")
		ing := newIngress("with-vpc", map[string]string{
			AnnTunnel:     "my-tunnel",
			AnnVPCService: "app-vpc",
		})
		Expect(k8sClient.Create(ctx, ing)).To(Succeed())
		defer cleanupIngress("with-vpc")

		Expect(doReconcile("with-vpc")).To(Succeed())
		Expect(doReconcile("with-vpc")).To(Succeed())

		Expect(fake.services).To(HaveLen(1))
		for _, s := range fake.services {
			Expect(s.name).To(Equal("app-vpc"))
			Expect(s.port).To(Equal(int64(8080)))
			Expect(s.tunnelID).To(Equal("tun-my-tunnel"))
		}

		By("removing the VPC service when the annotation is removed")
		Expect(k8sClient.Get(ctx, nn("with-vpc"), ing)).To(Succeed())
		delete(ing.Annotations, AnnVPCService)
		Expect(k8sClient.Update(ctx, ing)).To(Succeed())
		Expect(doReconcile("with-vpc")).To(Succeed())
		Expect(fake.services).To(BeEmpty())
	})

	It("creates public DNS and an ingress rule when public=true", func() {
		mkTunnel("my-tunnel")
		ing := newIngress("public", map[string]string{
			AnnTunnel: "my-tunnel",
			AnnPublic: "true",
		})
		Expect(k8sClient.Create(ctx, ing)).To(Succeed())
		defer cleanupIngress("public")

		Expect(doReconcile("public")).To(Succeed())
		Expect(doReconcile("public")).To(Succeed())

		Expect(fake.records).To(HaveLen(1))
		rules := fake.ingress["tun-my-tunnel"]
		Expect(rules).To(HaveKeyWithValue("app.example.com", "http://app-svc.default.svc:8080"))
	})

	It("uses the tunnel's credential override for CF operations", func() {
		perSecret := map[string]*fakeCloudflare{}
		reconciler.Clients = fakeResolver(k8sClient, fake, perSecret)

		secret := &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{Name: "alt-creds", Namespace: "default"},
			Data: map[string][]byte{
				"CLOUDFLARE_API_TOKEN":  []byte("alt-token"),
				"CLOUDFLARE_ACCOUNT_ID": []byte("alt-account"),
			},
		}
		Expect(k8sClient.Create(ctx, secret)).To(Succeed())
		defer func() { _ = k8sClient.Delete(ctx, secret) }()

		tun := &tunnelsv1alpha1.CloudflareTunnel{
			ObjectMeta: metav1.ObjectMeta{Name: "alt-tunnel", Namespace: "default"},
			Spec: tunnelsv1alpha1.CloudflareTunnelSpec{
				CredentialsSecretRef: &corev1.LocalObjectReference{Name: "alt-creds"},
			},
		}
		if err := k8sClient.Create(ctx, tun); err != nil && !errors.IsAlreadyExists(err) {
			Expect(err).NotTo(HaveOccurred())
		}
		Expect(k8sClient.Get(ctx, nn("alt-tunnel"), tun)).To(Succeed())
		tun.Status.TunnelID = "tun-alt-tunnel"
		Expect(k8sClient.Status().Update(ctx, tun)).To(Succeed())

		ing := newIngress("alt-ing", map[string]string{AnnTunnel: "alt-tunnel"})
		Expect(k8sClient.Create(ctx, ing)).To(Succeed())
		defer cleanupIngress("alt-ing")

		Expect(doReconcile("alt-ing")).To(Succeed())
		Expect(doReconcile("alt-ing")).To(Succeed())

		By("routing via the override client")
		alt := perSecret["alt-token"]
		Expect(alt).NotTo(BeNil())
		Expect(alt.routes).To(HaveLen(1))
		Expect(fake.routes).To(BeEmpty(), "default client must not be used")
	})

	It("cleans up all CF resources on delete", func() {
		mkTunnel("my-tunnel")
		ing := newIngress("full", map[string]string{
			AnnTunnel:     "my-tunnel",
			AnnVPCService: "full-vpc",
			AnnPublic:     "true",
		})
		Expect(k8sClient.Create(ctx, ing)).To(Succeed())

		Expect(doReconcile("full")).To(Succeed())
		Expect(doReconcile("full")).To(Succeed())
		Expect(fake.routes).To(HaveLen(1))
		Expect(fake.services).To(HaveLen(1))
		Expect(fake.records).To(HaveLen(1))

		Expect(k8sClient.Get(ctx, nn("full"), ing)).To(Succeed())
		Expect(k8sClient.Delete(ctx, ing)).To(Succeed())
		Expect(doReconcile("full")).To(Succeed())

		Expect(fake.routes).To(BeEmpty())
		Expect(fake.services).To(BeEmpty())
		Expect(fake.records).To(BeEmpty())
		Expect(fake.ingress["tun-my-tunnel"]).To(BeEmpty())

		Eventually(func() bool {
			return errors.IsNotFound(k8sClient.Get(ctx, nn("full"), ing))
		}).Should(BeTrue())
	})
})

// Pure-function tests (no envtest needed).
func TestResolveHostname(t *testing.T) {
	ing := newIngress("x", nil)
	if got := resolveHostname(ing); got != "app.example.com" {
		t.Fatalf("expected rule host, got %q", got)
	}
	ing.Annotations = map[string]string{AnnHostname: "custom.local"}
	if got := resolveHostname(ing); got != "custom.local" {
		t.Fatalf("expected annotation override, got %q", got)
	}
	ing.Spec.Rules = nil
	ing.Annotations = nil
	if got := resolveHostname(ing); got != "x.default.svc.cluster.local" {
		t.Fatalf("expected generated hostname, got %q", got)
	}
}

func TestResolveBackend(t *testing.T) {
	ing := newIngress("x", nil)
	name, port, err := resolveBackend(ing, "app.example.com")
	if err != nil {
		t.Fatal(err)
	}
	if name != "app-svc" || port != 8080 {
		t.Fatalf("got %s:%d", name, port)
	}
	if _, _, err := resolveBackend(&networkingv1.Ingress{}, "h"); err == nil {
		t.Fatal("expected error for missing backend")
	}
}
