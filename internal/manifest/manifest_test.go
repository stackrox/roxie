package manifest

import (
	"testing"

	"github.com/stackrox/roxie/internal/deployer"
	"github.com/stackrox/roxie/internal/types"
	"github.com/stretchr/testify/assert"
)

func TestNewManifest(t *testing.T) {
	roxieEnv := types.RoxieEnvironment{
		APIEndpoint: "127.0.0.1:8443",
		RoxUsername: "admin",
	}

	t.Run("persisted fields are copied from the config", func(t *testing.T) {
		exposure := types.ExposureNone
		config := deployer.DefaultConfig()
		config.Central.Namespace = "acs-central"
		config.Central.Exposure = &exposure
		config.Central.PortForwarding = new(true)
		config.Roxie.HAProxy = deployer.HAProxyConfig{BindPort: 8080}

		m := NewManifest(roxieEnv, config)

		assert.Equal(t, RoxieManifest{
			RoxieEnvironment: roxieEnv,
			Exposure:         &exposure,
			PortForwarding:   new(true),
			HAProxy:          deployer.HAProxyConfig{BindPort: 8080},
		}, m)
	})

	t.Run("unset port-forwarding stays unset", func(t *testing.T) {
		config := deployer.DefaultConfig()
		config.Central.PortForwarding = nil

		m := NewManifest(roxieEnv, config)

		assert.Nil(t, m.PortForwarding)
	})
}
