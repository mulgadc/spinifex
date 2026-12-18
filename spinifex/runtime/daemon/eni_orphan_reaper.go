package daemon

import (
	"context"
	"fmt"
	"log/slog"
	"time"

	"github.com/aws/aws-sdk-go/aws"
	"github.com/aws/aws-sdk-go/service/ec2"
	ec2vpc "github.com/mulgadc/spinifex/spinifex/domains/ec2/vpc"
	"github.com/mulgadc/spinifex/spinifex/foundation/aws/errors"
	awsidentifiers "github.com/mulgadc/spinifex/spinifex/foundation/aws/identifiers"
	"github.com/mulgadc/spinifex/spinifex/foundation/aws/tags"
	"github.com/mulgadc/spinifex/spinifex/runtime/compute/vm"
)

// eniOrphanMinAge is how long an unattached instance ENI must sit before the
// sweep will delete it. The launch RPC gives a node five minutes to answer, so
// this leaves a wide margin past the point where a launch could still attach.
const eniOrphanMinAge = 15 * time.Minute

// instanceIndex answers whether the control plane still knows an instance. Both
// listings together cover an instance's whole life: the shared record space
// holds it while it runs and while it is stopped, and the terminated bucket
// holds it for the hour after it goes away.
type instanceIndex interface {
	ListInstanceRecords() ([]*vm.InstanceRecord, error)
	ListTerminatedInstanceRecords() ([]*vm.InstanceRecord, error)
}

// eipDisassociator releases the association an Elastic IP holds on an ENI,
// leaving the allocation itself in place.
type eipDisassociator interface {
	DisassociateByENI(ctx context.Context, accountID, eniID string) (bool, error)
}

// eniOrphanReaper deletes ENI records no instance can still be using. Two shapes
// qualify, and neither has anything else that would ever remove it:
//
// A launch that created the interface and then died before attaching it leaves a
// record with no instance at all. Because the security group dependency check
// counts an ENI that lists the group, the SG can never be deleted afterwards.
//
// A teardown that never finished leaves the opposite: a record still naming an
// instance that exists nowhere. The node-local teardown reaper would have
// re-driven it, but only from the terminated bucket, which expires after an
// hour — past that the ENI, its logical switch port and its EIP association are
// permanent, and the network reconciler keeps driving toward a port that can
// never bind.
//
// Cluster-wide rather than node-local: neither shape has a live instance, so no
// node owns it, and nothing local would ever look at it again.
type eniOrphanReaper struct {
	vpc       *ec2vpc.VPCServiceImpl
	instances instanceIndex
	eip       eipDisassociator
	minAge    time.Duration
	// missing holds the attachments whose instance was absent last sweep. A
	// launch writes its instance record after the attach, so only an
	// attachment missing from two consecutive sweeps is reaped.
	missing map[staleAttachment]bool
}

// staleAttachment keys the reaper's evidence by attachment, so an ENI that
// moves to another attachment between sweeps earns its own second miss.
type staleAttachment struct {
	accountID, eniID, attachmentID string
}

var _ vm.Reaper = (*eniOrphanReaper)(nil)

// newENIOrphanReaper builds the sweep over the daemon's VPC service, or nil
// when there is no control plane on this node to sweep with. A nil jsManager or
// EIP service degrades the sweep rather than disabling it: see Sweep.
func (d *Daemon) newENIOrphanReaper() *eniOrphanReaper {
	if d.vpcService == nil {
		return nil
	}
	r := &eniOrphanReaper{vpc: d.vpcService, minAge: eniOrphanMinAge}
	if d.jsManager != nil {
		r.instances = d.jsManager
	}
	if eip, ok := d.eipService.(eipDisassociator); ok {
		r.eip = eip
	}
	return r
}

func (r *eniOrphanReaper) Class() string         { return "eni-orphan" }
func (r *eniOrphanReaper) Scope() vm.ReaperScope { return vm.ScopeClusterWide }

// Sweep deletes every abandoned launch ENI and every ENI whose instance is gone.
// A per-record failure is logged and skipped so one bad record cannot stall the
// rest of the sweep.
func (r *eniOrphanReaper) Sweep(ctx context.Context) (int, error) {
	reaped, err := r.sweepAbandonedLaunches(ctx)
	if err != nil {
		return reaped, err
	}
	stale, err := r.sweepStaleAttachments(ctx)
	return reaped + stale, err
}

