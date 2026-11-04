package eval

import (
	"github.com/admAgent/admAgent/internal/config"
	"github.com/admAgent/admAgent/internal/csync"
)

// testConfig builds a Config with only the provider catalogue filled in, which
// is all ResolveCloudModel reads.
func testConfig(providers map[string]config.ProviderConfig, active config.SelectedModel) *config.Config {
	return &config.Config{
		Providers:   csync.NewMapFrom(providers),
		ActiveModel: active,
	}
}
