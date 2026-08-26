// Package cloudflare provides a thin, mockable wrapper around the
// cloudflare-go v7 SDK for the APIs the operator needs: Zero Trust tunnels,
// private hostname routes, Workers VPC (connectivity directory) services,
// public DNS records and remote tunnel ingress configuration.
package cloudflare

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"errors"
	"fmt"
	"strings"

	"github.com/cloudflare/cloudflare-go/v7"
	"github.com/cloudflare/cloudflare-go/v7/connectivity"
	"github.com/cloudflare/cloudflare-go/v7/dns"
	"github.com/cloudflare/cloudflare-go/v7/option"
	"github.com/cloudflare/cloudflare-go/v7/shared"
	"github.com/cloudflare/cloudflare-go/v7/zero_trust"
	"github.com/cloudflare/cloudflare-go/v7/zones"
)

// Tunnel is the operator-facing view of a Cloudflare tunnel.
type Tunnel struct {
	ID          string
	Name        string
	Connections int32
}

// API is the subset of the Cloudflare API used by the operator. It is an
// interface so controllers can be tested with a fake.
type API interface {
	// EnsureTunnel returns the tunnel with the given name, creating it if it
	// does not exist.
	EnsureTunnel(ctx context.Context, name string) (Tunnel, error)
	// GetTunnelToken returns the run token for the tunnel.
	GetTunnelToken(ctx context.Context, tunnelID string) (string, error)
	// DeleteTunnel deletes the tunnel.
	DeleteTunnel(ctx context.Context, tunnelID string) error

	// EnsureHostnameRoute ensures a private hostname route hostname -> tunnelID
	// exists and returns its ID. It returns an error if the hostname is routed
	// to a different tunnel.
	EnsureHostnameRoute(ctx context.Context, hostname, tunnelID string) (string, error)
	// DeleteHostnameRoute deletes a hostname route by ID.
	DeleteHostnameRoute(ctx context.Context, routeID string) error
	// ListHostnameRoutesForTunnel lists hostname route IDs pointing at a tunnel.
	ListHostnameRoutesForTunnel(ctx context.Context, tunnelID string) ([]string, error)

	// EnsureVPCService ensures a connectivity-directory TCP service
	// (Workers VPC service) exists for hostname via tunnelID and returns its ID.
	EnsureVPCService(ctx context.Context, name, hostname, tunnelID string, port int64) (string, error)
	// DeleteVPCService deletes a VPC service by ID.
	DeleteVPCService(ctx context.Context, serviceID string) error
	// ListVPCServicesForTunnel lists VPC service IDs resolved through a tunnel.
	ListVPCServicesForTunnel(ctx context.Context, tunnelID string) ([]string, error)

	// EnsurePublicCNAME ensures a proxied CNAME hostname -> <tunnelID>.cfargotunnel.com
	// exists in the zone owning hostname, and returns zone ID + record ID.
	EnsurePublicCNAME(ctx context.Context, hostname, tunnelID string) (zoneID, recordID string, err error)
	// DeleteDNSRecord deletes a DNS record.
	DeleteDNSRecord(ctx context.Context, zoneID, recordID string) error

	// EnsureIngressRule merges hostname -> service into the tunnel's remote
	// configuration (with an http_status:404 catch-all) and saves it.
	EnsureIngressRule(ctx context.Context, tunnelID, hostname, service string) error
	// RemoveIngressRule removes hostname from the tunnel's remote configuration.
	RemoveIngressRule(ctx context.Context, tunnelID, hostname string) error
}

// Client implements API using cloudflare-go v7.
type Client struct {
	accountID string
	tunnels   *zero_trust.TunnelCloudflaredService
	tokens    *zero_trust.TunnelCloudflaredTokenService
	routes    *zero_trust.NetworkHostnameRouteService
	services  *connectivity.DirectoryServiceService
	configs   *zero_trust.TunnelCloudflaredConfigurationService
	zones     *zones.ZoneService
	records   *dns.RecordService
}