// sweepAbandonedLaunches deletes ENIs that never reached an attachment. A plain
// delete suffices: with no attachment there is no in-use guard to clear.
func (r *eniOrphanReaper) sweepAbandonedLaunches(ctx context.Context) (int, error) {
	orphans, err := r.vpc.ListAbandonedInstanceENIs(ctx, r.minAge)
	if err != nil {
		return 0, err
	}

	reaped := 0
	for _, orphan := range orphans {
		if ctx.Err() != nil {
			return reaped, ctx.Err()
		}
		eniID := orphan.Record.NetworkInterfaceId
		slog.InfoContext(ctx, "eni-orphan: deleting ENI left by an abandoned launch",
			"eniId", eniID,
			"accountId", orphan.AccountID,
			"description", orphan.Record.Description,
			"securityGroups", orphan.Record.SecurityGroupIds,
			"createdAt", orphan.Record.CreatedAt)

		_, err := r.vpc.DeleteNetworkInterface(ctx, &ec2.DeleteNetworkInterfaceInput{
			NetworkInterfaceId: aws.String(eniID),
		}, orphan.AccountID)
		// Another sweep may have deleted it between the list and here, which
		// is the outcome this asked for either way.
		if err != nil && err.Error() != awserrors.ErrorInvalidNetworkInterfaceIDNotFound {
			slog.WarnContext(ctx, "eni-orphan: delete failed",
				"eniId", eniID, "accountId", orphan.AccountID, "err", err)
			continue
		}
		reaped++
	}
	return reaped, nil
}

// sweepStaleAttachments frees ENIs still naming an instance the control plane
// no longer holds anywhere. It acts only on the attachment it listed.
func (r *eniOrphanReaper) sweepStaleAttachments(ctx context.Context) (int, error) {
	if r.instances == nil {
		return 0, nil
	}

	// Candidates before the keep set, so the set is never older than the
	// listing it judges, and so a cluster with nothing to sweep pays for
	// neither instance listing.
	attached, err := r.vpc.ListAttachedInstanceENIs(ctx, r.minAge)
	if err != nil {
		return 0, err
	}
	if len(attached) == 0 {
		r.missing = nil
		return 0, nil
	}

	known, err := r.knownInstanceIDs()
	if err != nil {
		// Fail closed. A short listing reads as "the instance is gone" for every
		// instance missing from it, which would reap live guests' interfaces.
		slog.WarnContext(ctx, "eni-orphan: instance listing failed; skipping stale-attachment sweep", "err", err)
		r.missing = nil
		return 0, nil
	}
	if len(known) == 0 {
		// The record space is recreated when missing and republished only on a
		// node's next state change, so an empty listing beside live ENIs is far
		// likelier to be an emptied bucket than a cluster with no instances.
		slog.WarnContext(ctx, "eni-orphan: no instance records at all beside attached ENIs; declining the stale-attachment sweep",
			"candidates", len(attached))
		r.missing = nil
		return 0, nil
	}

	reaped := 0
	stillMissing := make(map[staleAttachment]bool, len(r.missing))
	for _, candidate := range attached {
		if ctx.Err() != nil {
			r.missing = stillMissing
			return reaped, ctx.Err()
		}
		if known[candidate.Record.InstanceId] {
			continue
		}
		if bedrockServingENI(candidate.AccountID, &candidate.Record) {
			slog.DebugContext(ctx, "eni-orphan: leaving a Bedrock serving ENI to the teardown path that verifies port withdrawal",
				"eniId", candidate.Record.NetworkInterfaceId, "instanceId", candidate.Record.InstanceId)
			continue
		}

		eniID := candidate.Record.NetworkInterfaceId
		key := staleAttachment{candidate.AccountID, eniID, candidate.Record.AttachmentId}
		if !r.missing[key] {
			stillMissing[key] = true
			slog.InfoContext(ctx, "eni-orphan: ENI names an instance the control plane does not hold; deferring to the next sweep",
				"eniId", eniID, "accountId", candidate.AccountID, "instanceId", candidate.Record.InstanceId)
			continue
		}
		if r.reapStale(ctx, candidate) {
			reaped++
			continue
		}
		stillMissing[key] = true
	}
	r.missing = stillMissing
	return reaped, nil
}

