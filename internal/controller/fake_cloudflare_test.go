package controller

import (
	"context"
	"fmt"
	"sort"
	"sync"

	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/context-labs/cloudflared-operator/internal/cloudflare"
)

// fakeCloudflare is an in-memory cloudflare.API for tests.
type fakeCloudflare struct {
	mu       sync.Mutex
	nextID   int
	tunnels  map[string]cloudflare.Tunnel // name -> tunnel
	tokens   map[string]string            // tunnelID -> token
	routes   map[string]routeRec          // routeID -> record
	services map[string]svcRec            // serviceID -> record
	records  map[string]dnsRec            // recordID -> record
	ingress  map[string]map[string]string // tunnelID -> hostname -> service

	errOnEnsureTunnel error
}

type routeRec struct {
	hostname string
	tunnelID string
}

type svcRec struct {
	name     string
	hostname string
	tunnelID string
	port     int64
}

type dnsRec struct {
	zoneID  string
	content string
}

func newFakeCloudflare() *fakeCloudflare {
	return &fakeCloudflare{
		tunnels:  map[string]cloudflare.Tunnel{},
		tokens:   map[string]string{},
		routes:   map[string]routeRec{},
		services: map[string]svcRec{},
		records:  map[string]dnsRec{},
		ingress:  map[string]map[string]string{},
	}
}

func (f *fakeCloudflare) id(prefix string) string {
	f.nextID++
	return fmt.Sprintf("%s-%04d", prefix, f.nextID)
}

func (f *fakeCloudflare) EnsureTunnel(ctx context.Context, name string) (cloudflare.Tunnel, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.errOnEnsureTunnel != nil {
		return cloudflare.Tunnel{}, f.errOnEnsureTunnel
	}
	if t, ok := f.tunnels[name]; ok {
		return t, nil
	}
	t := cloudflare.Tunnel{ID: f.id("tun"), Name: name, Connections: 4}
	f.tunnels[name] = t
	f.tokens[t.ID] = "token-for-" + t.ID
	return t, nil
}

func (f *fakeCloudflare) GetTunnelToken(ctx context.Context, tunnelID string) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if tok, ok := f.tokens[tunnelID]; ok {
		return tok, nil
	}
	return "", fmt.Errorf("unknown tunnel %s", tunnelID)
}

func (f *fakeCloudflare) DeleteTunnel(ctx context.Context, tunnelID string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	for n, t := range f.tunnels {
		if t.ID == tunnelID {
			delete(f.tunnels, n)
		}
	}
	return nil
}

func (f *fakeCloudflare) EnsureHostnameRoute(ctx context.Context, hostname, tunnelID string) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for id, r := range f.routes {
		if r.hostname == hostname {
			if r.tunnelID != tunnelID {
				return "", fmt.Errorf("hostname %q already routed to %s", hostname, r.tunnelID)
			}
			return id, nil
		}
	}
	id := f.id("route")
	f.routes[id] = routeRec{hostname: hostname, tunnelID: tunnelID}
	return id, nil
}

func (f *fakeCloudflare) DeleteHostnameRoute(ctx context.Context, routeID string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	delete(f.routes, routeID)
	return nil
}

func (f *fakeCloudflare) ListHostnameRoutesForTunnel(ctx context.Context, tunnelID string) ([]string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var ids []string
	for id, r := range f.routes {
		if r.tunnelID == tunnelID {
			ids = append(ids, id)
		}
	}
	sort.Strings(ids)
	return ids, nil
}

func (f *fakeCloudflare) EnsureVPCService(ctx context.Context, name, hostname, tunnelID string, port int64) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for id, s := range f.services {
		if s.name == name {
			return id, nil
		}
	}
	id := f.id("svc")
	f.services[id] = svcRec{name: name, hostname: hostname, tunnelID: tunnelID, port: port}
	return id, nil
}

func (f *fakeCloudflare) DeleteVPCService(ctx context.Context, serviceID string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	delete(f.services, serviceID)
	return nil
}

func (f *fakeCloudflare) ListVPCServicesForTunnel(ctx context.Context, tunnelID string) ([]string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var ids []string
	for id, s := range f.services {
		if s.tunnelID == tunnelID {
			ids = append(ids, id)
		}
	}
	sort.Strings(ids)
	return ids, nil
}

func (f *fakeCloudflare) EnsurePublicCNAME(ctx context.Context, hostname, tunnelID string) (string, string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for id, r := range f.records {
		if r.content == fmt.Sprintf("%s.cfargotunnel.com", tunnelID) {
			return r.zoneID, id, nil
		}
	}
	id := f.id("rec")
	f.records[id] = dnsRec{zoneID: "zone-1", content: fmt.Sprintf("%s.cfargotunnel.com", tunnelID)}
	return "zone-1", id, nil
}

func (f *fakeCloudflare) DeleteDNSRecord(ctx context.Context, zoneID, recordID string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	delete(f.records, recordID)
	return nil
}

func (f *fakeCloudflare) EnsureIngressRule(ctx context.Context, tunnelID, hostname, service string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.ingress[tunnelID] == nil {
		f.ingress[tunnelID] = map[string]string{}
	}
	f.ingress[tunnelID][hostname] = service
	return nil
}

func (f *fakeCloudflare) RemoveIngressRule(ctx context.Context, tunnelID, hostname string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	delete(f.ingress[tunnelID], hostname)
	return nil
}

// fakeResolver builds a ClientResolver that returns per-secret fakes, so tests
// can distinguish which client was used.
func fakeResolver(c client.Client, def *fakeCloudflare, perSecret map[string]*fakeCloudflare) *ClientResolver {
	return NewClientResolver(c, def, func(token, accountID string) cloudflare.API {
		if f, ok := perSecret[token]; ok {
			return f
		}
		f := newFakeCloudflare()
		perSecret[token] = f
		return f
	})
}