// NewClient builds a Client from an API token and account ID.
func NewClient(apiToken, accountID string) *Client {
	opts := []option.RequestOption{option.WithAPIToken(apiToken)}
	return &Client{
		accountID: accountID,
		tunnels:   zero_trust.NewTunnelCloudflaredService(opts...),
		tokens:    zero_trust.NewTunnelCloudflaredTokenService(opts...),
		routes:    zero_trust.NewNetworkHostnameRouteService(opts...),
		services:  connectivity.NewDirectoryServiceService(opts...),
		configs:   zero_trust.NewTunnelCloudflaredConfigurationService(opts...),
		zones:     zones.NewZoneService(opts...),
		records:   dns.NewRecordService(opts...),
	}
}

// NewClientWithBaseURL is used in tests to point the client at a fake server.
func NewClientWithBaseURL(apiToken, accountID, baseURL string) *Client {
	opts := []option.RequestOption{
		option.WithAPIToken(apiToken),
		option.WithBaseURL(baseURL),
	}
	return &Client{
		accountID: accountID,
		tunnels:   zero_trust.NewTunnelCloudflaredService(opts...),
		tokens:    zero_trust.NewTunnelCloudflaredTokenService(opts...),
		routes:    zero_trust.NewNetworkHostnameRouteService(opts...),
		services:  connectivity.NewDirectoryServiceService(opts...),
		configs:   zero_trust.NewTunnelCloudflaredConfigurationService(opts...),
		zones:     zones.NewZoneService(opts...),
		records:   dns.NewRecordService(opts...),
	}
}

var errNotFound = errors.New("cloudflare: not found")

func isNotFound(err error) bool {
	if err == nil {
		return false
	}
	var apiErr *cloudflare.Error
	if errors.As(err, &apiErr) {
		return apiErr.StatusCode == 404
	}
	return errors.Is(err, errNotFound)
}

func tunnelFromShared(t shared.CloudflareTunnel) Tunnel {
	//nolint:staticcheck // SA1019: Connections is deprecated upstream but still
	// returned by the list/get endpoints; the dedicated connections endpoint can
	// be adopted later without changing the Tunnel shape.
	return Tunnel{ID: t.ID, Name: t.Name, Connections: int32(len(t.Connections))}
}

func (c *Client) EnsureTunnel(ctx context.Context, name string) (Tunnel, error) {
	pager := c.tunnels.ListAutoPaging(ctx, zero_trust.TunnelCloudflaredListParams{
		AccountID: cloudflare.F(c.accountID),
		Name:      cloudflare.F(name),
	})
	for pager.Next() {
		t := pager.Current()
		if t.Name == name && t.DeletedAt.IsZero() {
			return tunnelFromShared(t), nil
		}
	}
	if err := pager.Err(); err != nil {
		return Tunnel{}, fmt.Errorf("listing tunnels: %w", err)
	}

	secret := make([]byte, 32)
	if _, err := rand.Read(secret); err != nil {
		return Tunnel{}, fmt.Errorf("generating tunnel secret: %w", err)
	}
	created, err := c.tunnels.New(ctx, zero_trust.TunnelCloudflaredNewParams{
		AccountID:    cloudflare.F(c.accountID),
		Name:         cloudflare.F(name),
		ConfigSrc:    cloudflare.F(zero_trust.TunnelCloudflaredNewParamsConfigSrcCloudflare),
		TunnelSecret: cloudflare.F(base64.StdEncoding.EncodeToString(secret)),
	})
	if err != nil {
		return Tunnel{}, fmt.Errorf("creating tunnel %q: %w", name, err)
	}
	return tunnelFromShared(*created), nil
}

func (c *Client) GetTunnelToken(ctx context.Context, tunnelID string) (string, error) {
	token, err := c.tokens.Get(ctx, tunnelID, zero_trust.TunnelCloudflaredTokenGetParams{
		AccountID: cloudflare.F(c.accountID),
	})
	if err != nil {
		return "", fmt.Errorf("getting tunnel token: %w", err)
	}
	return *token, nil
}

