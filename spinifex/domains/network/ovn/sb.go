package ovn

import (
	"context"
	"fmt"
	"log/slog"
	"sync"

	"github.com/cenkalti/backoff/v4"
	"github.com/mulgadc/spinifex/spinifex/bootstrap/config"
	"github.com/mulgadc/spinifex/spinifex/domains/network/ovn/sbdb"
	"github.com/ovn-kubernetes/libovsdb/cache"
	"github.com/ovn-kubernetes/libovsdb/client"
	"github.com/ovn-kubernetes/libovsdb/model"
)

// SBClient reads the OVN Southbound database from a monitored client cache.
type SBClient struct {
	endpoint string

	mu       sync.Mutex
	client   client.Client
	onChange func()
}

func NewSBClient(endpoint string) *SBClient {
	return &SBClient{endpoint: endpoint}
}

// Connect opens the connection and monitors the modelled columns. A later
// network loss is retried by the client itself.
func (c *SBClient) Connect(ctx context.Context) error {
	dbModel, err := sbdb.FullDatabaseModel()
	if err != nil {
		return fmt.Errorf("failed to create database model: %w", err)
	}
	bo := backoff.NewExponentialBackOff(
		backoff.WithMaxElapsedTime(0),
		backoff.WithMaxInterval(reconnectMaxInterval),
	)
	endpoints := config.ParseEndpoints(c.endpoint)
	if len(endpoints) == 0 {
		endpoints = []string{c.endpoint}
	}
	opts := make([]client.Option, 0, len(endpoints)+1)
	for _, ep := range endpoints {
		opts = append(opts, client.WithEndpoint(ep))
	}
	opts = append(opts, client.WithInactivityCheck(inactivityTimeout, reconnectTimeout, bo))
	cli, err := client.NewOVSDBClient(dbModel, opts...)
	if err != nil {
		return fmt.Errorf("failed to create OVSDB client: %w", err)
	}
	if err := cli.Connect(ctx); err != nil {
		return fmt.Errorf("failed to connect to OVN SB DB at %s: %w", c.endpoint, err)
	}
	cli.Cache().AddEventHandler(&cache.EventHandlerFuncs{
		AddFunc:    func(table string, _ model.Model) { c.changed(table) },
		UpdateFunc: func(table string, _, _ model.Model) { c.changed(table) },
		DeleteFunc: func(table string, _ model.Model) { c.changed(table) },
	})
	monitor := cli.NewMonitor()
	monitor.Tables = modelledTableMonitors(dbModel)
	if _, err := cli.Monitor(ctx, monitor); err != nil {
		cli.Close()
		return fmt.Errorf("failed to monitor OVN SB DB: %w", err)
	}
	c.mu.Lock()
	c.client = cli
	c.mu.Unlock()
	slog.Info("Connected to OVN SB DB", "endpoint", c.endpoint)
	return nil
}

// SetOnChange registers f to run after each Service_Monitor row change. f runs
// on the cache event goroutine, so it must not block.
func (c *SBClient) SetOnChange(f func()) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.onChange = f
}

func (c *SBClient) changed(table string) {
	if table != sbdb.ServiceMonitorTable {
		return
	}
	c.mu.Lock()
	f := c.onChange
	c.mu.Unlock()
	if f != nil {
		f()
	}
}

func (c *SBClient) Close() {
	c.mu.Lock()
	cli := c.client
	c.client = nil
	c.mu.Unlock()
	if cli != nil {
		cli.Close()
		slog.Info("Disconnected from OVN SB DB")
	}
}

// Connected reports whether Connect succeeded and the client is open. It is
// false while the client is reconnecting.
func (c *SBClient) Connected() bool {
	c.mu.Lock()
	cli := c.client
	c.mu.Unlock()
	return cli != nil && cli.Connected()
}

// ServiceMonitors lists the Service_Monitor rows of the client cache.
func (c *SBClient) ServiceMonitors(ctx context.Context) ([]sbdb.ServiceMonitor, error) {
	c.mu.Lock()
	cli := c.client
	c.mu.Unlock()
	if cli == nil {
		return nil, fmt.Errorf("OVN SB DB is not connected")
	}
	var rows []sbdb.ServiceMonitor
	if err := cli.List(ctx, &rows); err != nil {
		return nil, fmt.Errorf("list service monitors: %w", err)
	}
	return rows, nil
}
