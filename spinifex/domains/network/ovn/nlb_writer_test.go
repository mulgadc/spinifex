package ovn_test

import (
	"context"
	"testing"
	"time"

	"github.com/mulgadc/spinifex/spinifex/domains/network/ovn"
	"github.com/mulgadc/spinifex/spinifex/domains/network/ovn/ovntest"
)

// TestNLBWriterKeepsOrdinaryModel connects both clients to the embedded
// schema, which has no Load_Balancer table. The NLB writer must refuse the
// schema while the ordinary client on the same server still connects.
func TestNLBWriterKeepsOrdinaryModel(t *testing.T) {
	nb := ovntest.StartNB(t)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	t.Cleanup(cancel)

	if w, err := ovn.ConnectNLBWriter(ctx, nb.Endpoint); err == nil {
		w.Close()
		t.Fatal("ConnectNLBWriter accepted a schema without Load_Balancer")
	}

	cli := ovn.NewLiveClient(nb.Endpoint)
	if err := cli.Connect(ctx); err != nil {
		t.Fatalf("ordinary Connect after the NLB writer: %v", err)
	}
	t.Cleanup(cli.Close)
}
