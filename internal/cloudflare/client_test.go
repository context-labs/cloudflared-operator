package cloudflare

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
)

// fakeAPI is a minimal in-memory emulation of the Cloudflare v4 API endpoints
// used by Client.
type fakeAPI struct {
	mu       sync.Mutex
	nextID   int
	tunnels  map[string]map[string]interface{} // id -> tunnel
	routes   map[string]map[string]interface{} // id -> hostname route
	services map[string]map[string]interface{} // id -> directory service
	zones    []map[string]interface{}
	records  map[string]map[string]interface{} // id -> dns record
	configs  map[string][]map[string]interface{}
}

func newFakeAPI() *fakeAPI {
	return &fakeAPI{
		tunnels:  map[string]map[string]interface{}{},
		routes:   map[string]map[string]interface{}{},
		services: map[string]map[string]interface{}{},
		records:  map[string]map[string]interface{}{},
		configs:  map[string][]map[string]interface{}{},
		zones: []map[string]interface{}{
			{"id": "zone-1", "name": "example.com"},
		},
	}
}

func (f *fakeAPI) uuid() string {
	f.nextID++
	return fmt.Sprintf("1111%04d-1111-4111-8111-111111111111", f.nextID)
}

func envelope(result interface{}) map[string]interface{} {
	return map[string]interface{}{
		"success":  true,
		"errors":   []interface{}{},
		"messages": []interface{}{},
		"result":   result,
	}
}

