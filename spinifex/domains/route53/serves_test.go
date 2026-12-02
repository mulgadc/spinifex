package route53_test

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestServesFor(t *testing.T) {
	t.Parallel()
	svc := newService(t)
	_, err := svc.SeedActiveZone(ctx, acctA, "active.example.com", "ref-active")
	require.NoError(t, err)
	createZone(t, svc, acctB, "pending.example.com")

	assert.True(t, svc.ServesFor(ctx, acctA, "active.example.com"), "own ACTIVE zone")
	assert.False(t, svc.ServesFor(ctx, acctA, "pending.example.com"), "another name than the own ACTIVE zone")
	assert.False(t, svc.ServesFor(ctx, acctB, "active.example.com"), "another account's ACTIVE zone")
	assert.False(t, svc.ServesFor(ctx, acctB, "pending.example.com"), "own zone still pending nameservers")
	assert.True(t, svc.ServesFor(ctx, acctB, "spx3.net"), "platform zone")
}
