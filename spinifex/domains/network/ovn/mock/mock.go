// Package mock provides an in-memory implementation of ovn.Client for tests.
package mock

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"sync"

	"github.com/mulgadc/spinifex/spinifex/domains/network/ovn"
	"github.com/mulgadc/spinifex/spinifex/domains/network/ovn/nbdb"
	awsidentifiers "github.com/mulgadc/spinifex/spinifex/foundation/aws/identifiers"
)

// Client implements ovn.Client with in-memory storage for testing.
type Client struct {
	Mu        sync.Mutex
	connected bool

	Switches       map[string]*nbdb.LogicalSwitch
	Ports          map[string]*nbdb.LogicalSwitchPort
	Routers        map[string]*nbdb.LogicalRouter
	RouterPorts    map[string]*nbdb.LogicalRouterPort
	DHCPOpts       map[string]*nbdb.DHCPOptions
	NATs           map[string]*nbdb.NAT                      // keyed by UUID
	StaticRoutes   map[string]*nbdb.LogicalRouterStaticRoute // keyed by UUID
	LRPolicies     map[string]*nbdb.LogicalRouterPolicy      // keyed by UUID
	PortGroups     map[string]*nbdb.PortGroup                // keyed by name
	ACLs           map[string]*nbdb.ACL                      // keyed by UUID
	GatewayChassis map[string]*nbdb.GatewayChassis           // keyed by UUID
	AddressSets    map[string]*nbdb.AddressSet               // keyed by name

	// Call counters so tests can assert idempotent / drift-only write paths.
	UpdateLogicalSwitchPortCalls int
	UpdateLogicalRouterPortCalls int

	SetGatewayChassisCalls            int
	SetGatewayChassisPrioritiesCalls  int
	DeleteGatewayChassisCalls         int
	UpdateGatewayChassisPriorityCalls int

	// AddACLErrAfter, when > 0, makes AddACLs return an error on the Nth
	// (1-indexed) call. Lets tests inject a transient failure mid-flow.
	AddACLErrAfter  int
	AddACLCalls     int
	ClearACLCalls   int
	ReplaceACLCalls int

	// EnsurePeeringLinkErr, when set, fails EnsurePeeringLink with no change.
	EnsurePeeringLinkErr   error
	EnsurePeeringLinkCalls int

	// DeletePeeringLinkErr, when set, fails DeletePeeringLink with no change.
	DeletePeeringLinkErr error

	// EnsureTransitGatewayLinkErr, when set, fails EnsureTransitGatewayLink
	// with no change; the calls count only writes that changed a row.
	EnsureTransitGatewayLinkErr    error
	EnsureTransitGatewayLinkWrites int
	// DeleteTransitGatewayLinkErr, when set, fails DeleteTransitGatewayLink with no change.
	DeleteTransitGatewayLinkErr error

	// SyncInterfaceRouteEntriesErr, when set, fails SyncInterfaceRouteEntries
	// with no change; the writes count only syncs that changed a row.
	SyncInterfaceRouteEntriesErr    error
	SyncInterfaceRouteEntriesWrites int

	// UpdateLogicalRouterPolicyErr, when set, fails UpdateLogicalRouterPolicy with no change.
	UpdateLogicalRouterPolicyErr error
	// DeleteLogicalSwitchPortErr, when set, fails DeleteLogicalSwitchPort with no change.
	DeleteLogicalSwitchPortErr error
}

var _ ovn.Client = (*Client)(nil)

// New creates a new mock Client for testing.
func New() *Client {
	return &Client{
		Switches:       make(map[string]*nbdb.LogicalSwitch),
		Ports:          make(map[string]*nbdb.LogicalSwitchPort),
		Routers:        make(map[string]*nbdb.LogicalRouter),
		RouterPorts:    make(map[string]*nbdb.LogicalRouterPort),
		DHCPOpts:       make(map[string]*nbdb.DHCPOptions),
		NATs:           make(map[string]*nbdb.NAT),
		StaticRoutes:   make(map[string]*nbdb.LogicalRouterStaticRoute),
		LRPolicies:     make(map[string]*nbdb.LogicalRouterPolicy),
		PortGroups:     make(map[string]*nbdb.PortGroup),
		ACLs:           make(map[string]*nbdb.ACL),
		GatewayChassis: make(map[string]*nbdb.GatewayChassis),
		AddressSets:    make(map[string]*nbdb.AddressSet),
	}
}

func (m *Client) Connect(_ context.Context) error {
	m.Mu.Lock()
	defer m.Mu.Unlock()
	m.connected = true
	return nil
}

func (m *Client) Close() {
	m.Mu.Lock()
	defer m.Mu.Unlock()
	m.connected = false
}

func (m *Client) Connected() bool {
	m.Mu.Lock()
	defer m.Mu.Unlock()
	return m.connected
}

// Logical Switch

func (m *Client) CreateLogicalSwitch(_ context.Context, ls *nbdb.LogicalSwitch) error {
	m.Mu.Lock()
	defer m.Mu.Unlock()
	if _, exists := m.Switches[ls.Name]; exists {
		return fmt.Errorf("logical switch %q already exists", ls.Name)
	}
	if ls.UUID == "" {
		ls.UUID = awsidentifiers.GenerateResourceID("ovn")
	}
	stored := *ls
	m.Switches[ls.Name] = &stored
	return nil
}

// EnsureLogicalSwitch mirrors the live client's wait-op semantics under the
// mock's single mutex: concurrent callers see the row on the second arrival.
func (m *Client) EnsureLogicalSwitch(_ context.Context, ls *nbdb.LogicalSwitch) (*nbdb.LogicalSwitch, bool, error) {
	m.Mu.Lock()
	defer m.Mu.Unlock()
	if existing, ok := m.Switches[ls.Name]; ok {
		result := *existing
		return &result, false, nil
	}
	if ls.UUID == "" {
		ls.UUID = awsidentifiers.GenerateResourceID("ovn")
	}
	stored := *ls
	m.Switches[ls.Name] = &stored
	result := stored
	return &result, true, nil
}

