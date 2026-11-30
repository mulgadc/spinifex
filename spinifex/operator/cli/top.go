package cli

import (
	"context"
	"encoding/json"
	"fmt"
	"github.com/mulgadc/spinifex/spinifex/foundation/messaging/nats"
	"maps"
	"os"
	"slices"
	"strconv"
	"time"

	clusterv1 "github.com/mulgadc/spinifex/contracts/cluster/v1"
	"github.com/pterm/pterm"
	"github.com/spf13/cobra"
)

var topCmd = &cobra.Command{
	Use:   "top",
	Short: "Display cluster resource usage",
	Long:  `Display resource usage (CPU, memory) for cluster nodes.`,
}

var topNodesCmd = &cobra.Command{
	Use:   "nodes",
	Short: "Display resource usage per node",
	Long:  `Display CPU and memory usage per node, plus a summary of available instance types across the cluster.`,
	Run:   runTopNodes,
}

func init() {
	rootCmd.AddCommand(topCmd)
	topCmd.AddCommand(topNodesCmd)

	topCmd.PersistentFlags().Duration("timeout", 3*time.Second, "Timeout for collecting responses from nodes")
}

func runTopNodes(cmd *cobra.Command, args []string) {
	cfg, nc, err := loadConfigAndConnect()
	if err != nil {
		fmt.Fprintf(os.Stderr, "Error: %v\n", err)
		os.Exit(1)
	}
	defer nc.Close()

	timeout, _ := cmd.Flags().GetDuration("timeout")
	frames, _, err := natsmsg.Gather(context.Background(), nc, clusterv1.NodeStatusSubject, nil, natsmsg.GatherOpts{Timeout: timeout})
	if err != nil {
		fmt.Fprintf(os.Stderr, "Error: %v\n", err)
		os.Exit(1)
	}

	respondedNodes := make(map[string]clusterv1.NodeStatusResponse)
	for _, frame := range frames {
		var resp clusterv1.NodeStatusResponse
		if err := json.Unmarshal(frame.Data, &resp); err != nil {
			continue
		}
		respondedNodes[resp.Node] = resp
	}

	// Node resource table: union of config-known nodes + NATS responders
	nodeSet := make(map[string]struct{})
	for name := range cfg.Nodes {
		nodeSet[name] = struct{}{}
	}
	for name := range respondedNodes {
		nodeSet[name] = struct{}{}
	}
	nodeNames := slices.Sorted(maps.Keys(nodeSet))

	nodeTable := pterm.TableData{
		{"NAME", "CPU (used/total)", "MEM (used/total)", "GPU (used/total)", "VMs"},
	}

	// Aggregate instance type capacity across all nodes
	capacityMap := make(map[string]*aggregatedCap)

	for _, name := range nodeNames {
		if resp, ok := respondedNodes[name]; ok {
			gpuCol := "-"
			if resp.GPUPassthrough {
				gpuCol = fmt.Sprintf("%d/%d", resp.AllocGPUs, resp.TotalGPUs)
			} else if resp.GPUCapable {
				gpuCol = fmt.Sprintf("0/%d*", len(resp.GPUModels))
			}
			nodeTable = append(nodeTable, []string{
				resp.Node,
				fmt.Sprintf("%d/%d", resp.AllocVCPU, resp.TotalVCPU),
				fmt.Sprintf("%s/%s", formatMemGB(resp.AllocMemGB), formatMemGB(resp.TotalMemGB)),
				gpuCol,
				strconv.Itoa(resp.VMCount),
			})

			for _, cap := range resp.InstanceTypes {
				if agg, ok := capacityMap[cap.Name]; ok {
					agg.Available += cap.Available
				} else {
					capacityMap[cap.Name] = &aggregatedCap{
						VCPU:      cap.VCPU,
						MemoryGB:  cap.MemoryGB,
						Available: cap.Available,
					}
				}
			}
		} else {
			nodeTable = append(nodeTable, []string{
				name,
				"-",
				"-",
				"-",
				"-",
			})
		}
	}

	// Render discards its write error, so write the table here to fail on it.
	rendered, err := pterm.DefaultTable.WithHasHeader().WithLeftAlignment().WithData(nodeTable).Srender()
	if err == nil {
		_, err = fmt.Fprintln(os.Stdout, rendered)
	}
	if err != nil {
		fmt.Fprintf(os.Stderr, "Error: render table: %v\n", err)
		os.Exit(1)
	}

	// Instance type capacity summary
	if len(capacityMap) == 0 {
		return
	}

	fmt.Println()

	capNames := slices.Sorted(maps.Keys(capacityMap))

	capTable := pterm.TableData{
		{"INSTANCE TYPE", "AVAILABLE", "VCPU", "MEMORY"},
	}

	for _, name := range capNames {
		agg := capacityMap[name]
		capTable = append(capTable, []string{
			name,
			strconv.Itoa(agg.Available),
			strconv.Itoa(agg.VCPU),
			formatMemGB(agg.MemoryGB),
		})
	}

	// Render discards its write error, so write the table here to fail on it.
	rendered, err = pterm.DefaultTable.WithHasHeader().WithLeftAlignment().WithData(capTable).Srender()
	if err == nil {
		_, err = fmt.Fprintln(os.Stdout, rendered)
	}
	if err != nil {
		fmt.Fprintf(os.Stderr, "Error: render table: %v\n", err)
		os.Exit(1)
	}
}

type aggregatedCap struct {
	VCPU      int
	MemoryGB  float64
	Available int
}
