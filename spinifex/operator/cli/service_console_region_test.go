package cli_test

import (
	"testing"

	"github.com/mulgadc/spinifex/spinifex/bootstrap/config"
	"github.com/mulgadc/spinifex/spinifex/operator/cli"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestConsoleRegion_ReadsTheServingNode(t *testing.T) {
	cfg := &config.ClusterConfig{
		Node: "node2",
		Nodes: map[string]config.Config{
			"node1": {Region: "us-east-1"},
			"node2": {Region: "us-west-1"},
		},
	}

	region, err := cli.ConsoleRegion(cfg)

	require.NoError(t, err)
	assert.Equal(t, "us-west-1", region)
}

// Serving a default would sign with a region awsgw does not verify against.
func TestConsoleRegion_FailsWhenNodeHasNoRegion(t *testing.T) {
	cfg := &config.ClusterConfig{
		Node:  "node1",
		Nodes: map[string]config.Config{"node1": {}},
	}

	_, err := cli.ConsoleRegion(cfg)

	require.Error(t, err)
	assert.Contains(t, err.Error(), "node1")
}

func TestConsoleRegion_FailsWhenNodeIsAbsent(t *testing.T) {
	_, err := cli.ConsoleRegion(&config.ClusterConfig{Node: "ghost"})

	require.Error(t, err)
}

// The console follows the node switch that starts the migration API, so the
// two cannot disagree on one node.
func TestConsoleMigrationEnabled_ReadsTheServingNode(t *testing.T) {
	cfg := &config.ClusterConfig{
		Node: "node2",
		Nodes: map[string]config.Config{
			"node1": {Migration: config.MigrationConfig{Enabled: false}},
			"node2": {Migration: config.MigrationConfig{Enabled: true}},
		},
	}

	assert.True(t, cli.ConsoleMigrationEnabled(cfg))

	cfg.Node = "node1"
	assert.False(t, cli.ConsoleMigrationEnabled(cfg))
}

func TestConsoleMigrationEnabled_OffWithoutTheSection(t *testing.T) {
	cfg := &config.ClusterConfig{
		Node:  "node1",
		Nodes: map[string]config.Config{"node1": {Region: "us-west-1"}},
	}

	assert.False(t, cli.ConsoleMigrationEnabled(cfg))
}
