package awsapi_test

import (
	"maps"
	"net/http"
	"strconv"
	"testing"

	"github.com/mulgadc/spinifex/spinifex/domains/ssm/awsapi"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestTagActions(t *testing.T) {
	a := newApp(t)
	a.put(t, map[string]any{"Name": "/t", "Type": "String", "Value": "v", "Tags": []map[string]string{{"Key": "a", "Value": "1"}}})
	res := map[string]any{"ResourceType": "Parameter", "ResourceId": "/t"}
	with := func(k string, v any) map[string]any {
		m := map[string]any{k: v}
		maps.Copy(m, res)
		return m
	}

	r := a.call(t, awsapi.OpAddTagsToResource, with("Tags", []map[string]string{{"Key": "b", "Value": "2"}, {"Key": "a", "Value": "one"}}))
	require.Equal(t, http.StatusOK, r.status, r.message)
	assert.Empty(t, r.body)
	assert.Contains(t, a.asked, "AddTagsToResource arn:aws:ssm:ap-southeast-2:111122223333:parameter/t")

	r = a.call(t, awsapi.OpListTagsForResource, res)
	require.Equal(t, http.StatusOK, r.status, r.message)
	assert.Equal(t, []any{
		map[string]any{"Key": "a", "Value": "one"},
		map[string]any{"Key": "b", "Value": "2"},
	}, r.body["TagList"])

	r = a.call(t, awsapi.OpRemoveTagsFromResource, with("TagKeys", []string{"a", "absent"}))
	require.Equal(t, http.StatusOK, r.status, r.message)
	r = a.call(t, awsapi.OpListTagsForResource, res)
	assert.Equal(t, []any{map[string]any{"Key": "b", "Value": "2"}}, r.body["TagList"])

	r = a.call(t, awsapi.OpRemoveTagsFromResource, with("TagKeys", []string{"b"}))
	require.Equal(t, http.StatusOK, r.status, r.message)
	r = a.call(t, awsapi.OpListTagsForResource, res)
	assert.Equal(t, []any{}, r.body["TagList"])
}

func TestTagActionErrors(t *testing.T) {
	a := newApp(t)
	a.put(t, map[string]any{"Name": "/t", "Type": "String", "Value": "v"})

	r := a.call(t, awsapi.OpListTagsForResource, map[string]any{"ResourceType": "Parameter", "ResourceId": "/missing"})
	assert.Equal(t, "InvalidResourceId", r.errorType)
	assert.Contains(t, r.body, "message")
	assert.Empty(t, r.body["message"], "AWS sends InvalidResourceId with an empty message")

	r = a.call(t, awsapi.OpListTagsForResource, map[string]any{"ResourceType": "Document", "ResourceId": "/t"})
	assert.Equal(t, "InvalidResourceId", r.errorType, "AWS finds no Document by a parameter's name")

	r = a.call(t, awsapi.OpListTagsForResource, map[string]any{"ResourceType": "Bogus", "ResourceId": "/t"})
	assert.Equal(t, "ValidationException", r.errorType)
	assert.Equal(t, "1 validation error detected: Value at 'resourceType' failed to satisfy constraint: Member is not a valid resourceType", r.message)

	r = a.call(t, awsapi.OpListTagsForResource, map[string]any{"ResourceType": "Parameter", "ResourceId": "arn:aws:ssm:ap-southeast-2:111122223333:parameter/t"})
	require.Equal(t, http.StatusOK, r.status, r.message)
	assert.Equal(t, []any{}, r.body["TagList"], "an ARN names the parameter")

	r = a.call(t, awsapi.OpListTagsForResource, map[string]any{"ResourceType": "Parameter", "ResourceId": "arn:aws:ssm:us-east-1:111122223333:parameter/t"})
	assert.Equal(t, "InvalidResourceId", r.errorType, "another Region's ARN names nothing")

	r = a.call(t, awsapi.OpRemoveTagsFromResource, map[string]any{"ResourceType": "Parameter", "ResourceId": "/t", "TagKeys": []string{""}})
	assert.Equal(t, "ValidationException", r.errorType)
	assert.Contains(t, r.message, "Value at 'tagKeys' failed to satisfy constraint")

	var tags []map[string]string
	for i := range 51 {
		tags = append(tags, map[string]string{"Key": "k" + strconv.Itoa(i), "Value": "v"})
	}
	r = a.call(t, awsapi.OpAddTagsToResource, map[string]any{"ResourceType": "Parameter", "ResourceId": "/t", "Tags": tags})
	assert.Equal(t, "TooManyTagsError", r.errorType)
	assert.Contains(t, r.body, "message")
	assert.Empty(t, r.body["message"])

	r = a.call(t, awsapi.OpAddTagsToResource, map[string]any{"ResourceType": "Parameter", "ResourceId": "/t", "Tags": []map[string]string{{"Key": "bad key!"}}})
	assert.Equal(t, "ValidationException", r.errorType)
	assert.Contains(t, r.message, "at 'tags.1.member.value' failed to satisfy constraint: Member must not be null")
}
