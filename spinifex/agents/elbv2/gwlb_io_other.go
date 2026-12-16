//go:build !linux

package elbv2

import (
	"errors"
	"time"
)

type packetTrunk struct{}

func openTrunk(string) (*packetTrunk, error) {
	return nil, errors.New("the GWLB trunk needs Linux")
}

func (*packetTrunk) ReadFrame([]byte) (int, uint16, error) { return 0, 0, errors.ErrUnsupported }
func (*packetTrunk) WriteFrame(uint16, []byte) error       { return errors.ErrUnsupported }
func (*packetTrunk) Close() error                          { return nil }

func trunkARPProbe(string, []GWLBEndpoint, time.Duration) map[int]bool { return map[int]bool{} }
