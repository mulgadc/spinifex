package connect

import (
	"bytes"
	"compress/gzip"
	"encoding/base64"
	"fmt"
	"regexp"
	"strings"
)

var stackIDRe = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9-]{0,63}$`)

// StackName is the CloudFormation stack name that holds one connection.
func StackName(connectionID string) string {
	return "spinifex-migration-" + connectionID
}

// ValidRegion reports whether s looks like an AWS region name.
func ValidRegion(s string) bool { return regionPattern.MatchString(s) }

// CloudShellCommand returns one shell line for AWS CloudShell. It rebuilds the
// template from gzip and base64, deploys the stack and prints the code only.
// Deploy is idempotent, so the customer may run the line again.
func CloudShellCommand(connectionID, region, templateBody string) (string, error) {
	if !stackIDRe.MatchString(connectionID) {
		return "", fmt.Errorf("cloudshell command: bad connection ID")
	}
	if !ValidRegion(region) {
		return "", fmt.Errorf("cloudshell command: bad region")
	}
	var zipped bytes.Buffer
	zw, err := gzip.NewWriterLevel(&zipped, gzip.BestCompression)
	if err != nil {
		return "", err
	}
	if _, err := zw.Write([]byte(templateBody)); err != nil {
		return "", err
	}
	if err := zw.Close(); err != nil {
		return "", err
	}
	stack := StackName(connectionID)
	var b strings.Builder
	b.WriteString("f=$(mktemp) && echo '")
	b.WriteString(base64.StdEncoding.EncodeToString(zipped.Bytes()))
	b.WriteString("' | base64 -d | gunzip > \"$f\" && aws cloudformation deploy --region " + region)
	b.WriteString(" --stack-name " + stack + " --template-file \"$f\" --capabilities CAPABILITY_NAMED_IAM")
	b.WriteString(" --no-fail-on-empty-changeset >&2 && aws cloudformation describe-stacks --region " + region)
	b.WriteString(" --stack-name " + stack + " --query \"Stacks[0].Outputs[?OutputKey=='ConnectionCode'].OutputValue\" --output text")
	b.WriteString(" || { echo 'Spinifex connect failed. Read the error above. If the stack is in ROLLBACK_COMPLETE, delete it in CloudFormation and run this again.' >&2; false; }")
	return b.String(), nil
}
