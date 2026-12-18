package awsapi_test

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/mulgadc/spinifex/spinifex/domains/lambda/awsapi"
	"github.com/mulgadc/spinifex/spinifex/domains/lambda/function"
	"github.com/stretchr/testify/assert"
)

var aliasActions = []string{"CreateAlias", "DeleteAlias", "GetAlias", "ListAliases", "UpdateAlias"}

// The alias routes follow Deps.Aliases alone, not Deps.Versions.
func TestRegistration_AliasOwnerAddsOnlyAliasActions(t *testing.T) {
	t.Parallel()
	owner := &function.MetaService{}
	plain := awsapi.NewRegistration(awsapi.Deps{})
	versioned := awsapi.NewRegistration(awsapi.Deps{Versions: owner})
	aliased := awsapi.NewRegistration(awsapi.Deps{Aliases: owner})
	both := awsapi.NewRegistration(awsapi.Deps{Versions: owner, Aliases: owner})

	for _, action := range aliasActions {
		assert.NotContains(t, plain.Inventory.Registered, action)
		assert.NotContains(t, versioned.Inventory.Registered, action)
	}
	assert.ElementsMatch(t, append(append([]string{}, aliasActions...), plain.Inventory.Registered...), aliased.Inventory.Registered)
	assert.ElementsMatch(t, append(append([]string{}, aliasActions...), versioned.Inventory.Registered...), both.Inventory.Registered)

	requests := map[string]*http.Request{
		"CreateAlias": httptest.NewRequest(http.MethodPost, "/2015-03-31/functions/hello/aliases", nil),
		"GetAlias":    httptest.NewRequest(http.MethodGet, "/2015-03-31/functions/hello/aliases/live", nil),
		"ListAliases": httptest.NewRequest(http.MethodGet, "/2015-03-31/functions/hello/aliases", nil),
		"UpdateAlias": httptest.NewRequest(http.MethodPut, "/2015-03-31/functions/hello/aliases/live", nil),
		"DeleteAlias": httptest.NewRequest(http.MethodDelete, "/2015-03-31/functions/hello/aliases/live", nil),
	}
	for action, r := range requests {
		assert.Empty(t, versioned.ResolveAction(r), action)
		assert.Equal(t, action, aliased.ResolveAction(r), action)
		assert.Equal(t, action, both.ResolveAction(r), action)
	}
	assert.Empty(t, aliased.ResolveAction(httptest.NewRequest(http.MethodPost, "/2015-03-31/functions/hello/versions", nil)),
		"an alias owner does not route PublishVersion")
}
