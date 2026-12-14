package cli_test

import (
	"io"
	"strings"
	"testing"

	"github.com/mulgadc/spinifex/spinifex/operator/cli"
)

// The guest steps run as root from a systemd unit; an argument that is not
// an instance ID must fail before it reaches any host path.
func TestGuestStepsRefuseAnArgumentThatIsNotAnInstanceID(t *testing.T) {
	for _, step := range []string{"prepare", "run", "cleanup"} {
		t.Run(step, func(t *testing.T) {
			err := cli.ExecuteRoot([]string{"guest", step, "../../etc"}, io.Discard)
			if err == nil || !strings.Contains(err.Error(), "invalid instance id") {
				t.Fatalf("guest %s: err = %v", step, err)
			}
		})
	}
	if err := cli.ExecuteRoot([]string{"guest", "prepare"}, io.Discard); err == nil {
		t.Fatal("guest prepare ran with no instance ID")
	}
}
