package projection

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	ec2vpc "github.com/mulgadc/spinifex/spinifex/domains/ec2/vpc"
	ec2vpcendpoint "github.com/mulgadc/spinifex/spinifex/domains/ec2/vpcendpoint"
	svc "github.com/mulgadc/spinifex/spinifex/domains/ec2/vpcendpointservice"
	"github.com/mulgadc/spinifex/spinifex/foundation/state/kvstore"
	"github.com/nats-io/nats.go/jetstream"
)

// The KV buckets whose changes alter gateway load balancer endpoint intent.
const (
	GWLBEndpointBucket   = ec2vpcendpoint.KVBucketVpcEndpoints
	GWLBConnectionBucket = svc.KVBucketEndpointServices
)

// GWLBEndpoint is one endpoint interface the provider accepted, as network
// binds it to the trunk of the node that serves it.
type GWLBEndpoint struct {
	EndpointID   string
	AccountID    string
	ConnectionID string
	VPCID        string
	SubnetID     string
	ENIID        string
	MAC          string
	IP           string
	// LoadBalancerArn and LoadBalancerSubnet name the serving node.
	LoadBalancerArn    string
	LoadBalancerSubnet string
	VLAN               int
	// Available is set when the connection carries traffic, which routes need.
	Available bool
}

// GWLBEndpoints is what LoadGWLBEndpoints read.
type GWLBEndpoints struct {
	Bound []GWLBEndpoint
	// Undecodable names records that did not decode; a caller must not
	// remove a port on a read that skipped one.
	Undecodable []string
	// Unbound names endpoints whose interface does not carry the connection.
	Unbound []string
	// Retiring are deleting endpoints whose child port is not yet confirmed gone.
	Retiring []GWLBRetiring
}

// GWLBRetiring is a deleting endpoint that still holds its interface.
type GWLBRetiring struct {
	EndpointID string
	AccountID  string
	VPCID      string
	SubnetID   string
	ENIID      string
}

// LoadGWLBEndpoints reads every gateway load balancer endpoint whose
// connection the provider accepted and whose interface carries it. Missing
// endpoint or service buckets are empty; a missing interface bucket is an error.
func LoadGWLBEndpoints(ctx context.Context, js jetstream.JetStream) (GWLBEndpoints, error) {
	var out GWLBEndpoints
	endpoints, err := js.KeyValue(ctx, GWLBEndpointBucket)
	if errors.Is(err, jetstream.ErrBucketNotFound) {
		return out, nil
	}
	if err != nil {
		return out, fmt.Errorf("open %s: %w", GWLBEndpointBucket, err)
	}
	conns, err := js.KeyValue(ctx, GWLBConnectionBucket)
	if errors.Is(err, jetstream.ErrBucketNotFound) {
		return out, nil
	}
	if err != nil {
		return out, fmt.Errorf("open %s: %w", GWLBConnectionBucket, err)
	}
	enis, err := js.KeyValue(ctx, ec2vpc.KVBucketENIs)
	if err != nil {
		return out, fmt.Errorf("open %s: %w", ec2vpc.KVBucketENIs, err)
	}
	keys, err := endpoints.Keys(ctx)
	if errors.Is(err, jetstream.ErrNoKeysFound) {
		return out, nil
	}
	if err != nil {
		return out, fmt.Errorf("list endpoint keys: %w", err)
	}
	for _, key := range keys {
		// Endpoint records are <account>.<vpce-id>; other keys are claims and tokens.
		if key == kvstore.VersionKey || strings.Count(key, ".") != 1 {
			continue
		}
		var rec ec2vpcendpoint.EndpointRecord
		if ok, err := readRecord(ctx, endpoints, key, &rec, &out.Undecodable); err != nil || !ok {
			if err != nil {
				return out, err
			}
			continue
		}
		if rec.Type != ec2vpcendpoint.TypeGatewayLoadBalancer || rec.NetworkInterfaceID == "" {
			continue
		}
		if rec.State == ec2vpcendpoint.StateDeleting && !rec.PortReleased {
			out.Retiring = append(out.Retiring, GWLBRetiring{
				EndpointID: rec.ID, AccountID: rec.AccountID, VPCID: rec.VpcID, SubnetID: rec.SubnetID, ENIID: rec.NetworkInterfaceID,
			})
		}
		if rec.State != ec2vpcendpoint.StateAvailable {
			continue
		}
		var conn svc.ConnectionRecord
		if ok, err := readRecord(ctx, conns, "conn."+rec.ServiceID+"."+rec.ID, &conn, &out.Undecodable); err != nil {
			return out, err
		} else if !ok || !bindable(&rec, &conn) {
			continue
		}
		var eni ec2vpc.ENIRecord
		if ok, err := readRecord(ctx, enis, kvstore.AccountKey(rec.AccountID, rec.NetworkInterfaceID), &eni, &out.Undecodable); err != nil {
			return out, err
		} else if !ok {
			continue
		}
		if eni.AttachmentId != ec2vpcendpoint.AttachmentID(conn.ConnectionID) || eni.VpcId != rec.VpcID || eni.SubnetId != rec.SubnetID {
			out.Unbound = append(out.Unbound, rec.ID)
			continue
		}
		out.Bound = append(out.Bound, GWLBEndpoint{
			EndpointID: rec.ID, AccountID: rec.AccountID, ConnectionID: conn.ConnectionID,
			VPCID: rec.VpcID, SubnetID: rec.SubnetID, ENIID: eni.NetworkInterfaceId,
			MAC: eni.MacAddress, IP: eni.PrivateIpAddress,
			LoadBalancerArn: conn.GatewayLoadBalancerArns[0], LoadBalancerSubnet: conn.LoadBalancerSubnet,
			VLAN: conn.VLAN, Available: conn.State == svc.ConnectionAvailable,
		})
	}
	return out, nil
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

// readRecord decodes key into v. An absent key is (false, nil); a record that
// does not decode is named in undecodable.
func readRecord(ctx context.Context, kv jetstream.KeyValue, key string, v any, undecodable *[]string) (bool, error) {
	entry, err := kv.Get(ctx, key)
	if errors.Is(err, jetstream.ErrKeyNotFound) || errors.Is(err, jetstream.ErrInvalidKey) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("read %s: %w", key, err)
	}
	// A record that does not decode is reported, not failed.
	if json.Unmarshal(entry.Value(), v) != nil {
		*undecodable = append(*undecodable, key)
		return false, nil //nolint:nilerr // reported in undecodable
	}
	return true, nil
}
