package connect

import (
	"bytes"
	"crypto/x509/pkix"
	"fmt"
	"strings"
	"text/template"

	"github.com/mulgadc/spinifex/spinifex/domains/migration/issuer"
)

// Role name prefixes; the connection ID follows.
const (
	DiscoveryRolePrefix = "SpinifexMigrationDiscovery-"
	DataRolePrefix      = "SpinifexMigrationData-"
)

// SnapshotTagKey marks the snapshots that the data role makes and may delete.
const SnapshotTagKey = "spinifex-migration"

// TemplateInput is everything one connection's template bakes in.
type TemplateInput struct {
	ConnectionID string
	Subject      issuer.Subject
	CACertPEM    string
}

// connectTemplate needs no parameters. Every value in it is a token that the
// subject check or the PEM encoder has already restricted.
var connectTemplate = template.Must(template.New("connect").Parse(`AWSTemplateFormatVersion: "2010-09-09"
Description: >-
  Spinifex migration connection {{.ConnectionID}}. Grants Spinifex two
  read-only roles through IAM Roles Anywhere: discovery, and data copy that may
  only create and delete its own tagged snapshots. Paste the ConnectionCode
  output into the Spinifex console. Delete the stack to revoke access.
Resources:
  TrustAnchor:
    Type: AWS::RolesAnywhere::TrustAnchor
    Properties:
      Name: "spinifex-{{.ConnectionID}}"
      Enabled: true
      Source:
        SourceType: CERTIFICATE_BUNDLE
        SourceData:
          X509CertificateData: |
{{.IndentedPEM}}
  DiscoveryRole:
    Type: AWS::IAM::Role
    Properties:
      RoleName: "{{.RoleName}}"
      Description: "Spinifex migration discovery for connection {{.ConnectionID}}: read-only describe of EC2, ELB, Auto Scaling, IAM and S3 configuration"
      AssumeRolePolicyDocument:
        Version: "2012-10-17"
        Statement:
          - Effect: Allow
            Principal:
              Service: rolesanywhere.amazonaws.com
            Action:
              - sts:AssumeRole
              - sts:TagSession
              - sts:SetSourceIdentity
            Condition:
              ArnEquals:
                aws:SourceArn: !GetAtt TrustAnchor.TrustAnchorArn
              StringEquals:
                aws:PrincipalTag/x509Subject/CN: "{{.CN}}"
                aws:PrincipalTag/x509Subject/OU: "{{.OU}}"
                aws:PrincipalTag/x509Subject/O: "{{.O}}"
      Policies:
        - PolicyName: discovery
          PolicyDocument:
            Version: "2012-10-17"
            Statement:
              - Sid: Ec2Describe
                Effect: Allow
                Action:
                  - ec2:DescribeVpcs
                  - ec2:DescribeVpcAttribute
                  - ec2:DescribeSubnets
                  - ec2:DescribeRouteTables
                  - ec2:DescribeInternetGateways
                  - ec2:DescribeNatGateways
                  - ec2:DescribeAddresses
                  - ec2:DescribeSecurityGroups
                  - ec2:DescribeSecurityGroupRules
                  - ec2:DescribeKeyPairs
                  - ec2:DescribeInstances
                  - ec2:DescribeInstanceAttribute
                  - ec2:DescribeVolumes
                  - ec2:DescribeImages
                  - ec2:DescribeNetworkInterfaces
                  - ec2:DescribeAvailabilityZones
                  - ec2:DescribeInstanceConnectEndpoints
                  - ec2:DescribeVpcEndpoints
                  - ec2:DescribeTags
                Resource: "*"
              - Sid: ElbDescribe
                Effect: Allow
                Action: elasticloadbalancing:Describe*
                Resource: "*"
              - Sid: AsgDescribe
                Effect: Allow
                Action: autoscaling:Describe*
                Resource: "*"
              - Sid: IamRead
                Effect: Allow
                Action:
                  - iam:GetRole
                  - iam:GetInstanceProfile
                  - iam:ListAttachedRolePolicies
                  - iam:ListRolePolicies
                  - iam:GetRolePolicy
                  - iam:GetPolicy
                  - iam:GetPolicyVersion
                Resource: "*"
              - Sid: S3Config
                Effect: Allow
                Action:
                  - s3:ListAllMyBuckets
                  - s3:GetBucketLocation
                  - s3:GetBucketVersioning
                  - s3:GetBucketTagging
                  - s3:GetEncryptionConfiguration
                  - s3:GetLifecycleConfiguration
                  - s3:GetBucketCORS
                  - s3:GetBucketWebsite
                  - s3:GetBucketPublicAccessBlock
                  - s3:GetBucketOwnershipControls
                  - s3:GetBucketPolicy
                  - s3:GetBucketAcl
                Resource: "*"
  DataRole:
    Type: AWS::IAM::Role
    Properties:
      RoleName: "{{.DataRoleName}}"
      Description: "Spinifex migration data copy for connection {{.ConnectionID}}: reads EBS snapshots and S3 objects; creates and deletes only snapshots tagged {{.TagKey}}={{.ConnectionID}}"
      AssumeRolePolicyDocument:
        Version: "2012-10-17"
        Statement:
          - Effect: Allow
            Principal:
              Service: rolesanywhere.amazonaws.com
            Action:
              - sts:AssumeRole
              - sts:TagSession
              - sts:SetSourceIdentity
            Condition:
              ArnEquals:
                aws:SourceArn: !GetAtt TrustAnchor.TrustAnchorArn
              StringEquals:
                aws:PrincipalTag/x509Subject/CN: "{{.CN}}"
                aws:PrincipalTag/x509Subject/OU: "{{.OU}}"
                aws:PrincipalTag/x509Subject/O: "{{.O}}"
      Policies:
        - PolicyName: data-copy
          PolicyDocument:
            Version: "2012-10-17"
            Statement:
              - Sid: EbsDirectRead
                Effect: Allow
                Action:
                  - ebs:ListSnapshotBlocks
                  - ebs:GetSnapshotBlock
                Resource: "*"
              - Sid: SnapshotFromVolume
                Effect: Allow
                Action: ec2:CreateSnapshot
                Resource: "arn:aws:ec2:*:*:volume/*"
              - Sid: SnapshotTagged
                Effect: Allow
                Action: ec2:CreateSnapshot
                Resource: "arn:aws:ec2:*::snapshot/*"
                Condition:
                  StringEquals:
                    aws:RequestTag/{{.TagKey}}: "{{.ConnectionID}}"
              - Sid: TagOnCreateOnly
                Effect: Allow
                Action: ec2:CreateTags
                Resource: "arn:aws:ec2:*::snapshot/*"
                Condition:
                  StringEquals:
                    ec2:CreateAction: CreateSnapshot
              - Sid: DeleteOwnSnapshots
                Effect: Allow
                Action: ec2:DeleteSnapshot
                Resource: "arn:aws:ec2:*::snapshot/*"
                Condition:
                  StringEquals:
                    aws:ResourceTag/{{.TagKey}}: "{{.ConnectionID}}"
              - Sid: SnapshotRead
                Effect: Allow
                Action: ec2:DescribeSnapshots
                Resource: "*"
              - Sid: S3Read
                Effect: Allow
                Action:
                  - s3:GetObject
                  - s3:GetObjectTagging
                  - s3:ListBucket
                  - s3:GetBucketLocation
                Resource:
                  - "arn:aws:s3:::*"
                  - "arn:aws:s3:::*/*"
  Profile:
    Type: AWS::RolesAnywhere::Profile
    Properties:
      Name: "spinifex-{{.ConnectionID}}"
      Enabled: true
      DurationSeconds: {{.Duration}}
      RoleArns:
        - !GetAtt DiscoveryRole.Arn
        - !GetAtt DataRole.Arn
Outputs:
  ConnectionCode:
    Description: Paste this value into the Spinifex console.
    Value: !Join
      - ""
      - - "{{.Prefix}}"
        - Fn::Base64: !Sub '{"r":"${AWS::Region}","ta":"${TrustAnchor.TrustAnchorArn}","p":"${Profile.ProfileArn}","d":"${DiscoveryRole.Arn}","x":"${DataRole.Arn}"}'
`))

