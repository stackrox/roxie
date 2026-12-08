package deployer

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestCleanupRetainsTempDirOnlyAfterSuccessfulEnvrcWrite(t *testing.T) {
	tests := []struct {
		name              string
		envrcConfigured   bool
		writeEnvrc        bool
		failEnvrcWrite    bool
		emptyTempDir      bool
		wantTempDirRetain bool
	}{
		{
			name:              "successful envrc write preserves referenced files",
			envrcConfigured:   true,
			writeEnvrc:        true,
			wantTempDirRetain: true,
		},
		{
			name:            "failed envrc write removes temporary files",
			envrcConfigured: true,
			writeEnvrc:      true,
			failEnvrcWrite:  true,
		},
		{
			name:            "configured but unwritten envrc removes temporary files",
			envrcConfigured: true,
		},
		{
			name: "no envrc configured removes temporary files",
		},
		{
			name:         "empty temporary directory is safe",
			emptyTempDir: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			tempDir := ""
			if !tt.emptyTempDir {
				tempDir = t.TempDir()
			}

			deployer := &Deployer{
				tempDir:         tempDir,
				centralEndpoint: "central.example.com:443",
				centralPassword: "test-password",
			}

			var envrcFile string
			if tt.envrcConfigured {
				envrcFile = filepath.Join(t.TempDir(), ".envrc")
				if tt.failEnvrcWrite {
					envrcFile = filepath.Join(t.TempDir(), "missing", ".envrc")
				}
				deployer.config.Roxie.Envrc = &envrcFile
			}

			var caCertFile string
			if tt.wantTempDirRetain {
				caCertFile = filepath.Join(tempDir, "ca.pem")
				require.NoError(t, os.WriteFile(caCertFile, []byte("test CA certificate"), 0600))
				deployer.roxCACertFile = caCertFile
			}

			if tt.writeEnvrc {
				err := deployer.writeEnvrcFile(context.Background(), envrcFile)
				if tt.failEnvrcWrite {
					require.Error(t, err)
				} else {
					require.NoError(t, err)
				}
			}

			deployer.Cleanup()

			if tt.emptyTempDir {
				return
			}

			_, err := os.Stat(tempDir)
			if tt.wantTempDirRetain {
				require.NoError(t, err)
				_, err = os.Stat(caCertFile)
				require.NoError(t, err, "CA certificate referenced by the envrc should be retained")
				envrcContents, err := os.ReadFile(envrcFile)
				require.NoError(t, err)
				require.Contains(t, string(envrcContents), caCertFile)
			} else {
				require.ErrorIs(t, err, os.ErrNotExist)
			}
		})
	}
}
