package admin

import (
	"os"

	"github.com/mulgadc/spinifex/spinifex/operator/activation"
	toml "github.com/pelletier/go-toml/v2"
)

// ValidateEmail returns nil if addr is a plausible email address, or an
// error describing the failure. Empty strings fail. The installer TUI,
// `spx admin init --email` and the activation route share this check.
func ValidateEmail(addr string) error {
	return activation.ValidateEmail(addr)
}

// OperatorSection is the [operator] block of spinifex.toml.
type OperatorSection struct {
	Email      string `toml:"email"`
	ClusterID  string `toml:"cluster_id"`
	Activation string `toml:"activation"`
}

// ReadOperatorSection returns the [operator] block of spinifex.toml, or the
// zero value on any error or missing section.
func ReadOperatorSection(tomlPath string) OperatorSection {
	raw, err := os.ReadFile(tomlPath)
	if err != nil {
		return OperatorSection{}
	}
	var cfg struct {
		Operator OperatorSection `toml:"operator"`
	}
	if err := toml.Unmarshal(raw, &cfg); err != nil {
		return OperatorSection{}
	}
	return cfg.Operator
}

// ReadOperatorEmail extracts the [operator].email scalar from spinifex.toml,
// returning "" on any error or missing section.
func ReadOperatorEmail(tomlPath string) string {
	return ReadOperatorSection(tomlPath).Email
}