// RenderTemplate returns the CloudFormation template for one connection.
func RenderTemplate(in TemplateInput) (string, error) {
	name, err := in.Subject.Name()
	if err != nil {
		return "", err
	}
	if in.Subject.ConnectionID != in.ConnectionID {
		return "", fmt.Errorf("connect template: subject is for another connection")
	}
	pemText := strings.TrimSpace(in.CACertPEM)
	if !strings.HasPrefix(pemText, "-----BEGIN CERTIFICATE-----") {
		return "", fmt.Errorf("connect template: CA certificate PEM required")
	}
	var indented strings.Builder
	for line := range strings.SplitSeq(pemText, "\n") {
		indented.WriteString("            " + strings.TrimSpace(line) + "\n")
	}
	var out bytes.Buffer
	err = connectTemplate.Execute(&out, map[string]any{
		"ConnectionID": in.ConnectionID,
		"RoleName":     DiscoveryRolePrefix + in.ConnectionID,
		"DataRoleName": DataRolePrefix + in.ConnectionID,
		"TagKey":       SnapshotTagKey,
		"IndentedPEM":  strings.TrimSuffix(indented.String(), "\n"),
		"CN":           name.CommonName,
		"OU":           first(name.OrganizationalUnit),
		"O":            first(name.Organization),
		"Duration":     issuer.SessionDurationSeconds,
		"Prefix":       CodePrefix,
	})
	if err != nil {
		return "", fmt.Errorf("connect template: %w", err)
	}
	return out.String(), nil
}

// SubjectString is the certificate subject as the console shows it.
func SubjectString(name pkix.Name) string {
	return fmt.Sprintf("CN=%s, OU=%s, O=%s", name.CommonName, first(name.OrganizationalUnit), first(name.Organization))
}

func first(v []string) string {
	if len(v) == 0 {
		return ""
	}
	return v[0]
}
