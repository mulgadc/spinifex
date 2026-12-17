package routetable

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/netip"
	"slices"
	"strings"

	"github.com/aws/aws-sdk-go/aws"
	"github.com/aws/aws-sdk-go/service/ec2"
	ec2igw "github.com/mulgadc/spinifex/spinifex/domains/ec2/igw"
	ec2vpc "github.com/mulgadc/spinifex/spinifex/domains/ec2/vpc"
	awserrors "github.com/mulgadc/spinifex/spinifex/foundation/aws/errors"
	awsidentifiers "github.com/mulgadc/spinifex/spinifex/foundation/aws/identifiers"
	"github.com/mulgadc/spinifex/spinifex/foundation/state/kvstore"
	"github.com/nats-io/nats.go/jetstream"
)

// EdgeGateway returns the internet gateway a table is associated with, or "".
func EdgeGateway(rec *RouteTableRecord) string {
	for _, a := range rec.Associations {
		if a.GatewayId != "" {
			return a.GatewayId
		}
	}
	return ""
}

// associateGateway associates a table with the internet gateway of its VPC,
// so traffic that enters the VPC through the gateway follows the table.
func (s *RouteTableServiceImpl) associateGateway(ctx context.Context, accountID, rtbID, igwID string) (*ec2.AssociateRouteTableOutput, error) {
	done, ok, err := s.vpceAdmit(ctx)
	defer done()
	if err != nil {
		slog.ErrorContext(ctx, "AssociateRouteTable: feature level read failed", "err", err)
		return nil, errors.New(awserrors.ErrorServerInternal)
	}
	if !ok {
		return nil, errors.New(awserrors.ErrorMissingParameter)
	}
	record, err := s.getRouteTable(ctx, accountID, rtbID)
	if err != nil {
		return nil, err
	}
	if err := s.attachedGateway(ctx, accountID, igwID, record.VpcId); err != nil {
		return nil, err
	}
	for _, r := range record.Routes {
		if r.GatewayId == "local" {
			continue
		}
		if err := s.checkEdgeRoute(ctx, accountID, record, igwID, r, r.DestinationCidrBlock); err != nil {
			return nil, err
		}
	}
	tables, err := s.allRouteTablesForVPC(ctx, accountID, record.VpcId)
	if err != nil {
		return nil, err
	}
	for i := range tables {
		if EdgeGateway(&tables[i]) == igwID {
			return nil, errors.New(awserrors.ErrorResourceAlreadyAssociated)
		}
	}
	assocID := awsidentifiers.GenerateResourceID("rtbassoc")
	if err := s.mutateRouteTableCAS(ctx, accountID, rtbID, func(rec *RouteTableRecord) (bool, error) {
		if EdgeGateway(rec) != "" {
			return false, errors.New(awserrors.ErrorResourceAlreadyAssociated)
		}
		rec.Associations = append(rec.Associations, AssociationRecord{AssociationId: assocID, GatewayId: igwID})
		return true, nil
	}); err != nil {
		return nil, err
	}
	slog.InfoContext(ctx, "AssociateRouteTable completed", "routeTableId", rtbID, "gatewayId", igwID, "associationId", assocID)
	return &ec2.AssociateRouteTableOutput{
		AssociationId:    aws.String(assocID),
		AssociationState: &ec2.RouteTableAssociationState{State: aws.String(ec2.RouteTableAssociationStateCodeAssociating)},
	}, nil
}

