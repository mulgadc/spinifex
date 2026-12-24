package ssm

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The cases are the examples the SSM user guide gives for its name
// constraints, plus the edges of each limit.
func TestCheckName(t *testing.T) {
	deepest := "/Level-1/L2/L3/L4/L5/L6/L7/L8/L9/L10/L11/L12/L13/L14/parameter-name"
	// The ARN before a name in us-east-2 is 45 characters, leaving 966 for
	// the name itself.
	longest := strings.Repeat("a", maxNameLength-45)
	for _, tc := range []struct {
		name string
		want string
		err  error
	}{
		{name: "MyParameter1", want: "MyParameter1"},
		{name: "/MyParameter2", want: "/MyParameter2"},
		{name: "/Dev/Production/East/Project-ABC/MyParameter", want: "/Dev/Production/East/Project-ABC/MyParameter"},
		{name: "  /padded  ", want: "/padded"},
		{name: deepest, want: deepest},
		{name: longest, want: longest},
		{name: "/a b", err: ErrNameHasSpaces},
		{name: "", err: ErrInvalidName},
		{name: "/", err: ErrInvalidName},
		{name: "/bad:name", err: ErrInvalidName},
		{name: "MyParameter3/L1", err: ErrNameNotFullyQualified},
		{name: "arn:aws:ssm:ap-southeast-2:111122223333:parameter/test/viaarn", err: ErrNameNotFullyQualified},
		{name: "awsTestParameter", err: ErrInvalidName},
		{name: "SSM-testparameter", err: ErrInvalidName},
		{name: "/aws/testparam1", err: ErrInvalidName},
		{name: longest + "a", err: ErrInvalidName},
		{name: "/1/2/3/4/5/6/7/8/9/10/11/12/13/14/15/leaf", want: "/1/2/3/4/5/6/7/8/9/10/11/12/13/14/15/leaf"},
		{name: "/1/2/3/4/5/6/7/8/9/10/11/12/13/14/15/16/leaf", err: ErrHierarchyLevelLimitExceeded},
		{name: "/a/", err: ErrInvalidName},
		{name: "/a//b", err: ErrInvalidName},
	} {
		got, err := CheckName("us-east-2", "111122223333", tc.name)
		if tc.err != nil {
			assert.ErrorIs(t, err, tc.err, tc.name)
			continue
		}
		require.NoError(t, err, tc.name)
		assert.Equal(t, tc.want, got, tc.name)
	}
}

func TestParseReference(t *testing.T) {
	for _, tc := range []struct {
		ref  string
		name string
		sel  Selector
		err  error
	}{
		{ref: "/app/db", name: "/app/db"},
		{ref: "/app/db:3", name: "/app/db", sel: Selector{Version: 3}},
		{ref: "/app/db:prod", name: "/app/db", sel: Selector{Label: "prod"}},
		{ref: "arn:aws:ssm:us-east-2:111122223333:parameter/app/db", name: "/app/db"},
		{ref: "arn:aws:ssm:us-east-2:111122223333:parameter/MyGitHubPassword:2", name: "/MyGitHubPassword", sel: Selector{Version: 2}},
		{ref: "/aws/service/global-infrastructure/regions", name: "/aws/service/global-infrastructure/regions"},
		{ref: "/app/db:0", err: ErrParameterVersionNotFound},
		{ref: "/app/db:", err: ErrParameterVersionNotFound},
		{ref: "/app/db:99999999999999999999", err: ErrParameterVersionNotFound},
		{ref: "/app db", err: ErrNameHasSpaces},
		{ref: ":3", err: ErrInvalidName},
		{ref: "/test/bad#", err: ErrInvalidName},
		{ref: "arn:aws:sqs:us-east-2:111122223333:queue", err: ErrInvalidName},
		{ref: "app/db", err: ErrInvalidName},
		{ref: "/app//db", err: ErrInvalidName},
		{ref: "arn:aws:ssm:us-east-2:999988887777:parameter/app/db", err: ErrInvalidName},
		{ref: "arn:aws:ssm:us-west-2:111122223333:parameter/app/db", err: ErrInvalidName},
	} {
		name, sel, err := ParseReference("us-east-2", "111122223333", tc.ref)
		if tc.err != nil {
			assert.ErrorIs(t, err, tc.err, tc.ref)
			continue
		}
		require.NoError(t, err, tc.ref)
		assert.Equal(t, tc.name, name, tc.ref)
		assert.Equal(t, tc.sel, sel, tc.ref)
	}
}

func TestCheckLabels(t *testing.T) {
	valid, invalid := CheckLabels([]string{
		"Production", "release_1.2-rc", strings.Repeat("l", maxLabelLength),
		"", "1st", "awsLabel", "SSMlabel", "has/slash", "has space", strings.Repeat("l", maxLabelLength+1),
	})
	assert.Equal(t, []string{"Production", "release_1.2-rc", strings.Repeat("l", maxLabelLength)}, valid)
	assert.Len(t, invalid, 7)
}