func (f *fakeAPI) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	w.Header().Set("Content-Type", "application/json")
	path := strings.TrimPrefix(r.URL.Path, "/client/v4")
	path = strings.Trim(path, "/")
	parts := strings.Split(path, "/")
	// parts: accounts/{acc}/<rest...>
	if len(parts) < 3 || parts[0] != "accounts" {
		http.Error(w, "bad path", http.StatusNotFound)
		return
	}
	rest := parts[2:]
	var out map[string]interface{}
	code := http.StatusOK
	// The auto-pager stops when a page returns an empty result; emulate a
	// single page of results by returning empty for page > 1.
	pagedOut := r.Method == http.MethodGet && r.URL.Query().Get("page") != "" && r.URL.Query().Get("page") != "1"

	switch {
	case len(rest) == 1 && rest[0] == "cfd_tunnel" && r.Method == http.MethodPost:
		var body map[string]interface{}
		_ = json.NewDecoder(r.Body).Decode(&body)
		id := f.uuid()
		f.tunnels[id] = map[string]interface{}{"id": id, "name": body["name"], "status": "inactive"}
		out = envelope(f.tunnels[id])

	case len(rest) == 1 && rest[0] == "cfd_tunnel" && r.Method == http.MethodGet:
		name := r.URL.Query().Get("name")
		var res []interface{}
		if !pagedOut {
			for _, t := range f.tunnels {
				if name == "" || t["name"] == name {
					res = append(res, t)
				}
			}
		}
		out = envelope(res)

	case len(rest) == 2 && rest[0] == "cfd_tunnel" && r.Method == http.MethodDelete:
		id := rest[1]
		if _, ok := f.tunnels[id]; !ok {
			code = http.StatusNotFound
			out = map[string]interface{}{"success": false, "errors": []interface{}{}, "messages": []interface{}{}, "result": nil}
			break
		}
		delete(f.tunnels, id)
		out = envelope(map[string]interface{}{"id": id})

	case len(rest) == 3 && rest[0] == "cfd_tunnel" && rest[2] == "token":
		id := rest[1]
		if _, ok := f.tunnels[id]; !ok {
			code = http.StatusNotFound
			out = map[string]interface{}{"success": false, "errors": []interface{}{}, "messages": []interface{}{}, "result": nil}
			break
		}
		out = envelope("token-" + id)

	case len(rest) == 3 && rest[0] == "cfd_tunnel" && rest[2] == "configurations" && r.Method == http.MethodGet:
		id := rest[1]
		out = envelope(map[string]interface{}{
			"tunnel_id": id,
			"config":    map[string]interface{}{"ingress": f.configs[id]},
		})

	case len(rest) == 3 && rest[0] == "cfd_tunnel" && rest[2] == "configurations" && r.Method == http.MethodPut:
		id := rest[1]
		var body struct {
			Config struct {
				Ingress []map[string]interface{} `json:"ingress"`
			} `json:"config"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		f.configs[id] = body.Config.Ingress
		out = envelope(map[string]interface{}{"tunnel_id": id, "config": map[string]interface{}{"ingress": body.Config.Ingress}})

	case len(rest) == 3 && rest[0] == "zerotrust" && rest[1] == "routes" && rest[2] == "hostname" && r.Method == http.MethodPost:
		var body map[string]interface{}
		_ = json.NewDecoder(r.Body).Decode(&body)
		id := f.uuid()
		f.routes[id] = map[string]interface{}{
			"id": id, "hostname": body["hostname"], "tunnel_id": body["tunnel_id"],
			"tunnel_name": "t", "comment": body["comment"],
		}
		out = envelope(f.routes[id])

	case len(rest) == 3 && rest[0] == "zerotrust" && rest[1] == "routes" && rest[2] == "hostname" && r.Method == http.MethodGet:
		filter := r.URL.Query().Get("hostname")
		var res []interface{}
		if !pagedOut {
			for _, rt := range f.routes {
				if filter == "" || strings.Contains(strings.ToLower(rt["hostname"].(string)), strings.ToLower(filter)) {
					res = append(res, rt)
				}
			}
		}
		out = envelope(res)

	case len(rest) == 4 && rest[0] == "zerotrust" && rest[1] == "routes" && rest[2] == "hostname" && r.Method == http.MethodDelete:
		id := rest[3]
		if _, ok := f.routes[id]; !ok {
			code = http.StatusNotFound
			out = map[string]interface{}{"success": false, "errors": []interface{}{}, "messages": []interface{}{}, "result": nil}
			break
		}
		delete(f.routes, id)
		out = envelope(map[string]interface{}{"id": id})

	case len(rest) == 3 && rest[0] == "connectivity" && rest[1] == "directory" && rest[2] == "services" && r.Method == http.MethodPost:
		var body map[string]interface{}
		_ = json.NewDecoder(r.Body).Decode(&body)
		id := f.uuid()
		body["service_id"] = id
		body["id"] = id
		f.services[id] = body
		out = envelope(body)

	case len(rest) == 3 && rest[0] == "connectivity" && rest[1] == "directory" && rest[2] == "services" && r.Method == http.MethodGet:
		var res []interface{}
		if !pagedOut {
			for _, s := range f.services {
				res = append(res, s)
			}
		}
		out = envelope(res)

	case len(rest) == 4 && rest[0] == "connectivity" && rest[1] == "directory" && rest[2] == "services" && r.Method == http.MethodDelete:
		id := rest[3]
		if _, ok := f.services[id]; !ok {
			code = http.StatusNotFound
			out = map[string]interface{}{"success": false, "errors": []interface{}{}, "messages": []interface{}{}, "result": nil}
			break
		}
		delete(f.services, id)
		out = envelope(nil)

	default:
		http.Error(w, "unhandled: "+r.Method+" "+path, http.StatusNotFound)
		return
	}

	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(out)
}

func testClient(t *testing.T) (*Client, *fakeAPI, func()) {
	t.Helper()
	fake := newFakeAPI()
	srv := httptest.NewServer(fake)
	c := NewClientWithBaseURL("test-token", "acc-123", srv.URL)
	return c, fake, srv.Close
}

func TestEnsureTunnelCreatesThenReuses(t *testing.T) {
	c, fake, done := testClient(t)
	defer done()
	ctx := context.Background()

	tun, err := c.EnsureTunnel(ctx, "my-tunnel")
	if err != nil {
		t.Fatalf("EnsureTunnel: %v", err)
	}
	if tun.ID == "" {
		t.Fatal("expected tunnel ID")
	}
	tun2, err := c.EnsureTunnel(ctx, "my-tunnel")
	if err != nil {
		t.Fatalf("EnsureTunnel again: %v", err)
	}
	if tun2.ID != tun.ID {
		t.Fatalf("expected reuse, got %s then %s", tun.ID, tun2.ID)
	}
	if len(fake.tunnels) != 1 {
		t.Fatalf("expected 1 tunnel, got %d", len(fake.tunnels))
	}
}

func TestGetTunnelToken(t *testing.T) {
	c, _, done := testClient(t)
	defer done()
	ctx := context.Background()
	tun, _ := c.EnsureTunnel(ctx, "t1")
	tok, err := c.GetTunnelToken(ctx, tun.ID)
	if err != nil {
		t.Fatalf("GetTunnelToken: %v", err)
	}
	if !strings.HasPrefix(tok, "token-") {
		t.Fatalf("unexpected token %q", tok)
	}
}

func TestDeleteTunnel(t *testing.T) {
	c, fake, done := testClient(t)
	defer done()
	ctx := context.Background()
	tun, _ := c.EnsureTunnel(ctx, "t1")
	if err := c.DeleteTunnel(ctx, tun.ID); err != nil {
		t.Fatalf("DeleteTunnel: %v", err)
	}
	if len(fake.tunnels) != 0 {
		t.Fatal("tunnel not deleted")
	}
	// Idempotent.
	if err := c.DeleteTunnel(ctx, tun.ID); err != nil {
		t.Fatalf("DeleteTunnel twice: %v", err)
	}
}

func TestEnsureHostnameRoute(t *testing.T) {
	c, fake, done := testClient(t)
	defer done()
	ctx := context.Background()
	tun, _ := c.EnsureTunnel(ctx, "t1")

	id, err := c.EnsureHostnameRoute(ctx, "app.svc.cluster.local", tun.ID)
	if err != nil {
		t.Fatalf("EnsureHostnameRoute: %v", err)
	}
	id2, err := c.EnsureHostnameRoute(ctx, "app.svc.cluster.local", tun.ID)
	if err != nil {
		t.Fatalf("EnsureHostnameRoute again: %v", err)
	}
	if id != id2 {
		t.Fatal("expected idempotent route creation")
	}

	other, _ := c.EnsureTunnel(ctx, "t2")
	if _, err := c.EnsureHostnameRoute(ctx, "app.svc.cluster.local", other.ID); err == nil {
		t.Fatal("expected conflict error for different tunnel")
	}

	if err := c.DeleteHostnameRoute(ctx, id); err != nil {
		t.Fatalf("DeleteHostnameRoute: %v", err)
	}
	if len(fake.routes) != 0 {
		t.Fatal("route not deleted")
	}
}

func TestEnsureVPCService(t *testing.T) {
	c, fake, done := testClient(t)
	defer done()
	ctx := context.Background()
	tun, _ := c.EnsureTunnel(ctx, "t1")

	sid, err := c.EnsureVPCService(ctx, "redis-dev", "redis.svc.cluster.local", tun.ID, 6379)
	if err != nil {
		t.Fatalf("EnsureVPCService: %v", err)
	}
	sid2, err := c.EnsureVPCService(ctx, "redis-dev", "redis.svc.cluster.local", tun.ID, 6379)
	if err != nil {
		t.Fatalf("EnsureVPCService again: %v", err)
	}
	if sid != sid2 {
		t.Fatal("expected idempotent service creation")
	}
	svc := fake.services[sid]
	if svc["tcp_port"].(float64) != 6379 {
		t.Fatalf("expected tcp_port 6379, got %v", svc["tcp_port"])
	}
	host := svc["host"].(map[string]interface{})
	if host["hostname"] != "redis.svc.cluster.local" {
		t.Fatalf("unexpected host: %v", host)
	}
	rn := host["resolver_network"].(map[string]interface{})
	if rn["tunnel_id"] != tun.ID {
		t.Fatalf("expected resolver_network.tunnel_id %s, got %v", tun.ID, rn["tunnel_id"])
	}

	if err := c.DeleteVPCService(ctx, sid); err != nil {
		t.Fatalf("DeleteVPCService: %v", err)
	}
	if len(fake.services) != 0 {
		t.Fatal("service not deleted")
	}
}

func TestIngressRules(t *testing.T) {
	c, fake, done := testClient(t)
	defer done()
	ctx := context.Background()
	tun, _ := c.EnsureTunnel(ctx, "t1")

	if err := c.EnsureIngressRule(ctx, tun.ID, "app.example.com", "http://app.default.svc:80"); err != nil {
		t.Fatalf("EnsureIngressRule: %v", err)
	}
	cfg := fake.configs[tun.ID]
	if len(cfg) != 2 {
		t.Fatalf("expected 2 rules (hostname + 404), got %d", len(cfg))
	}
	if cfg[0]["hostname"] != "app.example.com" || cfg[0]["service"] != "http://app.default.svc:80" {
		t.Fatalf("unexpected rule: %v", cfg[0])
	}
	if cfg[1]["service"] != "http_status:404" {
		t.Fatalf("expected catch-all, got %v", cfg[1])
	}

	if err := c.EnsureIngressRule(ctx, tun.ID, "b.example.com", "http://b.default.svc:80"); err != nil {
		t.Fatalf("EnsureIngressRule 2: %v", err)
	}
	if len(fake.configs[tun.ID]) != 3 {
		t.Fatalf("expected 3 rules, got %d", len(fake.configs[tun.ID]))
	}

	if err := c.RemoveIngressRule(ctx, tun.ID, "app.example.com"); err != nil {
		t.Fatalf("RemoveIngressRule: %v", err)
	}
	cfg = fake.configs[tun.ID]
	if len(cfg) != 2 || cfg[0]["hostname"] != "b.example.com" {
		t.Fatalf("unexpected rules after removal: %v", cfg)
	}
	if cfg[1]["service"] != "http_status:404" {
		t.Fatal("catch-all missing after removal")
	}
}

func TestListHostnameRoutesForTunnel(t *testing.T) {
	c, _, done := testClient(t)
	defer done()
	ctx := context.Background()
	t1, _ := c.EnsureTunnel(ctx, "t1")
	t2, _ := c.EnsureTunnel(ctx, "t2")
	r1, _ := c.EnsureHostnameRoute(ctx, "a.local", t1.ID)
	r2, _ := c.EnsureHostnameRoute(ctx, "b.local", t1.ID)
	_, _ = c.EnsureHostnameRoute(ctx, "c.local", t2.ID)

	ids, err := c.ListHostnameRoutesForTunnel(ctx, t1.ID)
	if err != nil {
		t.Fatalf("ListHostnameRoutesForTunnel: %v", err)
	}
	if len(ids) != 2 {
		t.Fatalf("expected 2 routes, got %v", ids)
	}
	seen := map[string]bool{r1: true, r2: true}
	for _, id := range ids {
		if !seen[id] {
			t.Fatalf("unexpected route id %s", id)
		}
	}
}
