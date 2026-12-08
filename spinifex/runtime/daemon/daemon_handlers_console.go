package daemon

import (
	"context"
	"encoding/base64"
	"io"
	"log/slog"
	"os"
	"time"

	"github.com/aws/aws-sdk-go/service/ec2"
	ec2instanceapi "github.com/mulgadc/spinifex/spinifex/domains/ec2/awsapi/instance"
	"github.com/mulgadc/spinifex/spinifex/foundation/aws/errors"
	natsmsg "github.com/mulgadc/spinifex/spinifex/foundation/messaging/nats"
	"github.com/mulgadc/spinifex/spinifex/runtime/compute/vm"
	"github.com/nats-io/nats.go"
)

// stoppedConsoleForwardTimeout bounds the wait for the node that last ran a
// stopped instance to read its console file.
var stoppedConsoleForwardTimeout = 3 * time.Second

// handleEC2GetConsoleOutput reads the console log file for an instance and returns
// base64-encoded output matching the AWS GetConsoleOutput API response format.
func (d *Daemon) handleEC2GetConsoleOutput(msg *nats.Msg) {
	slog.Debug("Received GetConsoleOutput request", "subject", msg.Subject, "data", string(msg.Data))

	var input ec2.GetConsoleOutputInput
	if errResp := awserrors.UnmarshalJsonPayload(&input, msg.Data); errResp != nil {
		if err := msg.Respond(errResp); err != nil {
			slog.Error("Failed to respond to NATS request", "err", err)
		}
		return
	}

	if input.InstanceId == nil {
		respondWithError(d.node, msg, awserrors.ErrorMissingParameter)
		return
	}

	instanceID := *input.InstanceId

	// Find the instance on this node
	instance, exists := d.vmMgr.Get(instanceID)
	if !exists {
		respondWithError(d.node, msg, awserrors.ErrorInvalidInstanceIDNotFound)
		return
	}

	// Verify the caller owns this instance
	if !checkInstanceOwnership(d.node, msg, instanceID, instance.AccountID) {
		return
	}

	output := readConsoleOutput(instanceID, instance.Config.ConsoleLogPath)
	respondWithJSON(d.node, msg, output)
	slog.Info("handleEC2GetConsoleOutput completed", "instance_id", instanceID)
}

// maxConsoleOutput is the AWS limit on the console output one call returns.
const maxConsoleOutput = 64 * 1024

// readFileTail reads at most limit bytes from the end of the file at path, so
// the cost does not grow with the file size.
func readFileTail(path string, limit int64) ([]byte, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return nil, err
	}
	offset := max(info.Size()-limit, 0)
	return io.ReadAll(io.NewSectionReader(f, offset, limit))
}

// readConsoleOutput returns the newest console output of instanceID from the
// file at logPath on this node, or an empty Output when there is none.
func readConsoleOutput(instanceID, logPath string) *ec2.GetConsoleOutputOutput {
	var outputData []byte
	var modTime time.Time

	if logPath != "" {
		info, err := os.Stat(logPath)
		if err != nil && os.IsNotExist(err) {
			// A terminated instance's file is renamed, not removed, until it ages out.
			logPath = vm.RetiredConsolePath(logPath)
			info, err = os.Stat(logPath)
		}
		if err == nil {
			modTime = info.ModTime()

			data, err := readFileTail(logPath, maxConsoleOutput)
			if err != nil {
				slog.Error("Failed to read console log", "path", logPath, "err", err)
			} else {
				outputData = data
			}
		}
	}

	// Base64-encode the output (AWS returns base64)
	var encodedOutput string
	if len(outputData) > 0 {
		encodedOutput = base64.StdEncoding.EncodeToString(outputData)
	}

	now := time.Now()
	if modTime.IsZero() {
		modTime = now
	}

	return &ec2.GetConsoleOutputOutput{
		InstanceId: &instanceID,
		Output:     &encodedOutput,
		Timestamp:  &modTime,
	}
}

// handleEC2GetStoppedConsoleOutput answers GetConsoleOutput for a stopped
// instance from its record in shared KV. When forward is set and another node
// last ran the instance, that node reads the console file it holds.
func (d *Daemon) handleEC2GetStoppedConsoleOutput(forward bool) natsHandler {
	return func(msg *nats.Msg) string {
		var input ec2.GetConsoleOutputInput
		if errResp := awserrors.UnmarshalJsonPayload(&input, msg.Data); errResp != nil {
			respondNATSMsg(d.node, msg, errResp)
			return outcomeForCode(awserrors.ErrorInvalidParameterValue)
		}
		if input.InstanceId == nil || *input.InstanceId == "" {
			respondWithError(d.node, msg, awserrors.ErrorMissingParameter)
			return outcomeForCode(awserrors.ErrorMissingParameter)
		}
		instanceID := *input.InstanceId
		lastNode, logPath, err := d.instanceService.StoppedInstanceConsole(context.Background(), instanceID, natsmsg.AccountIDFromMsg(msg))
		if err != nil {
			respondWithServiceError(d.node, msg, err)
			return outcomeForError(err)
		}

		if forward && lastNode != "" && lastNode != d.node {
			fwd := nats.NewMsg(ec2instanceapi.StoppedConsoleOutputSubject + "." + lastNode)
			fwd.Data = msg.Data
			fwd.Header.Set(natsmsg.AccountIDHeader, natsmsg.AccountIDFromMsg(msg))
			resp, err := d.natsConn.RequestMsg(fwd, stoppedConsoleForwardTimeout)
			if err == nil {
				respondNATSMsg(d.node, msg, resp.Data)
				_, isErrPayload := awserrors.ValidateErrorPayload(resp.Data)
				return outcomeFor(isErrPayload == nil)
			}
			// The instance exists but the node that holds its file does not answer,
			// which can be permanent once that node leaves the cluster.
			slog.Warn("GetStoppedConsoleOutput: last node did not answer, returning empty output",
				"instance_id", instanceID, "last_node", lastNode, "err", err)
			respondWithJSON(d.node, msg, readConsoleOutput(instanceID, ""))
			return outcomeSuccess
		}

		respondWithJSON(d.node, msg, readConsoleOutput(instanceID, logPath))
		return outcomeSuccess
	}
}