func (m *Client) DeleteLogicalSwitch(_ context.Context, name string) error {
	m.Mu.Lock()
	defer m.Mu.Unlock()
	if _, exists := m.Switches[name]; !exists {
		return fmt.Errorf("logical switch %q not found", name)
	}
	delete(m.Switches, name)
	return nil
}

func (m *Client) GetLogicalSwitch(_ context.Context, name string) (*nbdb.LogicalSwitch, error) {
	m.Mu.Lock()
	defer m.Mu.Unlock()
	ls, exists := m.Switches[name]
	if !exists {
		return nil, fmt.Errorf("logical switch %q not found", name)
	}
	result := *ls
	return &result, nil
}

func (m *Client) ListLogicalSwitches(_ context.Context) ([]nbdb.LogicalSwitch, error) {
	m.Mu.Lock()
	defer m.Mu.Unlock()
	result := make([]nbdb.LogicalSwitch, 0, len(m.Switches))
	for _, ls := range m.Switches {
		result = append(result, *ls)
	}
	return result, nil
}

// Logical Switch Port

func (m *Client) CreateLogicalSwitchPort(_ context.Context, switchName string, lsp *nbdb.LogicalSwitchPort) error {
	m.Mu.Lock()
	defer m.Mu.Unlock()
	ls, exists := m.Switches[switchName]
	if !exists {
		return fmt.Errorf("logical switch %q not found", switchName)
	}
	if _, exists := m.Ports[lsp.Name]; exists {
		return fmt.Errorf("logical switch port %q already exists", lsp.Name)
	}
	if lsp.UUID == "" {
		lsp.UUID = awsidentifiers.GenerateResourceID("ovn")
	}
	stored := *lsp
	m.Ports[lsp.Name] = &stored
	ls.Ports = append(ls.Ports, lsp.UUID)
	return nil
}

// CreateLogicalSwitchPortInGroups mirrors the live client's atomic create +
// port-group join: validates all port groups up front so a missing PG leaves
// no LSP behind. SB Address_Set rows are derived by ovn-northd and not
// modelled here.
func (m *Client) CreateLogicalSwitchPortInGroups(_ context.Context, switchName string, lsp *nbdb.LogicalSwitchPort, portGroupNames []string) error {
	m.Mu.Lock()
	defer m.Mu.Unlock()
	ls, exists := m.Switches[switchName]
	if !exists {
		return fmt.Errorf("logical switch %q not found", switchName)
	}
	if _, exists := m.Ports[lsp.Name]; exists {
		return fmt.Errorf("logical switch port %q already exists", lsp.Name)
	}
	for _, pgName := range portGroupNames {
		if _, ok := m.PortGroups[pgName]; !ok {
			return fmt.Errorf("port group %q not found", pgName)
		}
	}
	if lsp.UUID == "" {
		lsp.UUID = awsidentifiers.GenerateResourceID("ovn")
	}
	stored := *lsp
	m.Ports[lsp.Name] = &stored
	ls.Ports = append(ls.Ports, lsp.UUID)
	for _, pgName := range portGroupNames {
		pg := m.PortGroups[pgName]
		if !slices.Contains(pg.Ports, lsp.UUID) {
			pg.Ports = append(pg.Ports, lsp.UUID)
		}
	}
	return nil
}

func (m *Client) DeleteLogicalSwitchPort(_ context.Context, switchName string, portName string) error {
	m.Mu.Lock()
	defer m.Mu.Unlock()
	if m.DeleteLogicalSwitchPortErr != nil {
		return m.DeleteLogicalSwitchPortErr
	}
	port, exists := m.Ports[portName]
	if !exists {
		return fmt.Errorf("logical switch port %q not found", portName)
	}
	ls, exists := m.Switches[switchName]
	if !exists {
		return fmt.Errorf("logical switch %q not found", switchName)
	}
	// Mirror libovsdb's reference-integrity rejection: an LSP still in any
	// port group's Ports set cannot be deleted.
	for pgName, pg := range m.PortGroups {
		if slices.Contains(pg.Ports, port.UUID) {
			return fmt.Errorf("logical switch port %q still in port group %q", portName, pgName)
		}
	}
	for i, uuid := range ls.Ports {
		if uuid == port.UUID {
			ls.Ports = append(ls.Ports[:i], ls.Ports[i+1:]...)
			break
		}
	}
	delete(m.Ports, portName)
	return nil
}

func (m *Client) GetLogicalSwitchPort(_ context.Context, name string) (*nbdb.LogicalSwitchPort, error) {
	m.Mu.Lock()
	defer m.Mu.Unlock()
	lsp, exists := m.Ports[name]
	if !exists {
		return nil, fmt.Errorf("logical switch port %q not found", name)
	}
	result := *lsp
	return &result, nil
}

func (m *Client) ListLogicalSwitchPorts(_ context.Context) ([]nbdb.LogicalSwitchPort, error) {
	m.Mu.Lock()
	defer m.Mu.Unlock()
	result := make([]nbdb.LogicalSwitchPort, 0, len(m.Ports))
	for _, lsp := range m.Ports {
		result = append(result, *lsp)
	}
	return result, nil
}

func (m *Client) UpdateLogicalSwitchPort(_ context.Context, lsp *nbdb.LogicalSwitchPort) error {
	m.Mu.Lock()
	defer m.Mu.Unlock()
	if _, exists := m.Ports[lsp.Name]; !exists {
		return fmt.Errorf("logical switch port %q not found", lsp.Name)
	}
	stored := *lsp
	m.Ports[lsp.Name] = &stored
	m.UpdateLogicalSwitchPortCalls++
	return nil
}

// Logical Router

