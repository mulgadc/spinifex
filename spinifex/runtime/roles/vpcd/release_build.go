package vpcd

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/mulgadc/spinifex/spinifex/foundation/release/releasebuild"
	"github.com/mulgadc/spinifex/spinifex/foundation/state/kvstore"
	otelsetup "github.com/mulgadc/spinifex/spinifex/foundation/telemetry"
	"github.com/nats-io/nats.go/jetstream"
)

// clusterConfigBucket holds the formation's release record.
const clusterConfigBucket = "spinifex-cluster-config"

// recordedBuild reads the release record from the stream leader; a bucket or
// record never written is "".
func recordedBuild(js jetstream.JetStream) func(ctx context.Context) (string, error) {
	bucket := kvstore.NewBucket(js, kvstore.Config{Name: clusterConfigBucket, AttachOnly: true})
	return func(ctx context.Context) (string, error) {
		kv, err := bucket.KV(ctx)
		if errors.Is(err, jetstream.ErrBucketNotFound) {
			return "", nil
		}
		if err != nil {
			return "", fmt.Errorf("open %s: %w", clusterConfigBucket, err)
		}
		build, _, err := releasebuild.NewStore(kvstore.LeaderKV(js, kv)).Read(ctx)
		return build, err
	}
}

// releaseRetrySleep waits d or until ctx ends.
func releaseRetrySleep(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-t.C:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// checkReleaseBuild reads the record until one read succeeds, backing off
// from 500ms to 10s, and refuses a build below it. It runs before vpcd
// applies any security group.
func checkReleaseBuild(ctx context.Context, read func(context.Context) (string, error), sleep func(context.Context, time.Duration) error, own string, multiNode bool) error {
	delay := 500 * time.Millisecond
	for attempt := 1; ; attempt++ {
		recorded, err := read(ctx)
		if err == nil {
			_, err = releasebuild.Admit(own, recorded, multiNode)
			return err
		}
		slog.WarnContext(ctx, "vpcd: release record unreadable; retrying", "attempt", attempt, "retry_ms", otelsetup.Millis(delay), "err", err)
		if serr := sleep(ctx, delay); serr != nil {
			return fmt.Errorf("read release record: %w", err)
		}
		delay = min(delay*2, 10*time.Second)
	}
}
