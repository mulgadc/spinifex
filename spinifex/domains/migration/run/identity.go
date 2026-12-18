package run

import (
	"context"
	"errors"
	"fmt"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/ec2"
	"github.com/aws/aws-sdk-go-v2/service/iam"
	"github.com/aws/smithy-go"
)

// identityAttrs are the resource kinds whose provider ID is a name that a
// new object can take again, with the state attribute of the immutable ID.
var identityAttrs = map[string]string{
	"aws_iam_role":             "unique_id",
	"aws_iam_instance_profile": "unique_id",
	"aws_iam_policy":           "policy_id",
	"aws_key_pair":             "key_pair_id",
}

// trustedIdentity is the immutable ID that the apply which made an object
// wrote into the checkpoint state.
type trustedIdentity struct {
	addr, kind, providerID, id string
}

// trustedIdentities lists the identity of each object of a kind in
// identityAttrs. An object with no immutable ID in the state is unproven.
func trustedIdentities(insts []stateInstance) ([]trustedIdentity, error) {
	var out []trustedIdentity
	for _, in := range insts {
		attr, ok := identityAttrs[in.kind]
		if !ok {
			continue
		}
		pid, _ := in.attrs["id"].(string)
		id, _ := in.attrs[attr].(string)
		if pid == "" || id == "" {
			return nil, fmt.Errorf("the state has no original %s of %s, so its identity is not proven", attr, in.addr)
		}
		out = append(out, trustedIdentity{addr: in.addr, kind: in.kind, providerID: pid, id: id})
	}
	return out, nil
}

// IdentityProbe reads the immutable ID of a migrated object with the
// credentials of the passed role. It returns "" when no such object exists.
type IdentityProbe interface {
	Identity(ctx context.Context, creds aws.Credentials, kind, providerID string) (string, error)
}

// checkIdentities proves that each migrated object of the checkpoint is the
// object that the apply made. A replaced object holds the apply; a read that
// gives no answer fails it.
func (t *applyTask) checkIdentities(ctx context.Context, rs *restoredState) error {
	if len(rs.idents) == 0 {
		return nil
	}
	if t.e.Identities == nil {
		return holdf("this node cannot check the identity of the migrated IAM objects and key pairs")
	}
	creds, err := t.issue(ctx)
	if err != nil {
		return err
	}
	var replaced error
	for _, ti := range rs.idents {
		got, err := t.e.Identities.Identity(ctx, creds, ti.kind, ti.providerID)
		if err != nil {
			err = fmt.Errorf("read the identity of %s: %w", ti.addr, err)
			return errors.Join(err, t.revoke(ctx, []string{creds.AccessKeyID}))
		}
		if got != ti.id {
			replaced = holdf("%s is not the object that the migration made: it was deleted or replaced", ti.addr)
			break
		}
	}
	if err := t.revoke(ctx, []string{creds.AccessKeyID}); err != nil && replaced == nil {
		return fmt.Errorf("revoke the identity read session: %w", err)
	}
	return replaced
}

// SignedIdentities reads identities through the Spinifex IAM and EC2
// endpoints, signed as the passed role, as the provider reads them.
type SignedIdentities struct {
	Config Config
}

var _ IdentityProbe = SignedIdentities{}

func (s SignedIdentities) Identity(ctx context.Context, creds aws.Credentials, kind, providerID string) (string, error) {
	cfg := localConfigOf(s.Config, localCredentials{cred: creds})
	iamc := func() *iam.Client {
		return iam.NewFromConfig(cfg, func(o *iam.Options) { o.BaseEndpoint = aws.String(s.Config.Endpoints.IAM) })
	}
	var id *string
	var err error
	switch kind {
	case "aws_iam_role":
		var out *iam.GetRoleOutput
		if out, err = iamc().GetRole(ctx, &iam.GetRoleInput{RoleName: aws.String(providerID)}); err == nil && out.Role != nil {
			id = out.Role.RoleId
		}
	case "aws_iam_instance_profile":
		var out *iam.GetInstanceProfileOutput
		if out, err = iamc().GetInstanceProfile(ctx, &iam.GetInstanceProfileInput{InstanceProfileName: aws.String(providerID)}); err == nil && out.InstanceProfile != nil {
			id = out.InstanceProfile.InstanceProfileId
		}
	case "aws_iam_policy":
		var out *iam.GetPolicyOutput
		if out, err = iamc().GetPolicy(ctx, &iam.GetPolicyInput{PolicyArn: aws.String(providerID)}); err == nil && out.Policy != nil {
			id = out.Policy.PolicyId
		}
	case "aws_key_pair":
		c := ec2.NewFromConfig(cfg, func(o *ec2.Options) { o.BaseEndpoint = aws.String(s.Config.Endpoints.EC2) })
		var out *ec2.DescribeKeyPairsOutput
		if out, err = c.DescribeKeyPairs(ctx, &ec2.DescribeKeyPairsInput{KeyNames: []string{providerID}}); err == nil && len(out.KeyPairs) == 1 {
			id = out.KeyPairs[0].KeyPairId
		}
	default:
		return "", fmt.Errorf("no identity read for %s", kind)
	}
	var ae smithy.APIError
	if errors.As(err, &ae) && (ae.ErrorCode() == "NoSuchEntity" || ae.ErrorCode() == "InvalidKeyPair.NotFound") {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	return aws.ToString(id), nil
}
