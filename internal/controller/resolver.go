package controller

import (
	"context"
	"fmt"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/context-labs/cloudflared-operator/internal/cloudflare"
)

// ClientResolver hands out cloudflare.API instances, honoring per-tunnel
// credentialsSecretRef overrides and caching the constructed clients.
type ClientResolver struct {
	Client    client.Client
	API       cloudflare.API // default (operator-wide credentials)
	newClient func(apiToken, accountID string) cloudflare.API

	cache map[types.NamespacedName]cloudflare.API
}

// NewClientResolver builds a resolver whose per-secret clients are created by
// newClient (cloudflare.NewClient in production).
func NewClientResolver(c client.Client, def cloudflare.API, newClient func(token, accountID string) cloudflare.API) *ClientResolver {
	return &ClientResolver{
		Client:    c,
		API:       def,
		newClient: newClient,
		cache:     map[types.NamespacedName]cloudflare.API{},
	}
}

// ClientFor returns the API client for a tunnel CR: the default client unless
// the CR sets spec.credentialsSecretRef.
func (r *ClientResolver) ClientFor(ctx context.Context, namespace string, ref *corev1.LocalObjectReference) (cloudflare.API, error) {
	if ref == nil || ref.Name == "" {
		return r.API, nil
	}
	key := types.NamespacedName{Name: ref.Name, Namespace: namespace}
	if c, ok := r.cache[key]; ok {
		return c, nil
	}
	secret := &corev1.Secret{}
	if err := r.Client.Get(ctx, key, secret); err != nil {
		return nil, fmt.Errorf("getting credentials secret %s/%s: %w", namespace, ref.Name, err)
	}
	token := string(secret.Data["CLOUDFLARE_API_TOKEN"])
	accountID := string(secret.Data["CLOUDFLARE_ACCOUNT_ID"])
	if token == "" || accountID == "" {
		return nil, fmt.Errorf("credentials secret %s/%s must contain CLOUDFLARE_API_TOKEN and CLOUDFLARE_ACCOUNT_ID", namespace, ref.Name)
	}
	c := r.newClient(token, accountID)
	r.cache[key] = c
	return c, nil
}
