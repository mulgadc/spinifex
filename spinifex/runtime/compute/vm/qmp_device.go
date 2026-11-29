package vm

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"sync"

	"github.com/mulgadc/spinifex/spinifex/runtime/compute/qmp"
)

// DeviceController abstracts the QMP surface the ENI hot-plug pipeline uses:
// device_add / device_del / netdev_add / netdev_del / query-pci.
// QMPDeviceController is the production backend; StubDeviceController is for tests.
type DeviceController interface {
	DeviceAdd(args map[string]any) error
	DeviceDel(deviceID string) error
	NetdevAdd(args map[string]any) error
	NetdevDel(netdevID string) error
	QueryPCI() ([]PCIDevice, error)
	// DeviceListProperties returns the property names the RUNNING QEMU's
	// device model accepts for typename, so a hot-plug never sends a
	// property the surviving process predates.
	DeviceListProperties(typename string) ([]string, error)
}

// PCIDevice is the trimmed projection of QEMU's query-pci response used by
// the hot-plug pipeline to confirm device materialization (QDevID field).
type PCIDevice struct {
	Bus    int    `json:"bus"`
	Slot   int    `json:"slot"`
	QDevID string `json:"qdev_id,omitempty"`
}

// QMPDeviceController is the production DeviceController for a live QEMU instance.
type QMPDeviceController struct {
	ctx        context.Context // request trace parent; nil means background
	client     *qmp.QMPClient
	instanceID string
}

var _ DeviceController = (*QMPDeviceController)(nil)

// NewQMPDeviceController returns a DeviceController issuing commands over
// client for instanceID. Its QMP spans start from Background until bound.
func NewQMPDeviceController(client *qmp.QMPClient, instanceID string) *QMPDeviceController {
	return &QMPDeviceController{client: client, instanceID: instanceID}
}

// commandContext returns the bound request context, or Background for
// controllers created on non-request paths.
func (c *QMPDeviceController) commandContext() context.Context {
	if c.ctx != nil {
		return c.ctx
	}
	return context.Background()
}

// bindDeviceContext parents a QMPDeviceController's QMP spans on ctx so they
// join the caller's trace. Stub controllers pass through unchanged.
func bindDeviceContext(ctx context.Context, dc DeviceController) DeviceController {
	if c, ok := dc.(*QMPDeviceController); ok {
		c.ctx = ctx
	}
	return dc
}

func (c *QMPDeviceController) DeviceAdd(args map[string]any) error {
	_, err := sendQMPCommand(c.commandContext(), c.client, qmp.QMPCommand{Execute: "device_add", Arguments: args}, c.instanceID)
	return err
}

func (c *QMPDeviceController) DeviceDel(deviceID string) error {
	_, err := sendQMPCommand(c.commandContext(), c.client, qmp.QMPCommand{
		Execute:   "device_del",
		Arguments: map[string]any{"id": deviceID},
	}, c.instanceID)
	return err
}

func (c *QMPDeviceController) NetdevAdd(args map[string]any) error {
	_, err := sendQMPCommand(c.commandContext(), c.client, qmp.QMPCommand{Execute: "netdev_add", Arguments: args}, c.instanceID)
	return err
}

func (c *QMPDeviceController) NetdevDel(netdevID string) error {
	_, err := sendQMPCommand(c.commandContext(), c.client, qmp.QMPCommand{
		Execute:   "netdev_del",
		Arguments: map[string]any{"id": netdevID},
	}, c.instanceID)
	return err
}

// QueryPCI issues query-pci and flattens the response into a PCIDevice list,
// recursing through pci_bridge entries. Only devices with a non-empty qdev_id
// are returned.
func (c *QMPDeviceController) QueryPCI() ([]PCIDevice, error) {
	resp, err := sendQMPCommand(c.commandContext(), c.client, qmp.QMPCommand{Execute: "query-pci"}, c.instanceID)
	if err != nil {
		return nil, fmt.Errorf("query-pci: %w", err)
	}
	var buses []pciBusInfo
	if err := json.Unmarshal(resp.Return, &buses); err != nil {
		return nil, fmt.Errorf("parse query-pci response: %w", err)
	}
	var out []PCIDevice
	for _, bus := range buses {
		out = appendPCIDevices(out, bus.Devices)
	}
	return out, nil
}

// pciBusInfo and pciDeviceInfo mirror only the fields the hot-plug pipeline
// reads from query-pci; everything else is ignored for stability against QMP drift.
type pciBusInfo struct {
	Bus     int             `json:"bus"`
	Devices []pciDeviceInfo `json:"devices"`
}

// DeviceListProperties issues device-list-properties for typename and returns
// the property names the running QEMU accepts — the runtime capability check
// the hot-plug suppression filter needs.
func (c *QMPDeviceController) DeviceListProperties(typename string) ([]string, error) {
	resp, err := sendQMPCommand(c.commandContext(), c.client, qmp.QMPCommand{
		Execute:   "device-list-properties",
		Arguments: map[string]any{"typename": typename},
	}, c.instanceID)
	if err != nil {
		return nil, fmt.Errorf("device-list-properties: %w", err)
	}
	var props []struct {
		Name string `json:"name"`
	}
	if err := json.Unmarshal(resp.Return, &props); err != nil {
		return nil, fmt.Errorf("parse device-list-properties response: %w", err)
	}
	out := make([]string, 0, len(props))
	for _, p := range props {
		out = append(out, p.Name)
	}
	return out, nil
}

type pciDeviceInfo struct {
	Bus       int    `json:"bus"`
	Slot      int    `json:"slot"`
	QDevID    string `json:"qdev_id"`
	PCIBridge *struct {
		Devices []pciDeviceInfo `json:"devices"`
	} `json:"pci_bridge,omitempty"`
}