// attachedGateway checks that igwID is an internet gateway attached to vpcID.
func (s *RouteTableServiceImpl) attachedGateway(ctx context.Context, accountID, igwID, vpcID string) error {
	if !strings.HasPrefix(igwID, "igw-") {
		return gatewayNotFoundError(igwID)
	}
	entry, err := s.igwKV.Get(ctx, kvstore.AccountKey(accountID, igwID))
	if errors.Is(err, jetstream.ErrKeyNotFound) || errors.Is(err, jetstream.ErrInvalidKey) {
		return gatewayNotFoundError(igwID)
	}
	if err != nil {
		return errors.New(awserrors.ErrorServerInternal)
	}
	var igw ec2igw.IGWRecord
	if err := json.Unmarshal(entry.Value(), &igw); err != nil {
		return errors.New(awserrors.ErrorServerInternal)
	}
	if igw.VpcId != vpcID {
		return errors.New(awserrors.ErrorGatewayNotAttached)
	}
	return nil
}

// checkEdgeRoute applies the rules of a table associated with igwID: each
// destination is a subnet CIDR of the VPC, and no route leads back to the gateway.
func (s *RouteTableServiceImpl) checkEdgeRoute(ctx context.Context, accountID string, record *RouteTableRecord, igwID string, route RouteRecord, dest string) error {
	if igwID == "" {
		return nil
	}
	if strings.HasPrefix(route.GatewayId, "igw-") {
		return awserrors.Errorf(awserrors.ErrorRouteConflict, "Route table has a conflicting association with the gateway %s", igwID)
	}
	p, err := netip.ParsePrefix(dest)
	if err != nil {
		return nil //nolint:nilerr // the destination check answers it
	}
	p = p.Masked()
	cidr, err := s.getVPCCidr(ctx, accountID, record.VpcId)
	if err != nil {
		return err
	}
	if vpc, err := netip.ParsePrefix(cidr); err == nil && p.Bits() < vpc.Bits() && p.Contains(vpc.Addr()) {
		return awserrors.Errorf(awserrors.ErrorRouteNotSupported,
			"Routes which are less specific to the VPC CIDR block are not supported in a Route Table associated with an Internet Gateway.")
	}
	subnets, err := s.subnetCIDRs(ctx, accountID, record.VpcId)
	if err != nil {
		return err
	}
	if slices.Contains(subnets, p) {
		return nil
	}
	return awserrors.Errorf(awserrors.ErrorInvalidParameterValue, "Route destination doesn't match any subnet CIDR blocks.")
}

// subnetCIDRs lists the CIDRs of accountID's subnets in vpcID.
func (s *RouteTableServiceImpl) subnetCIDRs(ctx context.Context, accountID, vpcID string) ([]netip.Prefix, error) {
	ids, err := s.allSubnetsForVPC(ctx, accountID, vpcID)
	if err != nil {
		return nil, fmt.Errorf("list subnets: %w", err)
	}
	var out []netip.Prefix
	for _, id := range ids {
		entry, err := s.subnetKV.Get(ctx, kvstore.AccountKey(accountID, id))
		if errors.Is(err, jetstream.ErrKeyNotFound) {
			continue
		}
		if err != nil {
			return nil, fmt.Errorf("read subnet %s: %w", id, err)
		}
		var rec ec2vpc.SubnetRecord
		if err := json.Unmarshal(entry.Value(), &rec); err != nil {
			continue
		}
		if p, err := netip.ParsePrefix(rec.CidrBlock); err == nil {
			out = append(out, p.Masked())
		}
	}
	return out, nil
}

// disassociateGateway removes an internet gateway association by its ID.
func (s *RouteTableServiceImpl) disassociateGateway(ctx context.Context, accountID, rtbID, assocID string) (*ec2.DisassociateRouteTableOutput, error) {
	if err := s.mutateRouteTableCAS(ctx, accountID, rtbID, func(rec *RouteTableRecord) (bool, error) {
		for i, a := range rec.Associations {
			if a.AssociationId == assocID {
				rec.Associations = append(rec.Associations[:i], rec.Associations[i+1:]...)
				return true, nil
			}
		}
		return false, nil
	}); err != nil {
		return nil, err
	}
	slog.InfoContext(ctx, "DisassociateRouteTable completed", "associationId", assocID, "routeTableId", rtbID)
	return &ec2.DisassociateRouteTableOutput{}, nil
}
