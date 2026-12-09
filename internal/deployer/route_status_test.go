package deployer

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestRouteStatusParse(t *testing.T) {
	admittedJSON := `
	{
		"spec": {
			"host": "central-acs-central.apps-crc.testing"
		},
		"status": {
			"ingress": [{
				"host": "central-acs-central.apps-crc.testing",
				"conditions": [{
					"type": "Admitted",
					"status": "True",
					"lastTransitionTime": "x"
				}]
			}]
		}
	}`

	cases := map[string]struct {
		raw      string
		host     string
		admitted bool
	}{
		"matching admitted ingress": {
			raw:      admittedJSON,
			host:     "central-acs-central.apps-crc.testing",
			admitted: true,
		},
		"host mismatching ingress": {
			raw:      `{"spec": {"host": "h1"}, "status": {"ingress": [{"host": "h2", "conditions": [{"type": "Admitted", "status": "True"}]}]}}`,
			host:     "h1",
			admitted: false,
		},
		"unadmitted ingress": {
			raw:      `{"spec": {"host": "h1"}, "status": {"ingress": [{"host": "h1", "conditions": [{"type": "Admitted", "status": "False"}]}]}}`,
			host:     "h1",
			admitted: false,
		},
	}

	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			var r routeStatus
			require.NoError(t, json.Unmarshal([]byte(tc.raw), &r))
			host, admitted := routeAdmittedFor(r)
			assert.Equal(t, tc.host, host)
			assert.Equal(t, tc.admitted, admitted)
		})
	}
}