func appendPCIDevices(dst []PCIDevice, devs []pciDeviceInfo) []PCIDevice {
	for _, d := range devs {
		if d.QDevID != "" {
			dst = append(dst, PCIDevice{Bus: d.Bus, Slot: d.Slot, QDevID: d.QDevID})
		}
		if d.PCIBridge != nil {
			dst = appendPCIDevices(dst, d.PCIBridge.Devices)
		}
	}
	return dst
}

// StubDeviceController is an in-memory DeviceController for tests. It records
// calls, enforces duplicate/unknown-id errors like real QEMU, and supports
// one-shot failure injection via SetFailNext.
type StubDeviceController struct {
	mu        sync.Mutex
	devices   map[string]map[string]any
	netdevs   map[string]map[string]any
	calls     []StubCall
	failNext  map[string]error
	listProps []string
}

// StubCall records one DeviceController invocation with a shallow copy of Args.
type StubCall struct {
	Execute string
	Args    map[string]any
}

// NewStubDeviceController returns an empty in-memory DeviceController that
// records every call, for tests.
func NewStubDeviceController() *StubDeviceController {
	return &StubDeviceController{
		devices:  make(map[string]map[string]any),
		netdevs:  make(map[string]map[string]any),
		failNext: make(map[string]error),
	}
}

var _ DeviceController = (*StubDeviceController)(nil)

// SetFailNext primes the stub to return err on the next call matching execute.
// Cleared after the call fires.
func (s *StubDeviceController) SetFailNext(execute string, err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.failNext[execute] = err
}

// Calls returns a snapshot of recorded calls in invocation order. Safe for
// concurrent use.
func (s *StubDeviceController) Calls() []StubCall {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]StubCall, len(s.calls))
	copy(out, s.calls)
	return out
}

// HasDevice reports whether deviceID is currently attached in the stub's
// in-memory state.
func (s *StubDeviceController) HasDevice(deviceID string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	_, ok := s.devices[deviceID]
	return ok
}

// HasNetdev reports whether netdevID is currently attached in the stub's
// in-memory state.
func (s *StubDeviceController) HasNetdev(netdevID string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	_, ok := s.netdevs[netdevID]
	return ok
}

func (s *StubDeviceController) consumeFailure(execute string) error {
	if err, ok := s.failNext[execute]; ok {
		delete(s.failNext, execute)
		return err
	}
	return nil
}

func cloneArgs(in map[string]any) map[string]any {
	if in == nil {
		return nil
	}
	out := make(map[string]any, len(in))
	maps.Copy(out, in)
	return out
}

func (s *StubDeviceController) DeviceAdd(args map[string]any) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.calls = append(s.calls, StubCall{Execute: "device_add", Args: cloneArgs(args)})
	if err := s.consumeFailure("device_add"); err != nil {
		return err
	}
	id, _ := args["id"].(string)
	if id == "" {
		return fmt.Errorf("stub device_add: missing id")
	}
	if _, exists := s.devices[id]; exists {
		return fmt.Errorf("stub device_add: duplicate id %q", id)
	}
	s.devices[id] = cloneArgs(args)
	return nil
}

func (s *StubDeviceController) DeviceDel(deviceID string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.calls = append(s.calls, StubCall{Execute: "device_del", Args: map[string]any{"id": deviceID}})
	if err := s.consumeFailure("device_del"); err != nil {
		return err
	}
	if _, ok := s.devices[deviceID]; !ok {
		return fmt.Errorf("stub device_del: device %q not found", deviceID)
	}
	delete(s.devices, deviceID)
	return nil
}

func (s *StubDeviceController) NetdevAdd(args map[string]any) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.calls = append(s.calls, StubCall{Execute: "netdev_add", Args: cloneArgs(args)})
	if err := s.consumeFailure("netdev_add"); err != nil {
		return err
	}
	id, _ := args["id"].(string)
	if id == "" {
		return fmt.Errorf("stub netdev_add: missing id")
	}
	if _, exists := s.netdevs[id]; exists {
		return fmt.Errorf("stub netdev_add: duplicate id %q", id)
	}
	s.netdevs[id] = cloneArgs(args)
	return nil
}

func (s *StubDeviceController) NetdevDel(netdevID string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.calls = append(s.calls, StubCall{Execute: "netdev_del", Args: map[string]any{"id": netdevID}})
	if err := s.consumeFailure("netdev_del"); err != nil {
		return err
	}
	if _, ok := s.netdevs[netdevID]; !ok {
		return fmt.Errorf("stub netdev_del: netdev %q not found", netdevID)
	}
	delete(s.netdevs, netdevID)
	return nil
}

func (s *StubDeviceController) QueryPCI() ([]PCIDevice, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.calls = append(s.calls, StubCall{Execute: "query-pci"})
	if err := s.consumeFailure("query-pci"); err != nil {
		return nil, err
	}
	out := make([]PCIDevice, 0, len(s.devices))
	for id := range s.devices {
		out = append(out, PCIDevice{QDevID: id})
	}
	return out, nil
}

// DeviceListProperties returns the stub's configured property list. Tests set
// it with SetDeviceListProperties; the default is an error, matching a QMP
// connection that cannot answer.
func (s *StubDeviceController) DeviceListProperties(typename string) ([]string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.calls = append(s.calls, StubCall{Execute: "device-list-properties"})
	if err := s.consumeFailure("device-list-properties"); err != nil {
		return nil, err
	}
	if s.listProps == nil {
		return nil, errors.New("stub has no device-list-properties configured")
	}
	out := make([]string, len(s.listProps))
	copy(out, s.listProps)
	return out, nil
}

// SetDeviceListProperties primes the stub's device-list-properties response.
func (s *StubDeviceController) SetDeviceListProperties(props []string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.listProps = props
}
