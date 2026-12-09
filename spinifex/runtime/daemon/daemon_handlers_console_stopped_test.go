package daemon

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/aws/aws-sdk-go/aws"
	"github.com/aws/aws-sdk-go/service/ec2"
	ec2instanceapi "github.com/mulgadc/spinifex/spinifex/domains/ec2/awsapi/instance"
	"github.com/mulgadc/spinifex/spinifex/foundation/aws/errors"
	vmmock "github.com/mulgadc/spinifex/spinifex/runtime/compute/vm/mock"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// A stopped instance last ran on another node: the request is forwarded there
// and the reply carries the console file that node holds.
func TestHandleEC2GetStoppedConsoleOutput_ForwardsToLastNode(t *testing.T) {
	t.Parallel()
	const id = "i-stopped-console-fwd"
	logPath := filepath.Join(t.TempDir(), "console-"+id+".log")
	require.NoError(t, os.WriteFile(logPath, []byte("talos: install complete\n"), 0o644))

	store := vmmock.New()
	stopped := stoppedVMFixture(id, testAccountID)
	stopped.LastNode = "node-console-owner-fwd"
	stopped.Config.ConsoleLogPath = logPath
	store.Stopped[id] = stopped
	d := daemonWithFakeStateStore(t, store)

	owner, err := d.natsConn.Subscribe(ec2instanceapi.StoppedConsoleOutputSubject+"."+stopped.LastNode,
		asMsgHandler(d.handleEC2GetStoppedConsoleOutput(false)))
	require.NoError(t, err)
	t.Cleanup(func() { _ = owner.Unsubscribe() })

	body, _ := json.Marshal(&ec2.GetConsoleOutputInput{InstanceId: aws.String(id)})
	reply := requestHandler(t, d.natsConn, "test.stoppedconsole.fwd", asMsgHandler(d.handleEC2GetStoppedConsoleOutput(true)), testAccountID, body)

	var out ec2.GetConsoleOutputOutput
	require.NoError(t, json.Unmarshal(reply.Data, &out), string(reply.Data))
	require.NotNil(t, out.Output, string(reply.Data))
	decoded, err := base64.StdEncoding.DecodeString(*out.Output)
	require.NoError(t, err)
	assert.Equal(t, "talos: install complete\n", string(decoded))
	assert.Equal(t, id, aws.StringValue(out.InstanceId))
}

// When the node that holds the file does not answer, the stopped instance
// still exists, so the reply is an empty Output and not an error.
func TestHandleEC2GetStoppedConsoleOutput_LastNodeGoneReturnsEmpty(t *testing.T) {
	t.Parallel()
	const id = "i-stopped-console-gone"
	store := vmmock.New()
	stopped := stoppedVMFixture(id, testAccountID)
	stopped.LastNode = "node-console-owner-gone"
	store.Stopped[id] = stopped
	d := daemonWithFakeStateStore(t, store)

	body, _ := json.Marshal(&ec2.GetConsoleOutputInput{InstanceId: aws.String(id)})
	reply := requestHandler(t, d.natsConn, "test.stoppedconsole.gone", asMsgHandler(d.handleEC2GetStoppedConsoleOutput(true)), testAccountID, body)

	var out ec2.GetConsoleOutputOutput
	require.NoError(t, json.Unmarshal(reply.Data, &out), string(reply.Data))
	require.NotNil(t, out.Output, string(reply.Data))
	assert.Empty(t, *out.Output)
	assert.Equal(t, id, aws.StringValue(out.InstanceId))
}

// A sparse 64 GiB console file returns its newest 64 KiB; reading the whole
// file first would exhaust memory before the tail is cut.
func TestReadConsoleOutput_ReadsOnlyTheTailOfAHugeFile(t *testing.T) {
	t.Parallel()
	const id = "i-stopped-console-huge"
	logPath := filepath.Join(t.TempDir(), "console-"+id+".log")
	f, err := os.Create(logPath)
	require.NoError(t, err)
	require.NoError(t, f.Truncate(64<<30))
	tail := bytes.Repeat([]byte("x"), maxConsoleOutput-len("end\n"))
	tail = append(tail, "end\n"...)
	_, err = f.WriteAt(tail, 64<<30)
	require.NoError(t, err)
	require.NoError(t, f.Close())

	out := readConsoleOutput(id, logPath)
	decoded, err := base64.StdEncoding.DecodeString(aws.StringValue(out.Output))
	require.NoError(t, err)
	assert.Equal(t, tail, decoded)
}

// An unknown ID, and a stopped instance another account owns, stay NotFound.
func TestHandleEC2GetStoppedConsoleOutput_NotFound(t *testing.T) {
	t.Parallel()
	store := vmmock.New()
	store.Stopped["i-stopped-console-foreign"] = stoppedVMFixture("i-stopped-console-foreign", "999988887777")
	d := daemonWithFakeStateStore(t, store)

	for _, id := range []string{"i-stopped-console-unknown", "i-stopped-console-foreign"} {
		body, _ := json.Marshal(&ec2.GetConsoleOutputInput{InstanceId: aws.String(id)})
		reply := requestHandler(t, d.natsConn, "test.stoppedconsole.nf."+id, asMsgHandler(d.handleEC2GetStoppedConsoleOutput(true)), testAccountID, body)
		assert.Equal(t, awserrors.ErrorInvalidInstanceIDNotFound, decodeError(t, reply.Data)["Code"], id)
	}
}
