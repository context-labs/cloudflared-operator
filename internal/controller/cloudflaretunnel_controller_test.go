package controller

import (
	"context"
	"fmt"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/record"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	tunnelsv1alpha1 "github.com/context-labs/cloudflared-operator/api/v1alpha1"
)

var _ = Describe("CloudflareTunnel Controller", func() {
	const resourceName = "test-tunnel"

	ctx := context.Background()
	typeNamespacedName := types.NamespacedName{Name: resourceName, Namespace: "default"}

	var fake *fakeCloudflare
	var perSecret map[string]*fakeCloudflare
	var reconciler *CloudflareTunnelReconciler

	BeforeEach(func() {
		fake = newFakeCloudflare()
		perSecret = map[string]*fakeCloudflare{}
		reconciler = &CloudflareTunnelReconciler{
			Client:     k8sClient,
			Scheme:     k8sClient.Scheme(),
			Recorder:   record.NewFakeRecorder(32),
			Cloudflare: fake,
			Clients:    fakeResolver(k8sClient, fake, perSecret),
		}

		cloudflaretunnel := &tunnelsv1alpha1.CloudflareTunnel{}
		err := k8sClient.Get(ctx, typeNamespacedName, cloudflaretunnel)
		if err != nil && errors.IsNotFound(err) {
			resource := &tunnelsv1alpha1.CloudflareTunnel{
				ObjectMeta: metav1.ObjectMeta{Name: resourceName, Namespace: "default"},
			}
			Expect(k8sClient.Create(ctx, resource)).To(Succeed())
		}
	})

	AfterEach(func() {
		resource := &tunnelsv1alpha1.CloudflareTunnel{}
		if err := k8sClient.Get(ctx, typeNamespacedName, resource); err == nil {
			Expect(k8sClient.Delete(ctx, resource)).To(Succeed())
			// Drive the finalizer path.
			_, _ = reconciler.Reconcile(ctx, reconcile.Request{NamespacedName: typeNamespacedName})
			Eventually(func() bool {
				return errors.IsNotFound(k8sClient.Get(ctx, typeNamespacedName, resource))
			}).Should(BeTrue())
		}
	})

	doReconcile := func() {
		_, err := reconciler.Reconcile(ctx, reconcile.Request{NamespacedName: typeNamespacedName})
		Expect(err).NotTo(HaveOccurred())
	}

	It("provisions a tunnel, token secret and cloudflared deployment", func() {
		doReconcile() // adds finalizer
		doReconcile() // provisions

		updated := &tunnelsv1alpha1.CloudflareTunnel{}
		Expect(k8sClient.Get(ctx, typeNamespacedName, updated)).To(Succeed())
		Expect(updated.Status.TunnelID).NotTo(BeEmpty())
		Expect(updated.Status.TunnelName).To(Equal(resourceName))
		Expect(updated.Status.TokenSecretName).To(Equal(resourceName + "-token"))

		By("creating exactly one Cloudflare tunnel")
		Expect(fake.tunnels).To(HaveLen(1))

		By("storing the run token in a Secret")
		secret := &corev1.Secret{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Name: resourceName + "-token", Namespace: "default"}, secret)).To(Succeed())
		Expect(string(secret.Data["token"])).To(Equal("token-for-" + updated.Status.TunnelID))

		By("creating the cloudflared Deployment")
		dep := &appsv1.Deployment{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Name: resourceName, Namespace: "default"}, dep)).To(Succeed())
		Expect(*dep.Spec.Replicas).To(Equal(int32(2)))
		Expect(dep.Spec.Template.Spec.Containers[0].Args).To(ContainElement("--no-autoupdate"))

		By("setting the Ready condition")
		var ready bool
		for _, c := range updated.Status.Conditions {
			if c.Type == "Ready" && c.Status == metav1.ConditionTrue {
				ready = true
			}
		}
		Expect(ready).To(BeTrue(), "expected Ready=True condition, got %v", updated.Status.Conditions)
	})

	It("deletes the Cloudflare tunnel when the CR is removed", func() {
		doReconcile()
		doReconcile()

		resource := &tunnelsv1alpha1.CloudflareTunnel{}
		Expect(k8sClient.Get(ctx, typeNamespacedName, resource)).To(Succeed())
		tunnelID := resource.Status.TunnelID
		Expect(k8sClient.Delete(ctx, resource)).To(Succeed())
		doReconcile()

		for _, t := range fake.tunnels {
			Expect(t.ID).NotTo(Equal(tunnelID), "cloudflare tunnel should have been deleted")
		}
	})

	It("refuses deletion while Ingresses still reference the tunnel", func() {
		doReconcile()
		doReconcile()

		ing := newIngress("attached", map[string]string{AnnTunnel: resourceName})
		Expect(k8sClient.Create(ctx, ing)).To(Succeed())
		defer func() {
			_ = k8sClient.Delete(ctx, ing)
		}()

		resource := &tunnelsv1alpha1.CloudflareTunnel{}
		Expect(k8sClient.Get(ctx, typeNamespacedName, resource)).To(Succeed())
		Expect(k8sClient.Delete(ctx, resource)).To(Succeed())

		res, err := reconciler.Reconcile(ctx, reconcile.Request{NamespacedName: typeNamespacedName})
		Expect(err).NotTo(HaveOccurred())
		Expect(res.RequeueAfter).NotTo(BeZero(), "should requeue while in use")

		By("keeping the finalizer and the Cloudflare tunnel")
		Expect(k8sClient.Get(ctx, typeNamespacedName, resource)).To(Succeed())
		Expect(resource.Finalizers).To(ContainElement(tunnelFinalizer))
		Expect(fake.tunnels).To(HaveLen(1))

		By("deleting once the Ingress is gone")
		Expect(k8sClient.Delete(ctx, ing)).To(Succeed())
		doReconcile()
		Eventually(func() bool {
			return errors.IsNotFound(k8sClient.Get(ctx, typeNamespacedName, resource))
		}).Should(BeTrue())
		Expect(fake.tunnels).To(BeEmpty())
	})

	It("uses per-CR credentials when credentialsSecretRef is set", func() {
		secret := &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{Name: "alt-creds", Namespace: "default"},
			Data: map[string][]byte{
				"CLOUDFLARE_API_TOKEN":  []byte("alt-token"),
				"CLOUDFLARE_ACCOUNT_ID": []byte("alt-account"),
			},
		}
		Expect(k8sClient.Create(ctx, secret)).To(Succeed())
		defer func() { _ = k8sClient.Delete(ctx, secret) }()

		resource := &tunnelsv1alpha1.CloudflareTunnel{}
		Expect(k8sClient.Get(ctx, typeNamespacedName, resource)).To(Succeed())
		resource.Spec.CredentialsSecretRef = &corev1.LocalObjectReference{Name: "alt-creds"}
		Expect(k8sClient.Update(ctx, resource)).To(Succeed())

		doReconcile()
		doReconcile()

		By("creating the tunnel via the override client, not the default")
		alt := perSecret["alt-token"]
		Expect(alt).NotTo(BeNil())
		Expect(alt.tunnels).To(HaveLen(1))
		Expect(fake.tunnels).To(BeEmpty())
	})

	It("surfaces Cloudflare errors as events and requeues", func() {
		fake.errOnEnsureTunnel = fmt.Errorf("boom")
		res, err := reconciler.Reconcile(ctx, reconcile.Request{NamespacedName: typeNamespacedName})
		Expect(err).To(HaveOccurred())
		Expect(res.RequeueAfter).NotTo(BeZero())
	})
})
