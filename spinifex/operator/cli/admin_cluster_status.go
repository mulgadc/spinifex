package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"slices"
	"time"

	"github.com/mulgadc/spinifex/spinifex/runtime/daemon"
	"github.com/nats-io/nats.go/jetstream"
	"github.com/spf13/cobra"
)

var clusterStatusCmd = &cobra.Command{
	Use:   "status",
	Short: "Show the formation's release build and each node's state",
	Long: `status prints the release build the formation records, then for each configured
node its build, heartbeat age and whether its gateway endpoint checks pass
(or why it has no usable heartbeat). It only reads.`,
	Run: runClusterStatus,
}

func init() {
	clusterCmd.AddCommand(clusterStatusCmd)
}

// nodeReport is what status shows for one configured node.
type nodeReport struct {
	Node          string
	HasHeartbeat  bool
	HeartbeatNote string // why there is no usable heartbeat
	Build         string
	BeatAge       time.Duration
	Ready         bool
}

func runClusterStatus(_ *cobra.Command, _ []string) {
	cfg, nc, err := loadConfigAndConnect()
	if err != nil {
		fmt.Fprintf(os.Stderr, "Error: %v\n", err)
		os.Exit(1)
	}
	defer nc.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	jsm, err := daemon.NewJetStreamManager(nc)
	if err != nil {
		fmt.Fprintf(os.Stderr, "Error: %v\n", err)
		os.Exit(1)
	}
	store, err := jsm.AttachReleaseBuild(ctx)
	if err != nil {
		fmt.Fprintf(os.Stderr, "Error: %v\n", err)
		os.Exit(1)
	}
	recorded, _, err := store.Read(ctx)
	if err != nil {
		fmt.Fprintf(os.Stderr, "Error: %v\n", err)
		os.Exit(1)
	}

	nodes := slices.Sorted(maps.Keys(cfg.Nodes))
	now := time.Now()
	reports := make([]nodeReport, len(nodes))
	for i, node := range nodes {
		reports[i] = nodeReport{Node: node}
		h, herr := jsm.ReadHeartbeatContext(ctx, node)
		switch {
		case errors.Is(herr, jetstream.ErrKeyNotFound):
			reports[i].HeartbeatNote = "no heartbeat"
		case herr != nil:
			reports[i].HeartbeatNote = "heartbeat unreadable: " + herr.Error()
		default:
			written, perr := time.Parse(time.RFC3339, h.Timestamp)
			if perr != nil {
				reports[i].HeartbeatNote = "heartbeat timestamp unreadable"
				break
			}
			reports[i].HasHeartbeat = true
			reports[i].Build = h.Build
			reports[i].BeatAge = now.Sub(written)
			reports[i].Ready = h.GatewayEndpointsReady
		}
	}
	renderClusterStatus(os.Stdout, recorded, reports)
}

// renderClusterStatus prints the record, then one line per node.
func renderClusterStatus(w io.Writer, recorded string, reports []nodeReport) {
	if recorded == "" {
		recorded = "none"
	}
	fmt.Fprintf(w, "Release build: %s\n", recorded)
	fmt.Fprintln(w, "Nodes:")
	for _, r := range reports {
		fmt.Fprintf(w, "  %s: %s\n", r.Node, nodeText(r))
	}
}

func nodeText(r nodeReport) string {
	if !r.HasHeartbeat {
		return r.HeartbeatNote
	}
	build := r.Build
	if build == "" {
		build = "unknown (a release from before the build check)"
	}
	ready := "not ready"
	if r.Ready {
		ready = "ready"
	}
	return fmt.Sprintf("build %s, heartbeat age %s, gateway endpoints %s", build, r.BeatAge.Round(time.Second), ready)
}
