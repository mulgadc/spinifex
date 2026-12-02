package ocibsd_test

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/mulgadc/spinifex/spinifex/providers/ebs"
	"github.com/mulgadc/spinifex/spinifex/providers/ebs/ocibsd"
	"github.com/mulgadc/spinifex/spinifex/runtime/host/selinux"
)

// deviceLabels keeps device labels in memory and refuses every relabel when fail is set.
type deviceLabels struct {
	mu     sync.Mutex
	labels map[string]string
	fail   bool
}

var _ selinux.Labeler = (*deviceLabels)(nil)

func (d *deviceLabels) Active() bool { return true }
func (d *deviceLabels) FileLabel(path string) (string, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if l, ok := d.labels[path]; ok {
		return l, nil
	}
	return "", os.ErrNotExist
}
func (d *deviceLabels) SetFileLabel(path, label string) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.fail {
		return errors.New("relabel refused")
	}
	d.labels[path] = label
	return nil
}
func (d *deviceLabels) StartLabelled(*exec.Cmd, string) error { return errors.New("not used") }

func withLabeler(l selinux.Labeler) func(*ocibsd.Config) {
	return func(cfg *ocibsd.Config) { cfg.Labeler = l }
}

func TestPublishLabelsTheDeviceAndUnpublishClosesIt(t *testing.T) {
	t.Parallel()
	labels := &deviceLabels{labels: map[string]string{}}
	c := newCluster(t, withLabeler(labels))
	p := c.router()
	ctx := context.Background()
	createVolume(t, p, "vol-lab", 1<<30)
	label := selinux.ImageLabel(selinux.Pair{Lo: 2, Hi: 5})

	pub, err := p.PublishVolume(ctx, ebsprovider.PublishVolumeRequest{Versioned: latest, VolumeID: "vol-lab", NodeID: "node-1", Label: label})
	require.NoError(t, err)
	device := pub.Export.Block.DevicePath
	assert.Equal(t, label, labels.labels[device])

	_, err = p.UnpublishVolume(ctx, ebsprovider.UnpublishVolumeRequest{Versioned: latest, VolumeID: "vol-lab", NodeID: "node-1"})
	require.NoError(t, err)
	assert.Equal(t, "system_u:object_r:svirt_image_t:"+selinux.ClosedLevel, labels.labels[device])
}

func TestPublishThatCannotLabelLogsOutAndFails(t *testing.T) {
	t.Parallel()
	labels := &deviceLabels{labels: map[string]string{}, fail: true}
	c := newCluster(t, withLabeler(labels))
	p := c.router()
	ctx := context.Background()
	createVolume(t, p, "vol-nolab", 1<<30)

	_, err := p.PublishVolume(ctx, ebsprovider.PublishVolumeRequest{Versioned: latest, VolumeID: "vol-nolab", NodeID: "node-1",
		Label: selinux.ImageLabel(selinux.Pair{Lo: 2, Hi: 5})})
	require.ErrorContains(t, err, "relabel refused")
	assert.Empty(t, c.initiators["node-1"].Open(), "no session is left for a device no guest may open")

	labels.fail = false
	pub, err := p.PublishVolume(ctx, ebsprovider.PublishVolumeRequest{Versioned: latest, VolumeID: "vol-nolab", NodeID: "node-1"})
	require.NoError(t, err, "a retry reuses the attachment")
	assert.NotEmpty(t, pub.Export.Block.DevicePath)
}

// A failed label on a repeat publish keeps the session that was open before
// it, because a guest may still use that device.
func TestRepeatPublishThatCannotLabelKeepsTheOpenSession(t *testing.T) {
	t.Parallel()
	labels := &deviceLabels{labels: map[string]string{}}
	c := newCluster(t, withLabeler(labels))
	p := c.router()
	ctx := context.Background()
	createVolume(t, p, "vol-again", 1<<30)
	first := selinux.ImageLabel(selinux.Pair{Lo: 2, Hi: 5})
	pub, err := p.PublishVolume(ctx, ebsprovider.PublishVolumeRequest{Versioned: latest, VolumeID: "vol-again", NodeID: "node-1", Label: first})
	require.NoError(t, err)
	open := c.initiators["node-1"].Open()
	require.Len(t, open, 1)

	labels.fail = true
	_, err = p.PublishVolume(ctx, ebsprovider.PublishVolumeRequest{Versioned: latest, VolumeID: "vol-again", NodeID: "node-1",
		Label: selinux.ImageLabel(selinux.Pair{Lo: 3, Hi: 6})})
	require.ErrorContains(t, err, "relabel refused")
	assert.Equal(t, open, c.initiators["node-1"].Open(), "the open session stays")
	assert.NotContains(t, c.initiators["node-1"].Events(), "logout "+open[0].IQN)
	assert.Equal(t, first, labels.labels[pub.Export.Block.DevicePath], "the device keeps the label of its guest")
}

// A publish with no label, as an older daemon sends, publishes the device and
// sets no label.
func TestPublishWithNoLabelSetsNone(t *testing.T) {
	t.Parallel()
	labels := &deviceLabels{labels: map[string]string{}, fail: true}
	c := newCluster(t, withLabeler(labels))
	p := c.router()
	createVolume(t, p, "vol-plain", 1<<30)

	pub, err := p.PublishVolume(context.Background(), ebsprovider.PublishVolumeRequest{Versioned: latest, VolumeID: "vol-plain", NodeID: "node-1"})
	require.NoError(t, err)
	assert.NotEmpty(t, pub.Export.Block.DevicePath)
	assert.Empty(t, labels.labels)
}
