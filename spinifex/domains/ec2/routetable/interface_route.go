package routetable

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/netip"
	"strings"

	"github.com/aws/aws-sdk-go/service/ec2"

	ec2vpc "github.com/mulgadc/spinifex/spinifex/domains/ec2/vpc"
	"github.com/mulgadc/spinifex/spinifex/foundation/aws/errors"
	"github.com/mulgadc/spinifex/spinifex/foundation/state/kvstore"
	"github.com/nats-io/nats.go/jetstream"
)

// InterfaceLookup reads the network interface a route may target. A missing
// interface is (nil, nil).
type InterfaceLookup interface {
	Interface(ctx context.Context, accountID, eniID string) (*ec2vpc.ENIRecord, error)
}

// InstanceStateLookup reports whether an instance cannot forward for a route:
// it is stopped, terminated, or has no record.
type InstanceStateLookup interface {
	InstanceStopped(ctx context.Context, instanceID string) (bool, error)
}

// ENIStore reads interface records from the interface bucket.
type ENIStore struct {
	kv jetstream.KeyValue
}

var _ InterfaceLookup = (*ENIStore)(nil)

// NewENIStore reads interfaces through kv, the interface bucket.
func NewENIStore(kv jetstream.KeyValue) *ENIStore { return &ENIStore{kv: kv} }

func (s *ENIStore) Interface(ctx context.Context, accountID, eniID string) (*ec2vpc.ENIRecord, error) {
	entry, err := s.kv.Get(ctx, kvstore.AccountKey(accountID, eniID))
	if errors.Is(err, jetstream.ErrKeyNotFound) || errors.Is(err, jetstream.ErrInvalidKey) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read interface %s: %w", eniID, err)
	}
	var rec ec2vpc.ENIRecord
	if err := json.Unmarshal(entry.Value(), &rec); err != nil {
		return nil, fmt.Errorf("decode interface %s: %w", eniID, err)
	}
	return &rec, nil
}

// SetInterfaceRoutes installs the instance state query and the feature level
// admission for routes that name a network interface.
func (s *RouteTableServiceImpl) SetInterfaceRoutes(instances InstanceStateLookup, admit Admission) {
	s.instances = instances
	s.eniAdmit = admit
}

func interfaceNotFoundError(id string) error {
	return awserrors.IDNotFound(awserrors.ErrorInvalidNetworkInterfaceIDNotFound, "networkInterface", id)
}

// interfaceRoute checks that eniID is an interface in the route table's VPC.
// The caller holds done until the route is written or refused.
func (s *RouteTableServiceImpl) interfaceRoute(ctx context.Context, accountID string, record *RouteTableRecord, eniID string) (RouteRecord, func(), error) {
	noop := func() {}
	if s.eniAdmit == nil || s.enis == nil {
		return RouteRecord{}, noop, errors.New(awserrors.ErrorInvalidParameterValue)
	}
	done, ok, err := s.eniAdmit(ctx)
	if err != nil {
		slog.ErrorContext(ctx, "Interface route admission failed", "networkInterfaceId", eniID, "err", err)
		return RouteRecord{}, done, errors.New(awserrors.ErrorServerInternal)
	}
	if !ok {
		return RouteRecord{}, done, errors.New(awserrors.ErrorInvalidParameterValue)
	}
	eni, err := s.enis.Interface(ctx, accountID, eniID)
	if err != nil {
		slog.ErrorContext(ctx, "Interface route target lookup failed", "networkInterfaceId", eniID, "err", err)
		return RouteRecord{}, done, errors.New(awserrors.ErrorServerInternal)
	}
	if eni == nil {
		return RouteRecord{}, done, interfaceNotFoundError(eniID)
	}
	if eni.VpcId != record.VpcId {
		return RouteRecord{}, done, awserrors.Errorf(awserrors.ErrorInvalidParameterValue,
			"route table %s and interface interface-%s belong to different networks", record.RouteTableId, strings.TrimPrefix(eniID, "eni-"))
	}
	return RouteRecord{NetworkInterfaceId: eniID, Origin: ec2.RouteOriginCreateRoute}, done, nil
}