func TestCheckTags(t *testing.T) {
	valid := [][]Tag{
		nil,
		{{"Owner", "DbAdmin"}},
		{{"Stack", ""}},
		{{"cost centre", "a_b.c:d/e=f+g-h@i"}},
		{{"Région", "Ōsaka 2"}},
		{{strings.Repeat("k", maxTagKeyLength), strings.Repeat("v", maxTagValueLength)}},
		{{strings.Repeat("é", maxTagKeyLength), strings.Repeat("é", maxTagValueLength)}},
	}
	for _, tags := range valid {
		assert.NoError(t, CheckTags(tags), "%v", tags)
	}

	invalid := [][]Tag{
		{{"", "v"}},
		{{strings.Repeat("k", maxTagKeyLength+1), "v"}},
		{{"k", strings.Repeat("v", maxTagValueLength+1)}},
		{{"k#", "v"}},
		{{"k", "v*"}},
		{{"k\n", "v"}},
	}
	for _, tags := range invalid {
		var ve *ValidationError
		assert.ErrorAs(t, CheckTags(tags), &ve, "%q", tags)
	}
}

// The messages AWS returned for put-parameter and remove-tags-from-resource on
// 2026-12-18; see ValidationError for the commands.
func TestCheckTagsMessagesMatchAWS(t *testing.T) {
	long129 := strings.Repeat("0", 129)
	long257 := strings.Repeat("0", 257)
	long256 := strings.Repeat("0", 256)
	cases := []struct {
		tags []Tag
		want string
	}{
		{[]Tag{{"k#", "v"}}, `1 validation error detected: Value 'k#' at 'tags.1.member.key' failed to satisfy constraint: Member must satisfy regular expression pattern: ^([\p{L}\p{Z}\p{N}_.:/=+\-@]*)$`},
		{[]Tag{{long129, "v"}}, "1 validation error detected: Value '" + long129 + "' at 'tags.1.member.key' failed to satisfy constraint: Member must have length less than or equal to 128"},
		{[]Tag{{"k", long257}}, "1 validation error detected: Value '" + long257 + "' at 'tags.1.member.value' failed to satisfy constraint: Member must have length less than or equal to 256"},
		{[]Tag{{"k#", long257}}, "2 validation errors detected: Value '" + long257 + "' at 'tags.1.member.value' failed to satisfy constraint: Member must have length less than or equal to 256; Value 'k#' at 'tags.1.member.key' failed to satisfy constraint: Member must satisfy regular expression pattern: ^([\\p{L}\\p{Z}\\p{N}_.:/=+\\-@]*)$"},
		{[]Tag{{"a#", "v"}, {"b#", "v"}}, "2 validation errors detected: Value 'a#' at 'tags.1.member.key' failed to satisfy constraint: Member must satisfy regular expression pattern: ^([\\p{L}\\p{Z}\\p{N}_.:/=+\\-@]*)$; Value 'b#' at 'tags.2.member.key' failed to satisfy constraint: Member must satisfy regular expression pattern: ^([\\p{L}\\p{Z}\\p{N}_.:/=+\\-@]*)$"},
		{[]Tag{{"k", long256 + "#"}}, "2 validation errors detected: Value '" + long256 + "#' at 'tags.1.member.value' failed to satisfy constraint: Member must satisfy regular expression pattern: ^([\\p{L}\\p{Z}\\p{N}_.:/=+\\-@]*)$; Value '" + long256 + "#' at 'tags.1.member.value' failed to satisfy constraint: Member must have length less than or equal to 256"},
	}
	for _, c := range cases {
		err := CheckTags(c.tags)
		require.Error(t, err)
		assert.Equal(t, c.want, err.Error())
	}
}

func TestCheckTagsLocatesEachFailure(t *testing.T) {
	var ve *ValidationError
	require.ErrorAs(t, CheckTags([]Tag{{"ok", "ok"}, {"ok", "bad*"}, {"bad#", "ok"}}), &ve)
	assert.Equal(t, []Violation{
		{Value: "bad*", Location: "tags.2.member.value", Constraint: "satisfy regular expression pattern: " + tagPatternText},
		{Value: "bad#", Location: "tags.3.member.key", Constraint: "satisfy regular expression pattern: " + tagPatternText},
	}, ve.Violations)
	assert.True(t, strings.HasPrefix(ve.Error(), "2 validation errors detected: "))
}

func TestCheckTagKeys(t *testing.T) {
	require.NoError(t, CheckTagKeys([]string{"Owner", "cost centre"}))
	want := `1 validation error detected: Value at 'tagKeys' failed to satisfy constraint: Member must satisfy constraint: [Member must have length less than or equal to 128, Member must have length greater than or equal to 1, Member must satisfy regular expression pattern: ^([\p{L}\p{Z}\p{N}_.:/=+\-@]*)$]`
	for _, keys := range [][]string{{"k#"}, {"Owner", ""}, {strings.Repeat("k", maxTagKeyLength+1)}, {"a#", "b#"}} {
		err := CheckTagKeys(keys)
		require.Error(t, err, "%q", keys)
		assert.Equal(t, want, err.Error(), "%q", keys)
	}
}