func (m *Client) CreateLogicalRouter(_ context.Context, lr *nbdb.LogicalRouter) error {
	m.Mu.Lock()
	defer m.Mu.Unlock()
	if _, exists := m.Routers[lr.Name]; exists {
		return fmt.Errorf("logical router %q already exists", lr.Name)
	}
	if lr.UUID == "" {
		lr.UUID = awsidentifiers.GenerateResourceID("ovn")
	}
	stored := *lr
	m.Routers[lr.Name] = &stored
	return nil
}

// EnsureLogicalRouter mirrors the live client's wait-op semantics under the
// mock's single mutex.
func (m *Client) EnsureLogicalRouter(_ context.Context, lr *nbdb.LogicalRouter) (*nbdb.LogicalRouter, bool, error) {
	m.Mu.Lock()
	defer m.Mu.Unlock()
	if existing, ok := m.Routers[lr.Name]; ok {
		result := *existing
		return &result, false, nil
	}
	if lr.UUID == "" {
		lr.UUID = awsidentifiers.GenerateResourceID("ovn")
	}
	stored := *lr
	m.Routers[lr.Name] = &stored
	result := stored
	return &result, true, nil
}

func (m *Client) DeleteLogicalRouter(_ context.Context, name string) error {
	m.Mu.Lock()
	defer m.Mu.Unlock()
	if _, exists := m.Routers[name]; !exists {
		return fmt.Errorf("logical router %q not found", name)
	}
	delete(m.Routers, name)
	return nil
}

func (m *Client) GetLogicalRouter(_ context.Context, name string) (*nbdb.LogicalRouter, error) {
	m.Mu.Lock()
	defer m.Mu.Unlock()
	lr, exists := m.Routers[name]
	if !exists {
		return nil, fmt.Errorf("%w: %q", ovn.ErrLogicalRouterNotFound, name)
	}
	result := *lr
	return &result, nil
}

func (m *Client) ListLogicalRouters(_ context.Context) ([]nbdb.LogicalRouter, error) {
	m.Mu.Lock()
	defer m.Mu.Unlock()
	result := make([]nbdb.LogicalRouter, 0, len(m.Routers))
	for _, lr := range m.Routers {
		result = append(result, *lr)
	}
	return result, nil
}

func (m *Client) UpdateLogicalRouterExternalIDs(_ context.Context, name string, externalIDs map[string]string) error {
	m.Mu.Lock()
	defer m.Mu.Unlock()
	lr, ok := m.Routers[name]
	if !ok {
		return fmt.Errorf("logical router %q not found", name)
	}
	lr.ExternalIDs = make(map[string]string, len(externalIDs))
	maps.Copy(lr.ExternalIDs, externalIDs)
	return nil
}

// Logical Router Port

func (m *Client) CreateLogicalRouterPort(_ context.Context, routerName string, lrp *nbdb.LogicalRouterPort) error {
	m.Mu.Lock()
	defer m.Mu.Unlock()
	lr, exists := m.Routers[routerName]
	if !exists {
		return fmt.Errorf("logical router %q not found", routerName)
	}
	if _, exists := m.RouterPorts[lrp.Name]; exists {
		return fmt.Errorf("logical router port %q already exists", lrp.Name)
	}
	if lrp.UUID == "" {
		lrp.UUID = awsidentifiers.GenerateResourceID("ovn")
	}
	stored := *lrp
	m.RouterPorts[lrp.Name] = &stored
	lr.Ports = append(lr.Ports, lrp.UUID)
	return nil
}

func (m *Client) DeleteLogicalRouterPort(_ context.Context, routerName string, portName string) error {
	m.Mu.Lock()
	defer m.Mu.Unlock()
	port, exists := m.RouterPorts[portName]
	if !exists {
		return fmt.Errorf("logical router port %q not found", portName)
	}
	lr, exists := m.Routers[routerName]
	if !exists {
		return fmt.Errorf("logical router %q not found", routerName)
	}
	for i, uuid := range lr.Ports {
		if uuid == port.UUID {
			lr.Ports = append(lr.Ports[:i], lr.Ports[i+1:]...)
			break
		}
	}
	delete(m.RouterPorts, portName)
	return nil
}

func (m *Client) GetLogicalRouterPort(_ context.Context, name string) (*nbdb.LogicalRouterPort, error) {
	m.Mu.Lock()
	defer m.Mu.Unlock()
	lrp, exists := m.RouterPorts[name]
	if !exists {
		return nil, fmt.Errorf("logical router port %q not found", name)
	}
	result := *lrp
	return &result, nil
}

func (m *Client) UpdateLogicalRouterPort(_ context.Context, lrp *nbdb.LogicalRouterPort) error {
	m.Mu.Lock()
	defer m.Mu.Unlock()
	if _, exists := m.RouterPorts[lrp.Name]; !exists {
		return fmt.Errorf("logical router port %q not found", lrp.Name)
	}
	stored := *lrp
	m.RouterPorts[lrp.Name] = &stored
	m.UpdateLogicalRouterPortCalls++
	return nil
}

// DHCP Options

func (m *Client) CreateDHCPOptions(_ context.Context, opts *nbdb.DHCPOptions) (string, error) {
	m.Mu.Lock()
	defer m.Mu.Unlock()
	if opts.UUID == "" {
		opts.UUID = awsidentifiers.GenerateResourceID("dhcp")
	}
	stored := *opts
	m.DHCPOpts[opts.UUID] = &stored
	return opts.UUID, nil
}

func (m *Client) UpdateDHCPOptionsOptions(_ context.Context, uuid string, options map[string]string) error {
	m.Mu.Lock()
	defer m.Mu.Unlock()
	stored, exists := m.DHCPOpts[uuid]
	if !exists {
		return fmt.Errorf("DHCP options %q not found", uuid)
	}
	stored.Options = options
	return nil
}

func (m *Client) DeleteDHCPOptions(_ context.Context, uuid string) error {
	m.Mu.Lock()
	defer m.Mu.Unlock()
	if _, exists := m.DHCPOpts[uuid]; !exists {
		return fmt.Errorf("DHCP options %q not found", uuid)
	}
	delete(m.DHCPOpts, uuid)
	return nil
}

