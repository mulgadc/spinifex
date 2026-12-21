package eip

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	awsidentifiers "github.com/mulgadc/spinifex/spinifex/foundation/aws/identifiers"
	"github.com/mulgadc/spinifex/spinifex/foundation/state/kvstore"
	"github.com/nats-io/nats.go/jetstream"
)

// ErrAddressHeld is returned when another association, NAT gateway or load
// balancer already holds the address.
var ErrAddressHeld error = heldError{}

type heldError struct{}

func (heldError) Error() string { return "elastic IP address is held" }

// AddressHeld lets a consumer find the refusal without this package.
func (heldError) AddressHeld() bool { return true }

// claimAttempts bounds the read and compare-and-swap retries of one claim.
const claimAttempts = 5

// Holder is the service that takes an Elastic IP: a NAT gateway or a load
// balancer. Exactly one of NatGatewayId and LoadBalancerArn is set.
type Holder struct {
	NatGatewayId    string
	LoadBalancerArn string
	AssociationId   string
	VpcId           string
}

// RecordReader reads one EIP record and its revision. A NAT gateway passes its
// stream leader read, so a lagging replica cannot fail every attempt.
type RecordReader func(ctx context.Context, key string) ([]byte, uint64, error)

// HeldByService reports whether a NAT gateway or a load balancer holds the
// address. Such an address has no interface and no private IP.
func (r *EIPRecord) HeldByService() bool {
	return r.NatGatewayId != "" || r.LoadBalancerArn != ""
}

func (h Holder) holds(r *EIPRecord) bool {
	if h.NatGatewayId != "" {
		return r.NatGatewayId == h.NatGatewayId
	}
	return h.LoadBalancerArn != "" && r.LoadBalancerArn == h.LoadBalancerArn
}

// ClaimHolder makes h the holder of the address with a compare-and-swap. It
// refuses with ErrAddressHeld when an association, a NAT gateway or a load
// balancer holds it, and succeeds without a write when h already holds it.
// A missing record returns an error that wraps jetstream.ErrKeyNotFound.
func ClaimHolder(ctx context.Context, kv jetstream.KeyValue, read RecordReader, accountID, allocID string, h Holder) (*EIPRecord, error) {
	if (h.NatGatewayId == "") == (h.LoadBalancerArn == "") {
		return nil, errors.New("eip claim: exactly one holder must be set")
	}
	key := kvstore.AccountKey(accountID, allocID)
	for range claimAttempts {
		rec, rev, err := readRecord(ctx, kv, read, key)
		if err != nil {
			return nil, err
		}
		if h.holds(rec) {
			return rec, nil
		}
		if rec.AssociationId != "" || rec.HeldByService() {
			return nil, fmt.Errorf("%w: %s", ErrAddressHeld, allocID)
		}
		rec.AssociationId = h.AssociationId
		rec.NatGatewayId = h.NatGatewayId
		rec.LoadBalancerArn = h.LoadBalancerArn
		rec.VpcId = h.VpcId
		rec.State = "associated"
		ok, err := updateRecord(ctx, kv, key, rec, rev)
		if err != nil {
			return nil, err
		}
		if ok {
			return rec, nil
		}
	}
	return nil, fmt.Errorf("eip claim %s: record kept changing", allocID)
}

// ClearHolder returns the address to allocated while h still holds it. The
// allocation stays: a holder never releases the customer's address. A missing
// record or another holder is a success with nothing to do.
func ClearHolder(ctx context.Context, kv jetstream.KeyValue, read RecordReader, accountID, allocID string, h Holder) error {
	key := kvstore.AccountKey(accountID, allocID)
	for range claimAttempts {
		rec, rev, err := readRecord(ctx, kv, read, key)
		if errors.Is(err, jetstream.ErrKeyNotFound) {
			return nil
		}
		if err != nil {
			return err
		}
		if !h.holds(rec) {
			return nil
		}
		clearAssociation(rec)
		rec.NatGatewayId = ""
		rec.LoadBalancerArn = ""
		ok, err := updateRecord(ctx, kv, key, rec, rev)
		if err != nil {
			return err
		}
		if ok {
			return nil
		}
	}
	return fmt.Errorf("eip clear %s: record kept changing", allocID)
}

func readRecord(ctx context.Context, kv jetstream.KeyValue, read RecordReader, key string) (*EIPRecord, uint64, error) {
	var data []byte
	var rev uint64
	if read != nil {
		var err error
		if data, rev, err = read(ctx, key); err != nil {
			return nil, 0, fmt.Errorf("read EIP %s: %w", key, err)
		}
	} else {
		entry, err := kv.Get(ctx, key)
		if err != nil {
			return nil, 0, fmt.Errorf("read EIP %s: %w", key, err)
		}
		data, rev = entry.Value(), entry.Revision()
	}
	var rec EIPRecord
	if err := json.Unmarshal(data, &rec); err != nil {
		return nil, 0, fmt.Errorf("decode EIP %s: %w", key, err)
	}
	return &rec, rev, nil
}

// updateRecord reports false when another writer changed the record first.
func updateRecord(ctx context.Context, kv jetstream.KeyValue, key string, rec *EIPRecord, rev uint64) (bool, error) {
	data, err := json.Marshal(rec)
	if err != nil {
		return false, fmt.Errorf("encode EIP %s: %w", key, err)
	}
	if _, err := kv.Update(ctx, key, data, rev); err != nil {
		if kvstore.IsRevisionConflict(err) {
			return false, nil
		}
		return false, fmt.Errorf("update EIP %s: %w", key, err)
	}
	return true, nil
}

// ClaimForLoadBalancer makes the load balancer lbArn the holder of allocID in
// vpcID and returns the public address. It refuses with ErrAddressHeld, and a
// missing allocation wraps jetstream.ErrKeyNotFound.
func (s *EIPServiceImpl) ClaimForLoadBalancer(ctx context.Context, accountID, allocID, lbArn, vpcID string) (string, error) {
	rec, err := ClaimHolder(ctx, s.eipKV, nil, accountID, allocID, Holder{
		LoadBalancerArn: lbArn,
		AssociationId:   awsidentifiers.GenerateResourceID("eipassoc"),
		VpcId:           vpcID,
	})
	if err != nil {
		return "", err
	}
	return rec.PublicIp, nil
}

// ReleaseLoadBalancerHold returns allocID to allocated while lbArn holds it.
func (s *EIPServiceImpl) ReleaseLoadBalancerHold(ctx context.Context, accountID, allocID, lbArn string) error {
	return ClearHolder(ctx, s.eipKV, nil, accountID, allocID, Holder{LoadBalancerArn: lbArn})
}