func (c *Client) DeleteTunnel(ctx context.Context, tunnelID string) error {
	_, err := c.tunnels.Delete(ctx, tunnelID, zero_trust.TunnelCloudflaredDeleteParams{
		AccountID: cloudflare.F(c.accountID),
	})
	if err != nil && !isNotFound(err) {
		return fmt.Errorf("deleting tunnel: %w", err)
	}
	return nil
}

func (c *Client) EnsureHostnameRoute(ctx context.Context, hostname, tunnelID string) (string, error) {
	pager := c.routes.ListAutoPaging(ctx, zero_trust.NetworkHostnameRouteListParams{
		AccountID: cloudflare.F(c.accountID),
		Hostname:  cloudflare.F(hostname),
	})
	for pager.Next() {
		r := pager.Current()
		if !strings.EqualFold(r.Hostname, hostname) {
			continue
		}
		if r.TunnelID != tunnelID {
			return "", fmt.Errorf("hostname %q is already routed to tunnel %s (%s), not %s",
				hostname, r.TunnelID, r.TunnelName, tunnelID)
		}
		return r.ID, nil
	}
	if err := pager.Err(); err != nil {
		return "", fmt.Errorf("listing hostname routes: %w", err)
	}

	route, err := c.routes.New(ctx, zero_trust.NetworkHostnameRouteNewParams{
		AccountID: cloudflare.F(c.accountID),
		Hostname:  cloudflare.F(hostname),
		TunnelID:  cloudflare.F(tunnelID),
		Comment:   cloudflare.F("managed by cloudflared-operator"),
	})
	if err != nil {
		return "", fmt.Errorf("creating hostname route for %q: %w", hostname, err)
	}
	return route.ID, nil
}

func (c *Client) DeleteHostnameRoute(ctx context.Context, routeID string) error {
	_, err := c.routes.Delete(ctx, routeID, zero_trust.NetworkHostnameRouteDeleteParams{
		AccountID: cloudflare.F(c.accountID),
	})
	if err != nil && !isNotFound(err) {
		return fmt.Errorf("deleting hostname route: %w", err)
	}
	return nil
}

func (c *Client) ListHostnameRoutesForTunnel(ctx context.Context, tunnelID string) ([]string, error) {
	var ids []string
	pager := c.routes.ListAutoPaging(ctx, zero_trust.NetworkHostnameRouteListParams{
		AccountID: cloudflare.F(c.accountID),
	})
	for pager.Next() {
		if r := pager.Current(); r.TunnelID == tunnelID {
			ids = append(ids, r.ID)
		}
	}
	return ids, pager.Err()
}

func (c *Client) EnsureVPCService(ctx context.Context, name, hostname, tunnelID string, port int64) (string, error) {
	pager := c.services.ListAutoPaging(ctx, connectivity.DirectoryServiceListParams{
		AccountID: cloudflare.F(c.accountID),
	})
	for pager.Next() {
		s := pager.Current()
		if s.Name == name {
			return s.ServiceID, nil
		}
	}
	if err := pager.Err(); err != nil {
		return "", fmt.Errorf("listing vpc services: %w", err)
	}

	svc, err := c.services.New(ctx, connectivity.DirectoryServiceNewParams{
		AccountID: cloudflare.F(c.accountID),
		Body: connectivity.DirectoryServiceNewParamsBodyInfraTCPServiceConfig{
			Name:    cloudflare.F(name),
			Type:    cloudflare.F(connectivity.DirectoryServiceNewParamsBodyInfraTCPServiceConfigTypeTCP),
			TCPPort: cloudflare.F(port),
			Host: cloudflare.F[connectivity.DirectoryServiceNewParamsBodyInfraTCPServiceConfigHostUnion](
				connectivity.DirectoryServiceNewParamsBodyInfraTCPServiceConfigHostInfraHostnameHost{
					Hostname: cloudflare.F(hostname),
					ResolverNetwork: cloudflare.F(connectivity.DirectoryServiceNewParamsBodyInfraTCPServiceConfigHostInfraHostnameHostResolverNetwork{
						TunnelID: cloudflare.F(tunnelID),
					}),
				}),
			TLSSettings: cloudflare.F(connectivity.DirectoryServiceNewParamsBodyInfraTCPServiceConfigTLSSettings{
				CERTVerificationMode: cloudflare.F("disabled"),
			}),
		},
	})
	if err != nil {
		return "", fmt.Errorf("creating vpc service %q: %w", name, err)
	}
	return svc.ServiceID, nil
}