func (m *Client) FindDHCPOptionsByExternalID(_ context.Context, key, value string) (*nbdb.DHCPOptions, error) {
	m.Mu.Lock()
	defer m.Mu.Unlock()
	for _, opts := range m.DHCPOpts {
		if opts.ExternalIDs[key] == value {
			result := *opts
			return &result, nil
		}
	}
	return nil, fmt.Errorf("DHCP options with external_id %s=%s not found", key, value)
}

func (m *Client) ListDHCPOptions(_ context.Context) ([]nbdb.DHCPOptions, error) {
	m.Mu.Lock()
	defer m.Mu.Unlock()
	result := make([]nbdb.DHCPOptions, 0, len(m.DHCPOpts))
	for _, opts := range m.DHCPOpts {
		result = append(result, *opts)
	}
	return result, nil
}

// NAT

func (m *Client) AddNAT(_ context.Context, routerName string, nat *nbdb.NAT) error {
	m.Mu.Lock()
	defer m.Mu.Unlock()
	lr, exists := m.Routers[routerName]
	if !exists {
		return fmt.Errorf("logical router %q not found", routerName)
	}
	if nat.UUID == "" {
		nat.UUID = awsidentifiers.GenerateResourceID("nat")
	}
	stored := *nat
	m.NATs[nat.UUID] = &stored
	lr.Nat = append(lr.Nat, nat.UUID)
	return nil
}

func (m *Client) DeleteNAT(_ context.Context, routerName string, natType, logicalIP string) error {
	m.Mu.Lock()
	defer m.Mu.Unlock()
	lr, exists := m.Routers[routerName]
	if !exists {
		return fmt.Errorf("logical router %q not found", routerName)
	}
	var foundUUIDs []string
	for _, uuid := range lr.Nat {
		n, ok := m.NATs[uuid]
		if !ok {
			continue
		}
		if n.Type == natType && n.LogicalIP == logicalIP {
			foundUUIDs = append(foundUUIDs, uuid)
		}
	}
	if len(foundUUIDs) == 0 {
		return fmt.Errorf("NAT %s %s on %s: %w", natType, logicalIP, routerName, ovn.ErrNATNotFound)
	}
	stale := make(map[string]struct{}, len(foundUUIDs))
	for _, u := range foundUUIDs {
		stale[u] = struct{}{}
	}
	filtered := lr.Nat[:0]
	for _, uuid := range lr.Nat {
		if _, drop := stale[uuid]; drop {
			continue
		}
		filtered = append(filtered, uuid)
	}
	lr.Nat = filtered
	for _, u := range foundUUIDs {
		delete(m.NATs, u)
	}
	return nil
}

func (m *Client) DeleteNATByExternalIP(_ context.Context, routerName string, natType, externalIP string) error {
	m.Mu.Lock()
	defer m.Mu.Unlock()
	lr, exists := m.Routers[routerName]
	if !exists {
		return fmt.Errorf("logical router %q not found", routerName)
	}
	var foundUUIDs []string
	for _, uuid := range lr.Nat {
		n, ok := m.NATs[uuid]
		if !ok {
			continue
		}
		if n.Type == natType && n.ExternalIP == externalIP {
			foundUUIDs = append(foundUUIDs, uuid)
		}
	}
	if len(foundUUIDs) == 0 {
		return fmt.Errorf("NAT %s external_ip=%s on %s: %w", natType, externalIP, routerName, ovn.ErrNATNotFound)
	}
	stale := make(map[string]struct{}, len(foundUUIDs))
	for _, u := range foundUUIDs {
		stale[u] = struct{}{}
	}
	filtered := lr.Nat[:0]
	for _, uuid := range lr.Nat {
		if _, drop := stale[uuid]; drop {
			continue
		}
		filtered = append(filtered, uuid)
	}
	lr.Nat = filtered
	for _, u := range foundUUIDs {
		delete(m.NATs, u)
	}
	return nil
}

func (m *Client) DeleteAllNATsByExternalIP(_ context.Context, natType, externalIP string) (int, error) {
	m.Mu.Lock()
	defer m.Mu.Unlock()

	var foundUUIDs []string
	for uuid, n := range m.NATs {
		if n.Type == natType && n.ExternalIP == externalIP {
			foundUUIDs = append(foundUUIDs, uuid)
		}
	}
	if len(foundUUIDs) == 0 {
		return 0, nil
	}

	uuidSet := make(map[string]struct{}, len(foundUUIDs))
	for _, u := range foundUUIDs {
		uuidSet[u] = struct{}{}
	}
	for _, lr := range m.Routers {
		filtered := lr.Nat[:0]
		for _, uuid := range lr.Nat {
			if _, stale := uuidSet[uuid]; !stale {
				filtered = append(filtered, uuid)
			}
		}
		lr.Nat = filtered
	}

	for _, u := range foundUUIDs {
		delete(m.NATs, u)
	}
	return len(foundUUIDs), nil
}

func (m *Client) ListNATs(_ context.Context) ([]nbdb.NAT, error) {
	m.Mu.Lock()
	defer m.Mu.Unlock()
	result := make([]nbdb.NAT, 0, len(m.NATs))
	for _, n := range m.NATs {
		result = append(result, *n)
	}
	return result, nil
}

func (m *Client) FindNATByExternalIP(_ context.Context, natType, externalIP string) (*nbdb.NAT, error) {
	m.Mu.Lock()
	defer m.Mu.Unlock()
	for _, n := range m.NATs {
		if n.Type == natType && n.ExternalIP == externalIP {
			return n, nil
		}
	}
	return nil, nil
}

