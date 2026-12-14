package awsapi

import (
	"errors"

	"github.com/aws/aws-sdk-go/aws"
	"github.com/aws/aws-sdk-go/service/iam"
	iamdomain "github.com/mulgadc/spinifex/spinifex/domains/iam"
	"github.com/mulgadc/spinifex/spinifex/foundation/aws/errors"
)

// CreateOpenIDConnectProvider implements the IAM CreateOpenIDConnectProvider action, registering
// an OIDC identity provider. It returns MissingParameter when Url is absent, then calls the IAM
// service for accountID.
func CreateOpenIDConnectProvider(accountID string, input *iam.CreateOpenIDConnectProviderInput, svc iamdomain.IAMService) (*iam.CreateOpenIDConnectProviderOutput, error) {
	if input.Url == nil || *input.Url == "" {
		return nil, errors.New(awserrors.ErrorMissingParameter)
	}
	return svc.CreateOpenIDConnectProvider(accountID, input)
}

// GetOpenIDConnectProvider implements the IAM GetOpenIDConnectProvider action, describing an OIDC
// provider. It returns MissingParameter when OpenIDConnectProviderArn is absent, then calls the
// IAM service for accountID.
func GetOpenIDConnectProvider(accountID string, input *iam.GetOpenIDConnectProviderInput, svc iamdomain.IAMService) (*iam.GetOpenIDConnectProviderOutput, error) {
	if input.OpenIDConnectProviderArn == nil || *input.OpenIDConnectProviderArn == "" {
		return nil, errors.New(awserrors.ErrorMissingParameter)
	}
	return svc.GetOpenIDConnectProvider(accountID, input)
}

// ListOpenIDConnectProviders implements the IAM ListOpenIDConnectProviders action. The action is
// unpaginated in AWS, so the service result is returned as is.
func ListOpenIDConnectProviders(accountID string, input *iam.ListOpenIDConnectProvidersInput, svc iamdomain.IAMService) (*iam.ListOpenIDConnectProvidersOutput, error) {
	return svc.ListOpenIDConnectProviders(accountID, input)
}

// DeleteOpenIDConnectProvider implements the IAM DeleteOpenIDConnectProvider action, deleting an
// OIDC provider. It returns MissingParameter when OpenIDConnectProviderArn is absent, then calls
// the IAM service for accountID.
func DeleteOpenIDConnectProvider(accountID string, input *iam.DeleteOpenIDConnectProviderInput, svc iamdomain.IAMService) (*iam.DeleteOpenIDConnectProviderOutput, error) {
	if input.OpenIDConnectProviderArn == nil || *input.OpenIDConnectProviderArn == "" {
		return nil, errors.New(awserrors.ErrorMissingParameter)
	}
	return svc.DeleteOpenIDConnectProvider(accountID, input)
}

// UpdateOpenIDConnectProviderThumbprint implements the IAM UpdateOpenIDConnectProviderThumbprint
// action, replacing a provider's thumbprint list. It returns MissingParameter when
// OpenIDConnectProviderArn or ThumbprintList is absent.
func UpdateOpenIDConnectProviderThumbprint(accountID string, input *iam.UpdateOpenIDConnectProviderThumbprintInput, svc iamdomain.IAMService) (*iam.UpdateOpenIDConnectProviderThumbprintOutput, error) {
	if input.OpenIDConnectProviderArn == nil || *input.OpenIDConnectProviderArn == "" {
		return nil, errors.New(awserrors.ErrorMissingParameter)
	}
	if len(input.ThumbprintList) == 0 {
		return nil, errors.New(awserrors.ErrorMissingParameter)
	}
	return svc.UpdateOpenIDConnectProviderThumbprint(accountID, input)
}

// TagOpenIDConnectProvider implements the IAM TagOpenIDConnectProvider action. It returns
// MissingParameter when OpenIDConnectProviderArn is absent or Tags is empty.
func TagOpenIDConnectProvider(accountID string, input *iam.TagOpenIDConnectProviderInput, svc iamdomain.IAMService) (*iam.TagOpenIDConnectProviderOutput, error) {
	if input.OpenIDConnectProviderArn == nil || *input.OpenIDConnectProviderArn == "" {
		return nil, errors.New(awserrors.ErrorMissingParameter)
	}
	if len(input.Tags) == 0 {
		return nil, errors.New(awserrors.ErrorMissingParameter)
	}
	return svc.TagOpenIDConnectProvider(accountID, input)
}

// UntagOpenIDConnectProvider implements the IAM UntagOpenIDConnectProvider action. It returns
// MissingParameter when OpenIDConnectProviderArn is absent or TagKeys is empty.
func UntagOpenIDConnectProvider(accountID string, input *iam.UntagOpenIDConnectProviderInput, svc iamdomain.IAMService) (*iam.UntagOpenIDConnectProviderOutput, error) {
	if input.OpenIDConnectProviderArn == nil || *input.OpenIDConnectProviderArn == "" {
		return nil, errors.New(awserrors.ErrorMissingParameter)
	}
	if len(input.TagKeys) == 0 {
		return nil, errors.New(awserrors.ErrorMissingParameter)
	}
	return svc.UntagOpenIDConnectProvider(accountID, input)
}

// ListOpenIDConnectProviderTags implements the IAM ListOpenIDConnectProviderTags action, listing
// an OIDC provider's tags. It requires OpenIDConnectProviderArn; results are paged here by Marker
// and MaxItems.
func ListOpenIDConnectProviderTags(accountID string, input *iam.ListOpenIDConnectProviderTagsInput, svc iamdomain.IAMService) (*iam.ListOpenIDConnectProviderTagsOutput, error) {
	if input.OpenIDConnectProviderArn == nil || *input.OpenIDConnectProviderArn == "" {
		return nil, errors.New(awserrors.ErrorMissingParameter)
	}
	p, err := newPager("ListOpenIDConnectProviderTags", input.Marker, input.MaxItems)
	if err != nil {
		return nil, err
	}
	out, err := svc.ListOpenIDConnectProviderTags(accountID, input)
	if err != nil {
		return nil, err
	}
	out.Tags, out.Marker = pageByKey(p, out.Tags, tagKey)
	out.IsTruncated = aws.Bool(out.Marker != nil)
	return out, nil
}
