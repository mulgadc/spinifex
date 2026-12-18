package iam

import (
	"fmt"
	"log/slog"

	"github.com/aws/aws-sdk-go/aws"
	"github.com/aws/aws-sdk-go/service/iam"
	"github.com/mulgadc/spinifex/spinifex/foundation/aws/errors"
)

// EC2InstanceTrustPolicy is the trust document AssumeRoleForInstance requires:
// the EC2 service principal may assume the role so IMDS can mint instance-role
// credentials for the VM.
const EC2InstanceTrustPolicy = `{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Principal":{"Service":"ec2.amazonaws.com"},"Action":"sts:AssumeRole"}]}`

// SystemRoleDescription marks a role Spinifex created. A role with the system
// name but another description is the customer's, and is never written to.
const SystemRoleDescription = "Spinifex-managed system instance role"

// SystemInstanceRoleEnsurer is the narrow IAM surface needed to find-or-create a
// Spinifex-managed instance role and the instance profile that fronts it.
type SystemInstanceRoleEnsurer interface {
	GetRole(accountID string, input *iam.GetRoleInput) (*iam.GetRoleOutput, error)
	CreateRole(accountID string, input *iam.CreateRoleInput) (*iam.CreateRoleOutput, error)
	PutRolePolicy(accountID string, input *iam.PutRolePolicyInput) (*iam.PutRolePolicyOutput, error)
	GetInstanceProfile(accountID string, input *iam.GetInstanceProfileInput) (*iam.GetInstanceProfileOutput, error)
	CreateInstanceProfile(accountID string, input *iam.CreateInstanceProfileInput) (*iam.CreateInstanceProfileOutput, error)
	AddRoleToInstanceProfile(accountID string, input *iam.AddRoleToInstanceProfileInput) (*iam.AddRoleToInstanceProfileOutput, error)
}

// EnsureSystemInstanceProfile find-or-creates a system-managed role (EC2 trust +
// the given inline permission policy) plus an instance profile carrying it,
// returning the profile ARN to attach at launch so IMDS serves the role.
// Idempotent: a re-launch re-asserts the policy, and a racing create converges
// via the EntityAlreadyExists re-read. The role/profile share a name.
func EnsureSystemInstanceProfile(e SystemInstanceRoleEnsurer, accountID, roleName, policyName, policyDoc string) (string, error) {
	owned, err := ensureSystemRole(e, accountID, roleName)
	if err != nil {
		return "", err
	}
	if !owned {
		slog.Warn("System role name is held by a customer role; using it without the system policy",
			"accountID", accountID, "roleName", roleName)
		return ensureSystemInstanceProfile(e, accountID, roleName)
	}
	if _, err := e.PutRolePolicy(accountID, &iam.PutRolePolicyInput{
		RoleName:       aws.String(roleName),
		PolicyName:     aws.String(policyName),
		PolicyDocument: aws.String(policyDoc),
	}); err != nil {
		return "", fmt.Errorf("put role policy %q on %q: %w", policyName, roleName, err)
	}
	return ensureSystemInstanceProfile(e, accountID, roleName)
}

// ConvergeSystemRolePolicy re-asserts a system role's inline policy on an
// account that already carries the role. An absent role, or one the customer
// created under the name, is left alone: neither is Spinifex's to provision.
func ConvergeSystemRolePolicy(e SystemInstanceRoleEnsurer, accountID, roleName, policyName, policyDoc string) error {
	out, err := e.GetRole(accountID, &iam.GetRoleInput{RoleName: aws.String(roleName)})
	if err != nil {
		if code, _ := awserrors.ResolveErrorCode(err); code == awserrors.ErrorIAMNoSuchEntity {
			return nil
		}
		return fmt.Errorf("get role %q: %w", roleName, err)
	}
	if !isSystemRole(out) {
		return nil
	}
	if _, err := e.PutRolePolicy(accountID, &iam.PutRolePolicyInput{
		RoleName:       aws.String(roleName),
		PolicyName:     aws.String(policyName),
		PolicyDocument: aws.String(policyDoc),
	}); err != nil {
		return fmt.Errorf("put role policy %q on %q: %w", policyName, roleName, err)
	}
	return nil
}