func (m *Client) FindNATByLogicalIP(_ context.Context, routerName, natType, logicalIP string) (*nbdb.NAT, error) {
	m.Mu.Lock()
	defer m.Mu.Unlock()
	lr, exists := m.Routers[routerName]
	if !exists {
		return nil, fmt.Errorf("logical router %q not found", routerName)
	}
	for _, uuid := range lr.Nat {
		n, ok := m.NATs[uuid]
		if !ok {
			continue
		}
		if n.Type == natType && n.LogicalIP == logicalIP {
			return n, nil
		}
	}
	return nil, nil
}

// SetNATExemptedExtIPs updates exempted_ext_ips in place on the matching NAT row.
func (m *Client) SetNATExemptedExtIPs(_ context.Context, routerName, natType, logicalIP string, addressSetUUID *string) error {
	m.Mu.Lock()
	defer m.Mu.Unlock()
	lr, exists := m.Routers[routerName]
	if !exists {
		return fmt.Errorf("logical router %q not found", routerName)
	}
	for _, uuid := range lr.Nat {
		n, ok := m.NATs[uuid]
		if !ok {
			continue
		}
		if n.Type == natType && n.LogicalIP == logicalIP {
			n.ExemptedExtIPs = addressSetUUID
			return nil
		}
	}
	return fmt.Errorf("NAT %s %s on %s: %w", natType, logicalIP, routerName, ovn.ErrNATNotFound)
}

// Static Routes

func (m *Client) AddStaticRoute(_ context.Context, routerName string, route *nbdb.LogicalRouterStaticRoute) error {
	m.Mu.Lock()
	defer m.Mu.Unlock()
	lr, exists := m.Routers[routerName]
	if !exists {
		return fmt.Errorf("logical router %q not found", routerName)
	}
	if route.UUID == "" {
		route.UUID = awsidentifiers.GenerateResourceID("route")
	}
	stored := *route
	m.StaticRoutes[route.UUID] = &stored
	lr.StaticRoutes = append(lr.StaticRoutes, route.UUID)
	return nil
}

func (m *Client) FindStaticRoute(_ context.Context, routerName, ipPrefix string) (*nbdb.LogicalRouterStaticRoute, error) {
	m.Mu.Lock()
	defer m.Mu.Unlock()
	lr, exists := m.Routers[routerName]
	if !exists {
		return nil, fmt.Errorf("logical router %q not found", routerName)
	}
	for _, uuid := range lr.StaticRoutes {
		r, ok := m.StaticRoutes[uuid]
		if !ok {
			continue
		}
		if r.IPPrefix == ipPrefix {
			result := *r
			return &result, nil
		}
	}
	return nil, nil
}

func (m *Client) ListStaticRoutes(_ context.Context, routerName string) ([]nbdb.LogicalRouterStaticRoute, error) {
	m.Mu.Lock()
	defer m.Mu.Unlock()
	lr, exists := m.Routers[routerName]
	if !exists {
		return nil, fmt.Errorf("logical router %q not found", routerName)
	}
	var out []nbdb.LogicalRouterStaticRoute
	for _, uuid := range lr.StaticRoutes {
		if r, ok := m.StaticRoutes[uuid]; ok {
			out = append(out, *r)
		}
	}
	return out, nil
}

func (m *Client) DeleteStaticRoute(_ context.Context, routerName string, ipPrefix string) error {
	m.Mu.Lock()
	defer m.Mu.Unlock()
	lr, exists := m.Routers[routerName]
	if !exists {
		return fmt.Errorf("logical router %q not found", routerName)
	}
	// Scope the prefix match to this router's rows — every VPC router carries
	// 0.0.0.0/0, so an unscoped match can grab another router's route.
	var foundUUID string
	for _, uuid := range lr.StaticRoutes {
		if r, ok := m.StaticRoutes[uuid]; ok && r.IPPrefix == ipPrefix {
			foundUUID = uuid
			break
		}
	}
	if foundUUID == "" {
		return fmt.Errorf("static route %s not found", ipPrefix)
	}
	for i, uuid := range lr.StaticRoutes {
		if uuid == foundUUID {
			lr.StaticRoutes = append(lr.StaticRoutes[:i], lr.StaticRoutes[i+1:]...)
			break
		}
	}
	delete(m.StaticRoutes, foundUUID)
	return nil
}

// Logical Router Policies

func (m *Client) AddLogicalRouterPolicy(_ context.Context, routerName string, policy *nbdb.LogicalRouterPolicy) error {
	m.Mu.Lock()
	defer m.Mu.Unlock()
	lr, exists := m.Routers[routerName]
	if !exists {
		return fmt.Errorf("logical router %q not found", routerName)
	}
	if policy.UUID == "" {
		policy.UUID = awsidentifiers.GenerateResourceID("lrp")
	}
	stored := *policy
	m.LRPolicies[policy.UUID] = &stored
	lr.Policies = append(lr.Policies, policy.UUID)
	return nil
}

func (m *Client) FindLogicalRouterPolicy(_ context.Context, routerName string, priority int, match string) (*nbdb.LogicalRouterPolicy, error) {
	m.Mu.Lock()
	defer m.Mu.Unlock()
	lr, exists := m.Routers[routerName]
	if !exists {
		return nil, fmt.Errorf("logical router %q not found", routerName)
	}
	for _, uuid := range lr.Policies {
		p, ok := m.LRPolicies[uuid]
		if !ok {
			continue
		}
		if p.Priority == priority && p.Match == match {
			result := *p
			return &result, nil
		}
	}
	return nil, nil
}

func (m *Client) ListLogicalRouterPolicies(_ context.Context, routerName string) ([]nbdb.LogicalRouterPolicy, error) {
	m.Mu.Lock()
	defer m.Mu.Unlock()
	lr, exists := m.Routers[routerName]
	if !exists {
		return nil, fmt.Errorf("%w: %q", ovn.ErrLogicalRouterNotFound, routerName)
	}
	out := make([]nbdb.LogicalRouterPolicy, 0, len(lr.Policies))
	for _, uuid := range lr.Policies {
		if p, ok := m.LRPolicies[uuid]; ok {
			out = append(out, *p)
		}
	}
	return out, nil
}