func (c *Client) DeleteVPCService(ctx context.Context, serviceID string) error {
	err := c.services.Delete(ctx, serviceID, connectivity.DirectoryServiceDeleteParams{
		AccountID: cloudflare.F(c.accountID),
	})
	if err != nil && !isNotFound(err) {
		return fmt.Errorf("deleting vpc service: %w", err)
	}
	return nil
}

func (c *Client) ListVPCServicesForTunnel(ctx context.Context, tunnelID string) ([]string, error) {
	var ids []string
	pager := c.services.ListAutoPaging(ctx, connectivity.DirectoryServiceListParams{
		AccountID: cloudflare.F(c.accountID),
	})
	for pager.Next() {
		s := pager.Current()
		if host, ok := s.Host.(map[string]interface{}); ok {
			if rn, ok := host["resolver_network"].(map[string]interface{}); ok {
				if rn["tunnel_id"] == tunnelID {
					ids = append(ids, s.ServiceID)
				}
			}
		}
	}
	return ids, pager.Err()
}

// findZone returns the zone whose name is a suffix of hostname (longest match).
func (c *Client) findZone(ctx context.Context, hostname string) (zones.Zone, error) {
	parts := strings.Split(hostname, ".")
	for i := 1; i < len(parts)-1; i++ {
		candidate := strings.Join(parts[i:], ".")
		pager := c.zones.ListAutoPaging(ctx, zones.ZoneListParams{
			Name: cloudflare.F(candidate),
		})
		for pager.Next() {
			z := pager.Current()
			if strings.EqualFold(z.Name, candidate) {
				return z, nil
			}
		}
		if err := pager.Err(); err != nil {
			return zones.Zone{}, fmt.Errorf("listing zones: %w", err)
		}
	}
	return zones.Zone{}, fmt.Errorf("no Cloudflare zone found for hostname %q", hostname)
}

func (c *Client) EnsurePublicCNAME(ctx context.Context, hostname, tunnelID string) (string, string, error) {
	zone, err := c.findZone(ctx, hostname)
	if err != nil {
		return "", "", err
	}
	content := fmt.Sprintf("%s.cfargotunnel.com", tunnelID)

	pager := c.records.ListAutoPaging(ctx, dns.RecordListParams{
		ZoneID: cloudflare.F(zone.ID),
		Name:   cloudflare.F(dns.RecordListParamsName{Exact: cloudflare.F(hostname)}),
	})
	for pager.Next() {
		r := pager.Current()
		if strings.EqualFold(r.Name, hostname) && string(r.Type) == "CNAME" {
			return zone.ID, r.ID, nil
		}
	}
	if err := pager.Err(); err != nil {
		return "", "", fmt.Errorf("listing dns records: %w", err)
	}

	rec, err := c.records.New(ctx, dns.RecordNewParams{
		ZoneID: cloudflare.F(zone.ID),
		Body: dns.CNAMERecordParam{
			Name:    cloudflare.F(hostname),
			Type:    cloudflare.F(dns.CNAMERecordTypeCNAME),
			Content: cloudflare.F(content),
			TTL:     cloudflare.F(dns.TTL1),
			Proxied: cloudflare.F(true),
			Comment: cloudflare.F("managed by cloudflared-operator"),
		},
	})
	if err != nil {
		return "", "", fmt.Errorf("creating CNAME for %q: %w", hostname, err)
	}
	return zone.ID, rec.ID, nil
}

