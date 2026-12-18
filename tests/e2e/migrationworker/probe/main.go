//go:build migrationworkerprobe

// Command probe proves the packaged migration worker on a throwaway VM. As
// "daemon" it stands in for spinifex-daemon with the real launcher, helper,
// IAM and STS. Installed as tofu, it runs the checks inside the worker.
package main

import (
	"fmt"
	"os"
	"path/filepath"
)

// Scenario is what the daemon tells the stub tofu, through a project file.
type Scenario struct {
	Name      string
	Mode      string // checks, hold, resist, killparent
	Addr      string // the VM address of the stub endpoints
	DaemonPID int
	QemuPID   int
	OtherRun  string // a run whose files this worker must not reach
	Mirror    string
}

// Check is one assertion and its result.
type Check struct {
	Name   string
	OK     bool
	Detail string `json:",omitempty"`
}

const (
	gatewayPort = "9443"
	s3Port      = "9444"
	closedPort  = "9445"
	natsPort    = "4222"
	region      = "ap-southeast-2"
	linePrefix  = "PROBE "
)

func main() {
	var err error
	switch filepath.Base(os.Args[0]) {
	case "tofu":
		err = tofuMain(os.Args[1:])
	default:
		if len(os.Args) < 2 {
			err = fmt.Errorf("usage: probe daemon|credentials-as <socket>|resist-child")
			break
		}
		switch os.Args[1] {
		case "daemon":
			err = daemonMain()
		case "connect":
			err = connectMain(os.Args[2:])
		case "resist-child":
			err = resistChild(len(os.Args) > 2 && os.Args[2] == "inner")
		default:
			err = fmt.Errorf("unknown mode %q", os.Args[1])
		}
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "probe:", err)
		os.Exit(1)
	}
}
