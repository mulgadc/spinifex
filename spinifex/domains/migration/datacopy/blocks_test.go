package datacopy

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"io"
	"slices"
	"sync"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/ebs"
	ebstypes "github.com/aws/aws-sdk-go-v2/service/ebs/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const bs = 512 * 1024

type fakeSnap struct {
	mu      sync.Mutex
	blocks  map[int32][]byte
	corrupt map[int32]int // remaining corrupt answers per block
	page    int
}

func (f *fakeSnap) ListSnapshotBlocks(_ context.Context, in *ebs.ListSnapshotBlocksInput, _ ...func(*ebs.Options)) (*ebs.ListSnapshotBlocksOutput, error) {
	var idx []int32
	for i := range f.blocks {
		idx = append(idx, i)
	}
	slices.Sort(idx)
	start := 0
	if in.NextToken != nil {
		start = int(aws.ToString(in.NextToken)[0] - '0')
	}
	out := &ebs.ListSnapshotBlocksOutput{BlockSize: aws.Int32(bs), VolumeSize: aws.Int64(1)}
	end := min(start+f.page, len(idx))
	for _, i := range idx[start:end] {
		out.Blocks = append(out.Blocks, ebstypes.Block{BlockIndex: aws.Int32(i), BlockToken: aws.String("t")})
	}
	if end < len(idx) {
		out.NextToken = aws.String(string(rune('0' + end)))
	}
	return out, nil
}

func (f *fakeSnap) GetSnapshotBlock(_ context.Context, in *ebs.GetSnapshotBlockInput, _ ...func(*ebs.Options)) (*ebs.GetSnapshotBlockOutput, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	data := f.blocks[aws.ToInt32(in.BlockIndex)]
	sum := sha256.Sum256(data)
	body := data
	if f.corrupt[aws.ToInt32(in.BlockIndex)] > 0 {
		f.corrupt[aws.ToInt32(in.BlockIndex)]--
		body = append([]byte{data[0] ^ 1}, data[1:]...)
	}
	return &ebs.GetSnapshotBlockOutput{BlockData: io.NopCloser(bytes.NewReader(body)), DataLength: aws.Int32(int32(len(data))),
		Checksum: aws.String(base64.StdEncoding.EncodeToString(sum[:])), ChecksumAlgorithm: ebstypes.ChecksumAlgorithmChecksumAlgorithmSha256}, nil
}

type memTarget struct {
	mu      sync.Mutex
	disk    []byte
	flushed bool
}

func (m *memTarget) WriteAt(p []byte, off int64) (int, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return copy(m.disk[off:], p), nil
}
func (m *memTarget) ReadAt(p []byte, off int64) (int, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return copy(p, m.disk[off:]), nil
}
func (m *memTarget) Flush() error { m.flushed = true; return nil }

func block(b byte) []byte { return bytes.Repeat([]byte{b}, bs) }

func TestBlockCopyWritesVerifiedBlocksAndSkipsZero(t *testing.T) {
	src := &fakeSnap{page: 2, blocks: map[int32][]byte{0: block(1), 3: block(0), 5: block(7)}, corrupt: map[int32]int{5: 2}}
	dst := &memTarget{disk: make([]byte, 8*bs)}
	var last BlockStats
	var mu sync.Mutex
	st, err := BlockCopy{Source: src, Target: dst, Workers: 3, Attempts: 3, Progress: func(s BlockStats) {
		mu.Lock()
		defer mu.Unlock()
		if s.Done > last.Done {
			last = s
		}
	}}.Run(context.Background(), "snap-1")
	require.NoError(t, err)
	assert.Equal(t, int64(3), st.Listed)
	assert.Equal(t, int64(2), st.Written)
	assert.Equal(t, int64(1), st.ZeroSkipped)
	assert.Equal(t, int64(3*bs), st.BytesDone)
	assert.Equal(t, int64(3), last.Done)
	assert.True(t, dst.flushed)
	assert.Equal(t, block(1), dst.disk[:bs])
	assert.Equal(t, block(7), dst.disk[5*bs:6*bs])
	assert.Equal(t, block(0), dst.disk[3*bs:4*bs])
}

func TestBlockCopyFailsOnPersistentChecksumMismatch(t *testing.T) {
	src := &fakeSnap{page: 10, blocks: map[int32][]byte{1: block(9)}, corrupt: map[int32]int{1: 5}}
	dst := &memTarget{disk: make([]byte, 4*bs)}
	_, err := BlockCopy{Source: src, Target: dst, Workers: 1, Attempts: 3}.Run(context.Background(), "snap-1")
	require.ErrorContains(t, err, "checksum mismatch")
	assert.False(t, dst.flushed)
}

func TestBlockCopyOverNBD(t *testing.T) {
	disk := make([]byte, 4*bs)
	c, err := DialNBD(context.Background(), fakeNBD(t, disk, nbdFlagSendFlush))
	require.NoError(t, err)
	defer c.Close()
	src := &fakeSnap{page: 10, blocks: map[int32][]byte{2: block(4)}}
	_, err = BlockCopy{Source: src, Target: c, Workers: 2}.Run(context.Background(), "snap-1")
	require.NoError(t, err)
	assert.Equal(t, block(4), disk[2*bs:3*bs])
}