func (m *Client) UpdateLogicalRouterPolicy(_ context.Context, routerName string, policy *nbdb.LogicalRouterPolicy) error {
	m.Mu.Lock()
	defer m.Mu.Unlock()
	if m.UpdateLogicalRouterPolicyErr != nil {
		return m.UpdateLogicalRouterPolicyErr
	}
	lr, exists := m.Routers[routerName]
	if !exists {
		return fmt.Errorf("logical router %q not found", routerName)
	}
	for _, uuid := range lr.Policies {
		p, ok := m.LRPolicies[uuid]
		if ok && p.Priority == policy.Priority && p.Match == policy.Match {
			p.Action, p.Nexthop, p.Nexthops = policy.Action, policy.Nexthop, policy.Nexthops
			p.Options, p.ExternalIDs = maps.Clone(policy.Options), maps.Clone(policy.ExternalIDs)
			return nil
		}
	}
	return fmt.Errorf("LR policy %d %q not found on %s", policy.Priority, policy.Match, routerName)
}

func (m *Client) DeleteLogicalRouterPolicy(_ context.Context, routerName string, priority int, match string) error {
	m.Mu.Lock()
	defer m.Mu.Unlock()
	lr, exists := m.Routers[routerName]
	if !exists {
		return fmt.Errorf("logical router %q not found", routerName)
	}
	var foundUUID string
	for _, uuid := range lr.Policies {
		p, ok := m.LRPolicies[uuid]
		if !ok {
			continue
		}
		if p.Priority == priority && p.Match == match {
			foundUUID = uuid
			break
		}
	}
	if foundUUID == "" {
		return nil
	}
	for i, uuid := range lr.Policies {
		if uuid == foundUUID {
			lr.Policies = append(lr.Policies[:i], lr.Policies[i+1:]...)
			break
		}
	}
	delete(m.LRPolicies, foundUUID)
	return nil
}

// Port Groups

func (m *Client) CreatePortGroup(_ context.Context, name string, ports []string) error {
	m.Mu.Lock()
	defer m.Mu.Unlock()
	if _, exists := m.PortGroups[name]; exists {
		return fmt.Errorf("port group %q already exists", name)
	}
	pg := &nbdb.PortGroup{
		UUID:  awsidentifiers.GenerateResourceID("pg"),
		Name:  name,
		Ports: ports,
	}
	m.PortGroups[name] = pg
	return nil
}

// EnsurePortGroup mirrors the live client's wait-op semantics.
func (m *Client) EnsurePortGroup(_ context.Context, name string, ports []string) (*nbdb.PortGroup, bool, error) {
	m.Mu.Lock()
	defer m.Mu.Unlock()
	if existing, ok := m.PortGroups[name]; ok {
		result := *existing
		return &result, false, nil
	}
	pg := &nbdb.PortGroup{
		UUID:  awsidentifiers.GenerateResourceID("pg"),
		Name:  name,
		Ports: ports,
	}
	m.PortGroups[name] = pg
	result := *pg
	return &result, true, nil
}

func (m *Client) DeletePortGroup(_ context.Context, name string) error {
	m.Mu.Lock()
	defer m.Mu.Unlock()
	pg, exists := m.PortGroups[name]
	if !exists {
		return fmt.Errorf("port group %q not found", name)
	}
	// Mirror libovsdb: PG with referenced ACL rows cannot be deleted; live
	// `Where(pg).Delete()` would leak the ACLs. Force ClearACLs first.
	if len(pg.ACLs) > 0 {
		return fmt.Errorf("port group %q has %d ACLs still attached; clear ACLs before delete", name, len(pg.ACLs))
	}
	delete(m.PortGroups, name)
	return nil
}

// UpdatePortGroupMemberships applies all add/remove PG joins for one LSP.
func (m *Client) UpdatePortGroupMemberships(_ context.Context, lspName string, addPGs, removePGs []string) error {
	m.Mu.Lock()
	defer m.Mu.Unlock()
	lsp, exists := m.Ports[lspName]
	if !exists {
		return fmt.Errorf("logical switch port %q not found", lspName)
	}
	for _, pgName := range addPGs {
		pg, exists := m.PortGroups[pgName]
		if !exists {
			return fmt.Errorf("port group %q not found", pgName)
		}
		if !slices.Contains(pg.Ports, lsp.UUID) {
			pg.Ports = append(pg.Ports, lsp.UUID)
		}
	}
	for _, pgName := range removePGs {
		pg, exists := m.PortGroups[pgName]
		if !exists {
			return fmt.Errorf("port group %q not found", pgName)
		}
		for i, u := range pg.Ports {
			if u == lsp.UUID {
				pg.Ports = append(pg.Ports[:i], pg.Ports[i+1:]...)
				break
			}
		}
	}
	return nil
}

// ListPortGroupsForPort returns names of PGs containing the LSP's UUID.
// Empty slice (not error) when no memberships.
func (m *Client) ListPortGroupsForPort(_ context.Context, lspName string) ([]string, error) {
	m.Mu.Lock()
	defer m.Mu.Unlock()
	lsp, exists := m.Ports[lspName]
	if !exists {
		return nil, fmt.Errorf("logical switch port %q not found", lspName)
	}
	names := make([]string, 0)
	for name, pg := range m.PortGroups {
		if slices.Contains(pg.Ports, lsp.UUID) {
			names = append(names, name)
		}
	}
	return names, nil
}

// GetPortGroup returns the port group, or ovn.ErrPortGroupNotFound.
func (m *Client) GetPortGroup(_ context.Context, name string) (*nbdb.PortGroup, error) {
	m.Mu.Lock()
	defer m.Mu.Unlock()
	pg, exists := m.PortGroups[name]
	if !exists {
		return nil, fmt.Errorf("%w: %q", ovn.ErrPortGroupNotFound, name)
	}
	return pg, nil
}