// ensureSystemRole creates the role with the EC2 trust policy when absent and
// reports whether Spinifex owns it. An existing role, or the winner of a racing
// create, is owned only when it carries the system description.
func ensureSystemRole(e SystemInstanceRoleEnsurer, accountID, roleName string) (bool, error) {
	out, err := e.GetRole(accountID, &iam.GetRoleInput{RoleName: aws.String(roleName)})
	if err == nil {
		return isSystemRole(out), nil
	} else if code, _ := awserrors.ResolveErrorCode(err); code != awserrors.ErrorIAMNoSuchEntity {
		return false, fmt.Errorf("get role %q: %w", roleName, err)
	}

	_, err = e.CreateRole(accountID, &iam.CreateRoleInput{
		RoleName:                 aws.String(roleName),
		AssumeRolePolicyDocument: aws.String(EC2InstanceTrustPolicy),
		Description:              aws.String(SystemRoleDescription),
	})
	if err == nil {
		return true, nil
	}
	if code, _ := awserrors.ResolveErrorCode(err); code != awserrors.ErrorIAMEntityAlreadyExists {
		return false, fmt.Errorf("create role %q: %w", roleName, err)
	}
	out, err = e.GetRole(accountID, &iam.GetRoleInput{RoleName: aws.String(roleName)})
	if err != nil {
		return false, fmt.Errorf("re-get role %q: %w", roleName, err)
	}
	return isSystemRole(out), nil
}

func isSystemRole(out *iam.GetRoleOutput) bool {
	return out != nil && out.Role != nil && aws.StringValue(out.Role.Description) == SystemRoleDescription
}

// ensureSystemInstanceProfile guarantees an instance profile named for the role
// exists and carries it, returning the profile ARN. Concurrent launches converge
// on the same profile (EntityAlreadyExists / LimitExceeded treated as success).
func ensureSystemInstanceProfile(e SystemInstanceRoleEnsurer, accountID, roleName string) (string, error) {
	out, err := e.GetInstanceProfile(accountID, &iam.GetInstanceProfileInput{
		InstanceProfileName: aws.String(roleName),
	})
	if err == nil {
		return attachSystemRole(e, accountID, roleName,
			aws.StringValue(out.InstanceProfile.Arn), len(out.InstanceProfile.Roles) > 0)
	}
	if code, _ := awserrors.ResolveErrorCode(err); code != awserrors.ErrorIAMNoSuchEntity {
		return "", fmt.Errorf("get instance profile %q: %w", roleName, err)
	}

	created, err := e.CreateInstanceProfile(accountID, &iam.CreateInstanceProfileInput{
		InstanceProfileName: aws.String(roleName),
	})
	if err != nil {
		if code, _ := awserrors.ResolveErrorCode(err); code != awserrors.ErrorIAMEntityAlreadyExists {
			return "", fmt.Errorf("create instance profile %q: %w", roleName, err)
		}
		got, gerr := e.GetInstanceProfile(accountID, &iam.GetInstanceProfileInput{
			InstanceProfileName: aws.String(roleName),
		})
		if gerr != nil {
			return "", fmt.Errorf("re-get instance profile %q: %w", roleName, gerr)
		}
		return attachSystemRole(e, accountID, roleName,
			aws.StringValue(got.InstanceProfile.Arn), len(got.InstanceProfile.Roles) > 0)
	}
	return attachSystemRole(e, accountID, roleName,
		aws.StringValue(created.InstanceProfile.Arn), false)
}

// attachSystemRole adds roleName to the profile unless already attached. A
// LimitExceeded error means a racing launch attached it first — treated success.
func attachSystemRole(e SystemInstanceRoleEnsurer, accountID, roleName, profileARN string, alreadyAttached bool) (string, error) {
	if alreadyAttached {
		return profileARN, nil
	}
	_, err := e.AddRoleToInstanceProfile(accountID, &iam.AddRoleToInstanceProfileInput{
		InstanceProfileName: aws.String(roleName),
		RoleName:            aws.String(roleName),
	})
	if code, _ := awserrors.ResolveErrorCode(err); err != nil && code != awserrors.ErrorIAMLimitExceeded {
		return "", fmt.Errorf("add role %q to instance profile %q: %w", roleName, roleName, err)
	}
	return profileARN, nil
}
