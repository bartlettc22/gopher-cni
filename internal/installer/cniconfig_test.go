package install

import (
	"bytes"
	"context"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/bartlettc22/gopher-cni/internal/logging"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const testConflist = `{"cniVersion":"1.0.0","name":"primary","plugins":[{"type":"primary"}]}`

func TestGetCNIConfig_StopsWaitingWhenCancelled(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	time.AfterFunc(50*time.Millisecond, cancel)

	start := time.Now()
	_, _, err := getCNIConfig(ctx, t.TempDir())
	require.ErrorIs(t, err, context.Canceled)
	assert.Less(t, time.Since(start), cniConfigPollInterval, "must not wait for the next check")
}

// The installer must wait for a config list to become the first config file, and say
// what it is waiting for once rather than at every check.
func TestGetCNIConfig_WaitsForConflist(t *testing.T) {
	var logs bytes.Buffer
	previousDefault, previousLog := slog.Default(), log
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
	log = logging.New()
	t.Cleanup(func() { slog.SetDefault(previousDefault); log = previousLog })

	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, "20-old.conf"), []byte(`{}`), 0o644))
	conflist := filepath.Join(dir, "10-primary.conflist")
	written := make(chan error, 1)
	time.AfterFunc(2500*time.Millisecond, func() {
		written <- writeFileAtomic(conflist, strings.NewReader(testConflist), 0o644)
	})

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	path, config, err := getCNIConfig(ctx, dir)
	require.NoError(t, err)
	require.NoError(t, <-written)
	assert.Equal(t, conflist, path)
	assert.Equal(t, "primary", config["name"])
	assert.Equal(t, 1, strings.Count(logs.String(), "waiting for a CNI config file"), logs.String())
	assert.Contains(t, logs.String(), "20-old.conf, is not a .conflist file")
}

// A broken config list is an error, not something to wait for.
func TestGetCNIConfig_InvalidConflist(t *testing.T) {
	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, "10-primary.conflist"), []byte(`{`), 0o644))
	_, _, err := getCNIConfig(context.Background(), dir)
	require.Error(t, err)
	assert.NotErrorIs(t, err, errNoCNIConfig)
}
