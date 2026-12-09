package lib

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"
)

// TestNewHandlerWarnsWhenUnprotectedWithCORS ensures the unprotected-config
// warnings are emitted for every configuration, including when CORS is
// enabled. CORS is an early return in NewHandler, so an unauthenticated
// server behind a CORS configuration used to start without any warning.
func TestNewHandlerWarnsWhenUnprotectedWithCORS(t *testing.T) {
	core, logs := observer.New(zap.WarnLevel)
	defer zap.ReplaceGlobals(zap.New(core))()

	cfg := &Config{CORS: CORS{Enabled: true}}
	handler, err := NewHandler(cfg)
	require.NoError(t, err)
	require.NotNil(t, handler)
	require.NotZero(t, logs.Len(),
		"expected an unprotected-config warning for a CORS-enabled server without users")
}

func TestNewHandlerWarnsAboutServedFiles(t *testing.T) {
	core, logs := observer.New(zap.WarnLevel)
	defer zap.ReplaceGlobals(zap.New(core))()

	served, other := t.TempDir(), t.TempDir()
	warnings := func(dir, content string) []string {
		file := filepath.Join(dir, "config.yml")
		require.NoError(t, os.WriteFile(file, []byte(content), 0666))

		cfg, err := ParseConfig(file, nil)
		require.NoError(t, err)
		_, err = NewHandler(cfg)
		require.NoError(t, err)

		var files []string
		for _, entry := range logs.TakeAll() {
			if strings.Contains(entry.Message, "inside a served directory") {
				files = append(files, entry.ContextMap()["file"].(string))
			}
		}
		return files
	}

	config := "directory: " + served
	require.Equal(t, []string{filepath.Join(served, "config.yml")}, warnings(served, config))
	require.Empty(t, warnings(other, config))
	require.Equal(t, []string{filepath.Join(served, "key.pem")}, warnings(other, config+"\ntls: true\nkey: "+filepath.Join(served, "key.pem")))
}