// checkInterfaceDestination allows an interface route inside the VPC only at
// a subnet's CIDR. The VPC CIDR itself is the local route, which the
// existing-route check refuses.
func (s *RouteTableServiceImpl) checkInterfaceDestination(ctx context.Context, accountID string, record *RouteTableRecord, dest netip.Prefix) error {
	inside := false
	for _, r := range record.Routes {
		if r.GatewayId != "local" {
			continue
		}
		vpc, err := netip.ParsePrefix(r.DestinationCidrBlock)
		if err != nil {
			continue
		}
		if vpc.Masked() == dest {
			return nil
		}
		if dest.Bits() > vpc.Bits() && vpc.Contains(dest.Addr()) {
			inside = true
		}
	}
	if !inside {
		return nil
	}
	cidrs, err := s.subnetCIDRsForVPC(ctx, accountID, record.VpcId)
	if err != nil {
		slog.ErrorContext(ctx, "Interface route subnet lookup failed", "vpcId", record.VpcId, "err", err)
		return errors.New(awserrors.ErrorServerInternal)
	}
	for _, c := range cidrs {
		if c == dest {
			return nil
		}
	}
	return awserrors.Errorf(awserrors.ErrorInvalidParameterValue, "Route destination doesn't match any subnet CIDR blocks.")
}

// subnetCIDRsForVPC returns the masked CIDR of every subnet in vpcID.
func (s *RouteTableServiceImpl) subnetCIDRsForVPC(ctx context.Context, accountID, vpcID string) ([]netip.Prefix, error) {
	prefix := accountID + "."
	keys, err := s.subnetKV.Keys(ctx)
	if errors.Is(err, jetstream.ErrNoKeysFound) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("list subnet keys: %w", err)
	}
	var out []netip.Prefix
	for _, key := range keys {
		if key == kvstore.VersionKey || !strings.HasPrefix(key, prefix) {
			continue
		}
		entry, err := s.subnetKV.Get(ctx, key)
		if errors.Is(err, jetstream.ErrKeyNotFound) {
			continue
		}
		if err != nil {
			return nil, fmt.Errorf("read subnet %s: %w", key, err)
		}
		var subnet ec2vpc.SubnetRecord
		if err := json.Unmarshal(entry.Value(), &subnet); err != nil {
			return nil, fmt.Errorf("decode subnet %s: %w", key, err)
		}
		if subnet.VpcId != vpcID {
			continue
		}
		if p, err := netip.ParsePrefix(subnet.CidrBlock); err == nil {
			out = append(out, p.Masked())
		}
	}
	return out, nil
}

// deriveInterfaceStates sets each interface route's state and attachment in
// memory: active while the interface exists in the table's VPC, is attached,
// and its instance is not stopped. Each ID is read once per call.
func (s *RouteTableServiceImpl) deriveInterfaceStates(ctx context.Context, accountID string, records []*RouteTableRecord) error {
	enis := map[string]*ec2vpc.ENIRecord{}
	stopped := map[string]bool{}
	for _, rec := range records {
		for i := range rec.Routes {
			r := &rec.Routes[i]
			if r.NetworkInterfaceId == "" {
				continue
			}
			r.State = ec2.RouteStateBlackhole
			if s.enis == nil {
				continue
			}
			eni, seen := enis[r.NetworkInterfaceId]
			if !seen {
				var err error
				if eni, err = s.enis.Interface(ctx, accountID, r.NetworkInterfaceId); err != nil {
					return err
				}
				enis[r.NetworkInterfaceId] = eni
			}
			if eni == nil || eni.VpcId != rec.VpcId || eni.InstanceId == "" {
				continue
			}
			r.instanceID = eni.InstanceId
			r.instanceOwnerID = eni.InstanceOwnerId
			if r.instanceOwnerID == "" {
				r.instanceOwnerID = accountID
			}
			down, seen := stopped[eni.InstanceId]
			if !seen && s.instances != nil {
				var err error
				if down, err = s.instances.InstanceStopped(ctx, eni.InstanceId); err != nil {
					return err
				}
				stopped[eni.InstanceId] = down
			}
			if !down {
				r.State = ec2.RouteStateActive
			}
		}
	}
	return nil
}
