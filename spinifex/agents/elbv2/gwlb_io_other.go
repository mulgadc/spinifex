//go:build !linux

package elbv2

import "errors"

type packetTrunk struct{}

func openTrunk(string) (*packetTrunk, error) {
	return nil, errors.New("the GWLB trunk needs Linux")
}

func (*packetTrunk) ReadFrame([]byte) (int, uint16, error) { return 0, 0, errors.ErrUnsupported }
func (*packetTrunk) WriteFrame(uint16, []byte) error       { return errors.ErrUnsupported }
func (*packetTrunk) Close() error                          { return nil }