// ListPortGroups returns a snapshot of every port group.
func (m *Client) ListPortGroups(_ context.Context) ([]nbdb.PortGroup, error) {
	m.Mu.Lock()
	defer m.Mu.Unlock()
	out := make([]nbdb.PortGroup, 0, len(m.PortGroups))
	for _, pg := range m.PortGroups {
		out = append(out, *pg)
	}
	return out, nil
}

// EnsureAddressSet mirrors the live client's wait-op semantics: creates the
// named set or converges the addresses on the existing row.
func (m *Client) EnsureAddressSet(_ context.Context, name string, addresses []string) (string, error) {
	m.Mu.Lock()
	defer m.Mu.Unlock()
	if existing, ok := m.AddressSets[name]; ok {
		existing.Addresses = slices.Clone(addresses)
		return existing.UUID, nil
	}
	as := &nbdb.AddressSet{
		UUID:      awsidentifiers.GenerateResourceID("as"),
		Name:      name,
		Addresses: slices.Clone(addresses),
	}
	m.AddressSets[name] = as
	return as.UUID, nil
}

// CreateAddressSetIfAbsent inserts the named set empty, leaving an existing
// set's addresses alone.
func (m *Client) CreateAddressSetIfAbsent(_ context.Context, name string) (string, error) {
	m.Mu.Lock()
	defer m.Mu.Unlock()
	if existing, ok := m.AddressSets[name]; ok {
		return existing.UUID, nil
	}
	as := &nbdb.AddressSet{UUID: awsidentifiers.GenerateResourceID("as"), Name: name, Addresses: []string{}}
	m.AddressSets[name] = as
	return as.UUID, nil
}

// GetAddressSet returns the address set, or ovn.ErrAddressSetNotFound.
func (m *Client) GetAddressSet(_ context.Context, name string) (*nbdb.AddressSet, error) {
	m.Mu.Lock()
	defer m.Mu.Unlock()
	as, exists := m.AddressSets[name]
	if !exists {
		return nil, fmt.Errorf("%w: %q", ovn.ErrAddressSetNotFound, name)
	}
	result := *as
	return &result, nil
}

// ACLs

// ListACLs returns a snapshot of every ACL.
func (m *Client) ListACLs(_ context.Context) ([]nbdb.ACL, error) {
	m.Mu.Lock()
	defer m.Mu.Unlock()
	out := make([]nbdb.ACL, 0, len(m.ACLs))
	for _, a := range m.ACLs {
		out = append(out, *a)
	}
	return out, nil
}

func (m *Client) AddACLs(_ context.Context, portGroupName string, specs []ovn.ACLSpec) error {
	m.Mu.Lock()
	defer m.Mu.Unlock()
	m.AddACLCalls++
	if m.AddACLErrAfter > 0 && m.AddACLCalls == m.AddACLErrAfter {
		return fmt.Errorf("injected AddACLs failure on call %d", m.AddACLCalls)
	}
	pg, exists := m.PortGroups[portGroupName]
	if !exists {
		return fmt.Errorf("port group %q not found", portGroupName)
	}
	for _, spec := range specs {
		acl := &nbdb.ACL{
			UUID:      awsidentifiers.GenerateResourceID("acl"),
			Direction: spec.Direction,
			Priority:  spec.Priority,
			Match:     spec.Match,
			Action:    spec.Action,
			Log:       spec.Log,
		}
		if spec.Name != "" {
			name := spec.Name
			acl.Name = &name
		}
		if spec.Severity != "" {
			severity := spec.Severity
			acl.Severity = &severity
		}
		m.ACLs[acl.UUID] = acl
		pg.ACLs = append(pg.ACLs, acl.UUID)
	}
	return nil
}

func (m *Client) ClearACLs(_ context.Context, portGroupName string) error {
	m.Mu.Lock()
	defer m.Mu.Unlock()
	m.ClearACLCalls++
	pg, exists := m.PortGroups[portGroupName]
	if !exists {
		return fmt.Errorf("port group %q not found", portGroupName)
	}
	for _, aclUUID := range pg.ACLs {
		delete(m.ACLs, aclUUID)
	}
	pg.ACLs = nil
	return nil
}

// aclSetUnchangedLocked reports whether pg's current ACL rows are the same
// multiset as specs. Caller holds m.Mu.
func (m *Client) aclSetUnchangedLocked(pg *nbdb.PortGroup, specs []ovn.ACLSpec) bool {
	if len(pg.ACLs) != len(specs) {
		return false
	}
	rows := make([]nbdb.ACL, 0, len(pg.ACLs))
	for _, aclUUID := range pg.ACLs {
		acl, ok := m.ACLs[aclUUID]
		if !ok {
			return false
		}
		rows = append(rows, *acl)
	}
	return ovn.ACLSetEqual(rows, specs)
}

// ReplaceACLs atomically swaps the port group's ACL set under a single mutex
// hold — semantically equivalent to ClearACLs+AddACLs but with no observable
// mid-flight window where pg.ACLs is empty.
func (m *Client) ReplaceACLs(_ context.Context, portGroupName string, specs []ovn.ACLSpec) error {
	m.Mu.Lock()
	defer m.Mu.Unlock()
	m.ReplaceACLCalls++
	m.AddACLCalls++
	if m.AddACLErrAfter > 0 && m.AddACLCalls == m.AddACLErrAfter {
		return fmt.Errorf("injected ReplaceACLs failure on call %d", m.AddACLCalls)
	}
	pg, exists := m.PortGroups[portGroupName]
	if !exists {
		return fmt.Errorf("port group %q not found", portGroupName)
	}
	// No-op when the current ACL set already matches specs, mirroring LiveClient:
	// unchanged SGs must not churn ACL UUIDs on every reconcile pass.
	if m.aclSetUnchangedLocked(pg, specs) {
		return nil
	}
	for _, aclUUID := range pg.ACLs {
		delete(m.ACLs, aclUUID)
	}
	pg.ACLs = pg.ACLs[:0]
	for _, spec := range specs {
		acl := &nbdb.ACL{
			UUID:      awsidentifiers.GenerateResourceID("acl"),
			Direction: spec.Direction,
			Priority:  spec.Priority,
			Match:     spec.Match,
			Action:    spec.Action,
			Log:       spec.Log,
		}
		if spec.Name != "" {
			name := spec.Name
			acl.Name = &name
		}
		if spec.Severity != "" {
			severity := spec.Severity
			acl.Severity = &severity
		}
		m.ACLs[acl.UUID] = acl
		pg.ACLs = append(pg.ACLs, acl.UUID)
	}
	return nil
}

