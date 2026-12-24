package cli

import (
	"fmt"
	"io"
	"net/http"
	"os"
	"sync"

	"github.com/mulgadc/spinifex/spinifex/operator/activation"
)

const activationBannerText = "Activation required for security updates. Run: spx admin activate"

// bannerOnce limits the banner to one for each spx command, whatever number
// of gateway calls the command makes.
var bannerOnce sync.Once

// activationBanner prints the activation banner to stderr when a gateway
// response says the cluster is not activated.
type activationBanner struct {
	next http.RoundTripper
	out  io.Writer
	once *sync.Once
}

var _ http.RoundTripper = (*activationBanner)(nil)

func (b *activationBanner) RoundTrip(req *http.Request) (*http.Response, error) {
	resp, err := b.next.RoundTrip(req)
	if err == nil && resp.Header.Get(activation.HeaderName) == string(activation.ModeRequired) {
		once := b.once
		if once == nil {
			once = &bannerOnce
		}
		once.Do(func() { printActivationBanner(b.out) })
	}
	return resp, err
}

// printActivationBanner writes the banner, yellow when out is a terminal that
// accepts colour.
func printActivationBanner(out io.Writer) {
	if outputStylingEnabled(os.Getenv("NO_COLOR"), os.Getenv("TERM"), isTerminal(out)) {
		_, _ = fmt.Fprintf(out, "\x1b[33m%s\x1b[0m\n", activationBannerText)
		return
	}
	_, _ = fmt.Fprintln(out, activationBannerText)
}
