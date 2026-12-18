package vpcendpointservice

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"strconv"
	"strings"

	"github.com/nats-io/nats.go/jetstream"
)

// maxVLAN is the highest 802.1Q tag; 0 and 4095 are reserved.
const maxVLAN = 4094

// errNoVLAN reports a node trunk with every tag in use.
var errNoVLAN = errors.New("vpcendpointservice: no free VLAN on the load balancer's trunk")

// vlanPrefix holds the tags of one load balancer's trunk.
func vlanPrefix(lbArn string) string {
	sum := sha256.Sum256([]byte(lbArn))
	return keyPrefixVLAN + hex.EncodeToString(sum[:8]) + "."
}

// claimVLAN claims a free tag on lbArn's trunk for connectionID. A tag holds
// the connection ID, so a claim the connection never kept can be found.
func (s *Store) claimVLAN(ctx context.Context, lbArn, connectionID string) (int, error) {
	prefix := vlanPrefix(lbArn)
	used := map[int]bool{}
	keys, err := s.kv.ListKeysFiltered(ctx, prefix+"*")
	if err != nil && !errors.Is(err, jetstream.ErrNoKeysFound) {
		return 0, fmt.Errorf("list VLANs: %w", err)
	}
	if keys != nil {
		for k := range keys.Keys() {
			if n, err := strconv.Atoi(strings.TrimPrefix(k, prefix)); err == nil {
				used[n] = true
			}
		}
	}
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	for n := 1; n <= maxVLAN; n++ {
		if used[n] {
			continue
		}
		_, err := s.kv.Create(ctx, prefix+strconv.Itoa(n), []byte(connectionID))
		if errors.Is(err, jetstream.ErrKeyExists) {
			continue
		}
		if err != nil {
			return 0, fmt.Errorf("claim VLAN %d: %w", n, err)
		}
		return n, nil
	}
	return 0, errNoVLAN
}

// releaseVLAN drops connectionID's claim of tag n; another claim stays.
func (s *Store) releaseVLAN(ctx context.Context, lbArn string, n int, connectionID string) error {
	key := vlanPrefix(lbArn) + strconv.Itoa(n)
	entry, err := s.kv.Get(ctx, key)
	if errors.Is(err, jetstream.ErrKeyNotFound) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("read VLAN %d: %w", n, err)
	}
	if string(entry.Value()) != connectionID {
		return nil
	}
	err = s.kv.Delete(ctx, key, jetstream.LastRevision(entry.Revision()))
	if errors.Is(err, jetstream.ErrKeyNotFound) {
		return nil
	}
	return err
}