// reapStale frees one zombie ENI, reporting whether it acted. As terminate
// does, a kept interface is detached and any other is deleted, only while the
// record holds the attachment and the flag the sweep listed.
func (r *eniOrphanReaper) reapStale(ctx context.Context, candidate ec2vpc.AccountENI) bool {
	listed := listedAttachment(&candidate.Record)
	holds := func(rec *ec2vpc.ENIRecord) bool {
		return listed(rec) && !bedrockServingENI(candidate.AccountID, rec)
	}
	if !candidate.Record.DeletesOnTermination() {
		return r.detachStale(ctx, candidate, holds)
	}

	eniID := candidate.Record.NetworkInterfaceId
	slog.InfoContext(ctx, "eni-orphan: deleting ENI whose instance no longer exists",
		"eniId", eniID,
		"accountId", candidate.AccountID,
		"instanceId", candidate.Record.InstanceId,
		"privateIp", candidate.Record.PrivateIpAddress,
		"createdAt", candidate.Record.CreatedAt)

	deleted, err := r.vpc.DeleteENIIf(ctx, candidate.AccountID, eniID, holds)
	if awserrors.IsNotFound(err) {
		// Another deleter won; the association it may have left is stale.
		r.releaseEIP(ctx, candidate.AccountID, eniID)
		return true
	}
	if err != nil {
		slog.WarnContext(ctx, "eni-orphan: stale ENI delete failed",
			"eniId", eniID, "accountId", candidate.AccountID, "err", err)
		return false
	}
	if !deleted {
		slog.InfoContext(ctx, "eni-orphan: ENI changed since the sweep listed it, leaving it",
			"eniId", eniID, "accountId", candidate.AccountID)
		return false
	}

	// The EIP goes after the interface. The delete decides whether the ENI's
	// public address may return to the pool by looking for an EIP that names
	// the ENI, so clearing the association first would hand a still-allocated
	// address back to IPAM.
	r.releaseEIP(ctx, candidate.AccountID, eniID)
	return true
}

// detachStale clears a dead instance off an ENI that was asked to outlive it —
// an RDS endpoint, a customer's reserved address. Detaching takes the record
// out of the sweep's reach and leaves the interface, and its EIP, in place.
func (r *eniOrphanReaper) detachStale(ctx context.Context, candidate ec2vpc.AccountENI, holds func(*ec2vpc.ENIRecord) bool) bool {
	eniID := candidate.Record.NetworkInterfaceId
	slog.InfoContext(ctx, "eni-orphan: detaching keep-on-terminate ENI whose instance no longer exists",
		"eniId", eniID,
		"accountId", candidate.AccountID,
		"instanceId", candidate.Record.InstanceId,
		"privateIp", candidate.Record.PrivateIpAddress)

	detached, err := r.vpc.DetachENIIf(ctx, candidate.AccountID, eniID, holds)
	if err != nil {
		slog.WarnContext(ctx, "eni-orphan: stale ENI detach failed",
			"eniId", eniID, "accountId", candidate.AccountID, "err", err)
		return false
	}
	if !detached {
		slog.InfoContext(ctx, "eni-orphan: ENI changed since the sweep listed it, leaving it",
			"eniId", eniID, "accountId", candidate.AccountID)
	}
	return detached
}

// listedAttachment matches a record that still holds the listed attachment and
// the listed DeleteOnTermination, so a customer's change stops the reaper.
func listedAttachment(listed *ec2vpc.ENIRecord) func(*ec2vpc.ENIRecord) bool {
	same := ec2vpc.SameAttachment(listed)
	deletes := listed.DeletesOnTermination()
	return func(rec *ec2vpc.ENIRecord) bool {
		return same(rec) && rec.DeletesOnTermination() == deletes
	}
}

// bedrockServingENI reports a platform-account Bedrock serving ENI. The legacy
// sweep leaves it to the teardown path that verifies port withdrawal.
func bedrockServingENI(accountID string, rec *ec2vpc.ENIRecord) bool {
	return accountID == awsidentifiers.GlobalAccountID && rec.Tags[tags.ManagedByKey] == tags.ManagedByBedrock
}

// releaseEIP drops any EIP association held on eniID, after the interface is
// gone. Nothing retries a failure here: the ENI record the sweep finds these
// through no longer exists, so the association is stranded until an operator
// disassociates the allocation by hand.
func (r *eniOrphanReaper) releaseEIP(ctx context.Context, accountID, eniID string) {
	if r.eip == nil {
		return
	}
	found, err := r.eip.DisassociateByENI(ctx, accountID, eniID)
	if err != nil {
		slog.ErrorContext(ctx, "eni-orphan: EIP association stranded on a deleted ENI; recover with DisassociateAddress",
			"eniId", eniID, "accountId", accountID, "err", err)
		return
	}
	if found {
		slog.InfoContext(ctx, "eni-orphan: released EIP association from a stale ENI",
			"eniId", eniID, "accountId", accountID)
	}
}

// knownInstanceIDs is every instance the control plane still holds a record for,
// running, stopped or recently terminated.
func (r *eniOrphanReaper) knownInstanceIDs() (map[string]bool, error) {
	live, err := r.instances.ListInstanceRecords()
	if err != nil {
		return nil, fmt.Errorf("list instance records: %w", err)
	}
	terminated, err := r.instances.ListTerminatedInstanceRecords()
	if err != nil {
		return nil, fmt.Errorf("list terminated instance records: %w", err)
	}

	known := make(map[string]bool, len(live)+len(terminated))
	for _, record := range live {
		known[record.Metadata.Name] = true
	}
	for _, record := range terminated {
		known[record.Metadata.Name] = true
	}
	return known, nil
}