func (c *Client) DeleteDNSRecord(ctx context.Context, zoneID, recordID string) error {
	_, err := c.records.Delete(ctx, recordID, dns.RecordDeleteParams{
		ZoneID: cloudflare.F(zoneID),
	})
	if err != nil && !isNotFound(err) {
		return fmt.Errorf("deleting dns record: %w", err)
	}
	return nil
}

func (c *Client) getIngressRules(ctx context.Context, tunnelID string) ([]zero_trust.TunnelCloudflaredConfigurationGetResponseConfigIngress, error) {
	cfg, err := c.configs.Get(ctx, tunnelID, zero_trust.TunnelCloudflaredConfigurationGetParams{
		AccountID: cloudflare.F(c.accountID),
	})
	if err != nil {
		if isNotFound(err) {
			return nil, nil
		}
		return nil, fmt.Errorf("getting tunnel configuration: %w", err)
	}
	return cfg.Config.Ingress, nil
}

func putIngressRules(ctx context.Context, c *Client, tunnelID string, rules []zero_trust.TunnelCloudflaredConfigurationUpdateParamsConfigIngress) error {
	if len(rules) == 0 || rules[len(rules)-1].Service.Value != "http_status:404" {
		rules = append(rules, zero_trust.TunnelCloudflaredConfigurationUpdateParamsConfigIngress{
			Service: cloudflare.F("http_status:404"),
		})
	}
	_, err := c.configs.Update(ctx, tunnelID, zero_trust.TunnelCloudflaredConfigurationUpdateParams{
		AccountID: cloudflare.F(c.accountID),
		Config: cloudflare.F(zero_trust.TunnelCloudflaredConfigurationUpdateParamsConfig{
			Ingress: cloudflare.F(rules),
		}),
	})
	if err != nil {
		return fmt.Errorf("updating tunnel configuration: %w", err)
	}
	return nil
}

func (c *Client) EnsureIngressRule(ctx context.Context, tunnelID, hostname, service string) error {
	existing, err := c.getIngressRules(ctx, tunnelID)
	if err != nil {
		return err
	}
	rules := make([]zero_trust.TunnelCloudflaredConfigurationUpdateParamsConfigIngress, 0, len(existing)+1)
	found := false
	for _, r := range existing {
		if strings.EqualFold(r.Hostname, hostname) {
			found = true
			if r.Service == service {
				return nil // already correct
			}
			r.Service = service
		}
		if r.Service == "http_status:404" {
			continue // re-added by putIngressRules
		}
		rules = append(rules, zero_trust.TunnelCloudflaredConfigurationUpdateParamsConfigIngress{
			Hostname: cloudflare.F(r.Hostname),
			Service:  cloudflare.F(r.Service),
		})
	}
	if !found {
		rules = append(rules, zero_trust.TunnelCloudflaredConfigurationUpdateParamsConfigIngress{
			Hostname: cloudflare.F(hostname),
			Service:  cloudflare.F(service),
		})
	}
	return putIngressRules(ctx, c, tunnelID, rules)
}

func (c *Client) RemoveIngressRule(ctx context.Context, tunnelID, hostname string) error {
	existing, err := c.getIngressRules(ctx, tunnelID)
	if err != nil {
		if isNotFound(err) {
			return nil
		}
		return err
	}
	rules := make([]zero_trust.TunnelCloudflaredConfigurationUpdateParamsConfigIngress, 0, len(existing))
	for _, r := range existing {
		if r.Service == "http_status:404" {
			continue
		}
		if strings.EqualFold(r.Hostname, hostname) {
			continue
		}
		rules = append(rules, zero_trust.TunnelCloudflaredConfigurationUpdateParamsConfigIngress{
			Hostname: cloudflare.F(r.Hostname),
			Service:  cloudflare.F(r.Service),
		})
	}
	return putIngressRules(ctx, c, tunnelID, rules)
}
