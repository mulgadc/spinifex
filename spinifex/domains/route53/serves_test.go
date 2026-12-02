package route53_test

import (
	"strings"
	"testing"

	"github.com/aws/aws-sdk-go/aws"
	r53 "github.com/aws/aws-sdk-go/service/route53"
	"github.com/mulgadc/spinifex/spinifex/domains/route53"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func publish(t *testing.T, svc *route53.Service, account, id, apex string) {
	t.Helper()
	require.NoError(t, svc.Store().SetPublished(ctx, &route53.PublishedZone{
		Apex: apex, AccountID: account, ZoneID: strings.TrimPrefix(id, "/hostedzone/"),
	}))
}

func TestServesFor(t *testing.T) {
	t.Parallel()
	svc := newService(t)
	active, err := svc.SeedActiveZone(ctx, acctA, "active.example.com", "ref-active")
	require.NoError(t, err)
	publish(t, svc, acctA, active, "active.example.com")
	_, err = svc.SeedActiveZone(ctx, acctA, "unpublished.example.com", "ref-unpublished")
	require.NoError(t, err)
	pending := createZone(t, svc, acctB, "pending.example.com")
	publish(t, svc, acctB, pending, "pending.example.com")

	assert.True(t, svc.ServesFor(ctx, acctA, "active.example.com"), "own ACTIVE zone")
	assert.True(t, svc.ServesFor(ctx, acctA, "Active.Example.com."), "own ACTIVE zone, unnormalized")
	assert.False(t, svc.ServesFor(ctx, acctA, "pending.example.com"), "zone published for another account")
	assert.False(t, svc.ServesFor(ctx, acctB, "active.example.com"), "another account's ACTIVE zone")
	assert.False(t, svc.ServesFor(ctx, acctB, "pending.example.com"), "own zone published but not ACTIVE")
	assert.False(t, svc.ServesFor(ctx, acctA, "unpublished.example.com"), "own ACTIVE zone that northstar does not serve yet")
	assert.False(t, svc.ServesFor(ctx, acctA, "bad name.example.com"), "invalid zone name")
	assert.True(t, svc.ServesFor(ctx, acctB, "spx3.net"), "platform zone")
}

func TestServesFor_PublishedZoneDeleted(t *testing.T) {
	t.Parallel()
	svc := newService(t)
	id := createZone(t, svc, acctA, "gone.example.com")
	publish(t, svc, acctA, id, "gone.example.com")
	_, err := svc.DeleteHostedZone(ctx, &r53.DeleteHostedZoneInput{Id: aws.String(id)}, acctA)
	require.NoError(t, err)

	assert.False(t, svc.ServesFor(ctx, acctA, "gone.example.com"), "published record outlives its zone until withdrawn")
}