// ListLogicalRouterPorts returns every LRP across the mock state.
func (m *Client) ListLogicalRouterPorts(_ context.Context) ([]nbdb.LogicalRouterPort, error) {
	m.Mu.Lock()
	defer m.Mu.Unlock()
	result := make([]nbdb.LogicalRouterPort, 0, len(m.RouterPorts))
	for _, lrp := range m.RouterPorts {
		result = append(result, *lrp)
	}
	return result, nil
}

// SetGatewayChassis is the idempotent read-then-decide path mirroring
// LiveClient; counters distinguish create vs. update vs. no-op.
func (m *Client) SetGatewayChassis(_ context.Context, lrpName string, chassisName string, priority int) error {
	m.Mu.Lock()
	defer m.Mu.Unlock()
	lrp, exists := m.RouterPorts[lrpName]
	if !exists {
		return fmt.Errorf("logical router port %q not found", lrpName)
	}
	gcName := lrpName + "-" + chassisName
	for _, gc := range m.GatewayChassis {
		if gc.Name != gcName {
			continue
		}
		if gc.Priority == priority {
			return nil
		}
		gc.Priority = priority
		m.UpdateGatewayChassisPriorityCalls++
		return nil
	}
	gc := &nbdb.GatewayChassis{
		UUID:        awsidentifiers.GenerateResourceID("gc"),
		Name:        gcName,
		ChassisName: chassisName,
		Priority:    priority,
		ExternalIDs: map[string]string{},
		Options:     map[string]string{},
	}
	m.GatewayChassis[gc.UUID] = gc
	lrp.GatewayChassis = append(lrp.GatewayChassis, gc.UUID)
	m.SetGatewayChassisCalls++
	return nil
}

// SetGatewayChassisPriorities applies every priority of one port under one
// lock, as the live client does in one transaction, and counts the call.
func (m *Client) SetGatewayChassisPriorities(_ context.Context, lrpName string, priorities map[string]int) error {
	m.Mu.Lock()
	defer m.Mu.Unlock()
	lrp, exists := m.RouterPorts[lrpName]
	if !exists {
		return fmt.Errorf("logical router port %q not found", lrpName)
	}
	for chassis, priority := range priorities {
		gcName := lrpName + "-" + chassis
		found := false
		for _, gc := range m.GatewayChassis {
			if gc.Name == gcName {
				gc.Priority = priority
				found = true
				break
			}
		}
		if found {
			continue
		}
		gc := &nbdb.GatewayChassis{
			UUID:        awsidentifiers.GenerateResourceID("gc"),
			Name:        gcName,
			ChassisName: chassis,
			Priority:    priority,
			ExternalIDs: map[string]string{},
			Options:     map[string]string{},
		}
		m.GatewayChassis[gc.UUID] = gc
		lrp.GatewayChassis = append(lrp.GatewayChassis, gc.UUID)
	}
	m.SetGatewayChassisPrioritiesCalls++
	return nil
}

func (m *Client) GetGatewayChassisByName(_ context.Context, name string) (*nbdb.GatewayChassis, error) {
	m.Mu.Lock()
	defer m.Mu.Unlock()
	for _, gc := range m.GatewayChassis {
		if gc.Name == name {
			result := *gc
			return &result, nil
		}
	}
	return nil, nil
}

func (m *Client) ListGatewayChassis(_ context.Context) ([]nbdb.GatewayChassis, error) {
	m.Mu.Lock()
	defer m.Mu.Unlock()
	result := make([]nbdb.GatewayChassis, 0, len(m.GatewayChassis))
	for _, gc := range m.GatewayChassis {
		result = append(result, *gc)
	}
	return result, nil
}

func (m *Client) DeleteGatewayChassis(_ context.Context, lrpName string, gcUUID string) error {
	m.Mu.Lock()
	defer m.Mu.Unlock()
	lrp, exists := m.RouterPorts[lrpName]
	if !exists {
		return fmt.Errorf("logical router port %q not found", lrpName)
	}
	if _, ok := m.GatewayChassis[gcUUID]; !ok {
		return fmt.Errorf("gateway_chassis %q not found", gcUUID)
	}
	for i, u := range lrp.GatewayChassis {
		if u == gcUUID {
			lrp.GatewayChassis = append(lrp.GatewayChassis[:i], lrp.GatewayChassis[i+1:]...)
			break
		}
	}
	delete(m.GatewayChassis, gcUUID)
	m.DeleteGatewayChassisCalls++
	return nil
}

// SeedGatewayChassis pre-populates a Gateway_Chassis row, bypassing
// SetGatewayChassis. Used to construct "stale row" scenarios in tests.
func (m *Client) SeedGatewayChassis(lrpName string, gc *nbdb.GatewayChassis) {
	m.Mu.Lock()
	defer m.Mu.Unlock()
	if gc.UUID == "" {
		gc.UUID = awsidentifiers.GenerateResourceID("gc")
	}
	m.GatewayChassis[gc.UUID] = gc
	if lrp, ok := m.RouterPorts[lrpName]; ok {
		lrp.GatewayChassis = append(lrp.GatewayChassis, gc.UUID)
	}
}
