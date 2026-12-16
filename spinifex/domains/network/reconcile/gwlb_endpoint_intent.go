package reconcile

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/netip"
	"strings"

	ec2vpc "github.com/mulgadc/spinifex/spinifex/domains/ec2/vpc"
	ec2vpcendpoint "github.com/mulgadc/spinifex/spinifex/domains/ec2/vpcendpoint"
	svc "github.com/mulgadc/spinifex/spinifex/domains/ec2/vpcendpointservice"
	networkids "github.com/mulgadc/spinifex/spinifex/domains/network/identifiers"
	"github.com/mulgadc/spinifex/spinifex/domains/network/topology"
	"github.com/mulgadc/spinifex/spinifex/foundation/state/kvstore"
	"github.com/nats-io/nats.go/jetstream"
)

// TrunkIntent is a gateway load balancer node's trunk port, which exists
// while an endpoint is bound to it.
type TrunkIntent struct {
	LBID     string
	SubnetID string
	MAC      string
}

// GWLBEndpointIntent is one endpoint interface bound, as a child port, to the
// trunk of the node that serves it.
type GWLBEndpointIntent struct {
	EndpointID   string
	ConnectionID string
	ENIID        string
	VPCID        string
	SubnetID     string
	MAC          string
	IP           netip.Addr
	LBID         string
	VLAN         int
	// Available is set when the connection carries traffic, which routes need.
	Available bool
}

// loadGWLBEndpoints binds each endpoint whose connection the provider has
// accepted. The interface must carry the connection's attachment, so a
// reused interface or tag cannot carry another connection's traffic.
func loadGWLBEndpoints(ctx context.Context, js jetstream.JetStream, localVPCs map[string]struct{}, subnets map[string]topology.SubnetSpec,
	trunks map[string]TrunkIntent, out map[string]GWLBEndpointIntent, skips *skipLog) error {
	endpoints, err := js.KeyValue(ctx, ec2vpcendpoint.KVBucketVpcEndpoints)
	if errors.Is(err, jetstream.ErrBucketNotFound) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("open %s: %w", ec2vpcendpoint.KVBucketVpcEndpoints, err)
	}
	conns, err := js.KeyValue(ctx, svc.KVBucketEndpointServices)
	if errors.Is(err, jetstream.ErrBucketNotFound) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("open %s: %w", svc.KVBucketEndpointServices, err)
	}
	enis, err := js.KeyValue(ctx, ec2vpc.KVBucketENIs)
	if err != nil {
		return fmt.Errorf("open %s: %w", ec2vpc.KVBucketENIs, err)
	}
	keys, err := endpoints.Keys(ctx)
	if errors.Is(err, jetstream.ErrNoKeysFound) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("list endpoint keys: %w", err)
	}
	for _, key := range keys {
		// Endpoint records are <account>.<vpce-id>; other keys are claims and tokens.
		if keyIsVersion(key) || strings.Count(key, ".") != 1 {
			continue
		}
		var rec ec2vpcendpoint.EndpointRecord
		if ok, err := readJSON(ctx, endpoints, key, &rec, skips); err != nil {
			return err
		} else if !ok {
			continue
		}
		if rec.Type != ec2vpcendpoint.TypeGatewayLoadBalancer || rec.State != ec2vpcendpoint.StateAvailable ||
			rec.NetworkInterfaceID == "" || foreign(localVPCs, rec.VpcID) {
			continue
		}
		var conn svc.ConnectionRecord
		if ok, err := readJSON(ctx, conns, "conn."+rec.ServiceID+"."+rec.ID, &conn, skips); err != nil {
			return err
		} else if !ok || !bindable(&rec, &conn) {
			continue
		}
		var eni ec2vpc.ENIRecord
		if ok, err := readJSON(ctx, enis, kvstore.AccountKey(rec.AccountID, rec.NetworkInterfaceID), &eni, skips); err != nil {
			return err
		} else if !ok {
			continue
		}
		if eni.AttachmentId != ec2vpcendpoint.AttachmentID(conn.ConnectionID) || eni.VpcId != rec.VpcID || eni.SubnetId != rec.SubnetID {
			slog.Warn("reconcile/intent: endpoint interface does not carry its connection; not bound",
				"vpcEndpointId", rec.ID, "eniId", eni.NetworkInterfaceId)
			continue
		}
		ip, err := netip.ParseAddr(eni.PrivateIpAddress)
		if _, macErr := net.ParseMAC(eni.MacAddress); err != nil || macErr != nil {
			skips.add(key)
			continue
		}
		if _, ok := subnets[rec.SubnetID]; !ok {
			continue
		}
		if _, ok := subnets[conn.LoadBalancerSubnet]; !ok {
			continue
		}
		lbID := conn.GatewayLoadBalancerArns[0][strings.LastIndex(conn.GatewayLoadBalancerArns[0], "/")+1:]
		trunks[lbID] = TrunkIntent{LBID: lbID, SubnetID: conn.LoadBalancerSubnet, MAC: networkids.TrunkMAC(lbID)}
		out[rec.ID] = GWLBEndpointIntent{
			EndpointID: rec.ID, ConnectionID: conn.ConnectionID, ENIID: eni.NetworkInterfaceId,
			VPCID: rec.VpcID, SubnetID: rec.SubnetID, MAC: eni.MacAddress, IP: ip,
			LBID: lbID, VLAN: conn.VLAN, Available: conn.State == svc.ConnectionAvailable,
		}
	}
	return nil
}

// bindable reports a connection the provider accepted for this endpoint, on a node.
func bindable(rec *ec2vpcendpoint.EndpointRecord, c *svc.ConnectionRecord) bool {
	if c.State != svc.ConnectionPending && c.State != svc.ConnectionAvailable {
		return false
	}
	return c.ConnectionID == rec.ConnectionID && c.EndpointOwner == rec.AccountID &&
		c.NetworkInterfaceID == rec.NetworkInterfaceID && c.VLAN > 0 && c.VLAN <= 4094 &&
		c.LoadBalancerSubnet != "" && len(c.GatewayLoadBalancerArns) == 1
}

// readJSON decodes key into v. An absent key is (false, nil); a record that
// does not decode makes intent incomplete, so its port is not removed.
func readJSON(ctx context.Context, kv jetstream.KeyValue, key string, v any, skips *skipLog) (bool, error) {
	entry, err := kv.Get(ctx, key)
	if errors.Is(err, jetstream.ErrKeyNotFound) || errors.Is(err, jetstream.ErrInvalidKey) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("read %s: %w", key, err)
	}
	if err := json.Unmarshal(entry.Value(), v); err != nil {
		slog.Debug("reconcile/intent: record does not decode", "key", key, "err", err)
		skips.add(key)
		return false, nil
	}
	return true, nil
}
