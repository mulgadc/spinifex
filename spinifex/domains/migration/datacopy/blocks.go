package datacopy

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"sync"
	"sync/atomic"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/ebs"
	ebstypes "github.com/aws/aws-sdk-go-v2/service/ebs/types"
)

// SnapshotReader is the part of the EBS direct API client the copy uses.
type SnapshotReader interface {
	ListSnapshotBlocks(ctx context.Context, in *ebs.ListSnapshotBlocksInput, optFns ...func(*ebs.Options)) (*ebs.ListSnapshotBlocksOutput, error)
	GetSnapshotBlock(ctx context.Context, in *ebs.GetSnapshotBlockInput, optFns ...func(*ebs.Options)) (*ebs.GetSnapshotBlockOutput, error)
}

var _ SnapshotReader = (*ebs.Client)(nil)

// BlockTarget is where the blocks are written.
type BlockTarget interface {
	io.WriterAt
	io.ReaderAt
	Flush() error
}

var _ BlockTarget = (*NBD)(nil)

// BlockStats counts the progress of one volume copy.
type BlockStats struct {
	Listed      int64 `json:"listed"`
	Done        int64 `json:"done"`
	ZeroSkipped int64 `json:"zeroSkipped"`
	Written     int64 `json:"written"`
	BytesTotal  int64 `json:"bytesTotal"`
	BytesDone   int64 `json:"bytesDone"`
	BlockSize   int32 `json:"blockSize"`
	VolumeGiB   int64 `json:"volumeGiB"`
}

// BlockCopy reads every allocated block of a snapshot, checks its SHA256,
// writes it to the target, and reads it back to compare.
type BlockCopy struct {
	Source   SnapshotReader
	Target   BlockTarget
	Workers  int
	Attempts int
	// Progress is called after each block, from several goroutines.
	Progress func(BlockStats)
}

type pending struct {
	idx   int32
	token *string
}

// Run copies snapshotID and returns the final counts.
func (c BlockCopy) Run(ctx context.Context, snapshotID string) (BlockStats, error) {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	var st BlockStats
	var blocks []pending
	var token *string
	for {
		out, err := c.Source.ListSnapshotBlocks(ctx, &ebs.ListSnapshotBlocksInput{SnapshotId: aws.String(snapshotID), NextToken: token, MaxResults: aws.Int32(10000)})
		if err != nil {
			return st, fmt.Errorf("list snapshot blocks: %w", err)
		}
		for _, b := range out.Blocks {
			blocks = append(blocks, pending{idx: aws.ToInt32(b.BlockIndex), token: b.BlockToken})
		}
		st.BlockSize = aws.ToInt32(out.BlockSize)
		st.VolumeGiB = aws.ToInt64(out.VolumeSize)
		if out.NextToken == nil {
			break
		}
		token = out.NextToken
	}
	if st.BlockSize <= 0 {
		if len(blocks) == 0 {
			return st, nil
		}
		return st, errors.New("snapshot reported no block size")
	}
	st.Listed = int64(len(blocks))
	st.BytesTotal = st.Listed * int64(st.BlockSize)

	workers := max(c.Workers, 1)
	jobs := make(chan pending)
	var (
		done, zero, written, bytesDone atomic.Int64
		errOnce                        sync.Once
		firstErr                       error
		wg                             sync.WaitGroup
	)
	report := func() {
		if c.Progress == nil {
			return
		}
		s := st
		s.Done, s.ZeroSkipped, s.Written, s.BytesDone = done.Load(), zero.Load(), written.Load(), bytesDone.Load()
		c.Progress(s)
	}
	fail := func(err error) {
		errOnce.Do(func() { firstErr = err; cancel() })
	}
	for range workers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			back := make([]byte, st.BlockSize)
			for b := range jobs {
				data, err := c.getBlock(ctx, snapshotID, b)
				if err != nil {
					fail(fmt.Errorf("block %d: %w", b.idx, err))
					return
				}
				off := int64(b.idx) * int64(st.BlockSize)
				if allZero(data) {
					zero.Add(1)
				} else {
					if _, err := c.Target.WriteAt(data, off); err != nil {
						fail(fmt.Errorf("write block %d: %w", b.idx, err))
						return
					}
					if _, err := c.Target.ReadAt(back[:len(data)], off); err != nil {
						fail(fmt.Errorf("read back block %d: %w", b.idx, err))
						return
					}
					if !bytes.Equal(back[:len(data)], data) {
						fail(fmt.Errorf("block %d reads back different from what was written", b.idx))
						return
					}
					written.Add(1)
				}
				done.Add(1)
				bytesDone.Add(int64(len(data)))
				report()
			}
		}()
	}
feed:
	for _, b := range blocks {
		select {
		case jobs <- b:
		case <-ctx.Done():
			break feed
		}
	}
	close(jobs)
	wg.Wait()
	if firstErr != nil {
		return st, firstErr
	}
	if err := ctx.Err(); err != nil {
		return st, err
	}
	if err := c.Target.Flush(); err != nil {
		return st, fmt.Errorf("flush: %w", err)
	}
	st.Done, st.ZeroSkipped, st.Written, st.BytesDone = done.Load(), zero.Load(), written.Load(), bytesDone.Load()
	return st, nil
}

func (c BlockCopy) getBlock(ctx context.Context, snap string, b pending) ([]byte, error) {
	attempts := max(c.Attempts, 1)
	var last error
	for range attempts {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		out, err := c.Source.GetSnapshotBlock(ctx, &ebs.GetSnapshotBlockInput{SnapshotId: aws.String(snap), BlockIndex: aws.Int32(b.idx), BlockToken: b.token})
		if err != nil {
			last = err
			continue
		}
		data, err := io.ReadAll(out.BlockData)
		_ = out.BlockData.Close()
		if err != nil {
			last = err
			continue
		}
		if out.ChecksumAlgorithm != ebstypes.ChecksumAlgorithmChecksumAlgorithmSha256 {
			return nil, fmt.Errorf("checksum algorithm %q is not SHA256", out.ChecksumAlgorithm)
		}
		sum := sha256.Sum256(data)
		if base64.StdEncoding.EncodeToString(sum[:]) != aws.ToString(out.Checksum) {
			last = errors.New("checksum mismatch")
			continue
		}
		if int32(len(data)) != aws.ToInt32(out.DataLength) { //nolint:gosec // a block is at most 512 KiB
			last = fmt.Errorf("length %d, AWS reported %d", len(data), aws.ToInt32(out.DataLength))
			continue
		}
		return data, nil
	}
	return nil, last
}

func allZero(b []byte) bool {
	for _, c := range b {
		if c != 0 {
			return false
		}
	}
	return true
}
