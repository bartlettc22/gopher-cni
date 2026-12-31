package cmd

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/bartlettc22/gopher-cni/internal/cni"
	"github.com/bartlettc22/gopher-cni/internal/kubernetes"
	"github.com/bartlettc22/gopher-cni/internal/udslog"
	"github.com/containernetworking/cni/pkg/skel"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/vishvananda/netlink"
	"golang.zx2c4.com/wireguard/wgctrl/wgtypes"
)

// startLogServer serves handler on a Unix socket and returns the socket's path.
func startLogServer(t *testing.T, handler http.HandlerFunc) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "log.sock")
	listener, err := net.Listen("unix", path)
	require.NoError(t, err)
	server := httptest.NewUnstartedServer(handler)
	server.Listener.Close()
	server.Listener = listener
	server.Start()
	t.Cleanup(server.Close)
	return path
}

// logBuffer is a log server that stores the lines it receives.
type logBuffer struct {
	mu         sync.Mutex
	buf        bytes.Buffer
	operations bytes.Buffer
}

func (b *logBuffer) ServeHTTP(_ http.ResponseWriter, req *http.Request) {
	b.mu.Lock()
	defer b.mu.Unlock()
	switch req.URL.Path {
	case udslog.UDSLogPath:
		_, _ = io.Copy(&b.buf, req.Body)
	case udslog.UDSOperationPath:
		_, _ = io.Copy(&b.operations, req.Body)
	}
}

func (b *logBuffer) operation(t *testing.T) udslog.Operation {
	t.Helper()
	b.mu.Lock()
	defer b.mu.Unlock()
	var op udslog.Operation
	require.NoError(t, json.Unmarshal(b.operations.Bytes(), &op), "must report exactly one operation")
	return op
}

func (b *logBuffer) lines(t *testing.T) []map[string]any {
	t.Helper()
	b.mu.Lock()
	defer b.mu.Unlock()
	return parseLines(t, b.buf.String())
}

func parseLines(t *testing.T, logs string) []map[string]any {
	t.Helper()
	var lines []map[string]any
	for line := range strings.Lines(logs) {
		var data map[string]any
		require.NoError(t, json.Unmarshal([]byte(line), &data), line)
		lines = append(lines, data)
	}
	return lines
}

func captureFallback(t *testing.T) *bytes.Buffer {
	t.Helper()
	var buf bytes.Buffer
	previous := logFallback
	logFallback = &buf
	t.Cleanup(func() { logFallback = previous })
	return &buf
}

func silenceStdout(t *testing.T) {
	t.Helper()
	devNull, err := os.OpenFile(os.DevNull, os.O_WRONLY, 0)
	require.NoError(t, err)
	previous := os.Stdout
	os.Stdout = devNull
	t.Cleanup(func() {
		os.Stdout = previous
		devNull.Close()
	})
}

func operationArgs(socket, level string) *skel.CmdArgs {
	return &skel.CmdArgs{
		ContainerID: "container-1",
		Netns:       "/var/run/netns/test",
		IfName:      "eth0",
		Args:        "IgnoreUnknown=1;K8S_POD_NAMESPACE=default;K8S_POD_NAME=my-pod;K8S_POD_UID=123",
		StdinData: fmt.Appendf(nil, `{"cniVersion":"1.0.0","name":"test","type":"gopher-cni","log_level":%q,"log_uds_address":%q,
			"kubernetes":{"kubeconfig":"/kubeconfig"},"prevResult":{"cniVersion":"1.0.0"}}`, level, socket),
	}
}

// TestOperationsLogOutcome tests that, at the default level, each operation logs exactly
// one line that says which pod it was for and how it went.
func TestOperationsLogOutcome(t *testing.T) {
	const wgConf = "[Interface]\nPrivateKey = AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA=\nAddress = 10.2.0.2/32\n"
	enabled := map[string]string{cni.LabelEnabled: "true"}
	annotations := map[string]string{cni.AnnotationWGConfSecret: "wg"}

	tests := []struct {
		name       string
		operation  func(*skel.CmdArgs) error
		labels     map[string]string
		setupErr   error
		wantLevel  string
		wantMsg    string
		wantFields map[string]any
		wantReport udslog.Operation
	}{
		{
			name: "ADD configures the pod", operation: Add, labels: enabled,
			wantLevel: "INFO", wantMsg: "CNI ADD succeeded",
			wantFields: map[string]any{"outcome": "configured", "mode": "pod-origin"},
			wantReport: udslog.Operation{Command: "ADD", Outcome: "configured"},
		},
		{
			name: "ADD skips the pod", operation: Add,
			wantLevel: "INFO", wantMsg: "CNI ADD succeeded",
			wantFields: map[string]any{"outcome": "skipped"},
			wantReport: udslog.Operation{Command: "ADD", Outcome: "skipped"},
		},
		{
			name: "ADD fails", operation: Add, labels: enabled, setupErr: fmt.Errorf("no such device"),
			wantLevel: "ERROR", wantMsg: "CNI ADD failed",
			wantFields: map[string]any{"error": "failed to setup network (pod-origin): no such device"},
			wantReport: udslog.Operation{Command: "ADD", Outcome: "failed"},
		},
		{name: "DEL", operation: Del, wantLevel: "INFO", wantMsg: "CNI DEL succeeded",
			wantReport: udslog.Operation{Command: "DEL", Outcome: "succeeded"}},
		{name: "CHECK", operation: Check, wantLevel: "INFO", wantMsg: "CNI CHECK succeeded",
			wantReport: udslog.Operation{Command: "CHECK", Outcome: "succeeded"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			silenceStdout(t)
			fallback := captureFallback(t)
			client := newMockClient()
			client.addPod("default", "my-pod", tt.labels, annotations)
			client.addSecret("default", "wg", map[string][]byte{cni.SecretKeyWGConf: []byte(wgConf)})
			previousClient, previousSetup := newKubeClient, setupViaContainer
			t.Cleanup(func() { newKubeClient, setupViaContainer = previousClient, previousSetup })
			newKubeClient = func(string) (kubernetes.Client, error) { return client, nil }
			setupViaContainer = func(string, string, *wgtypes.Config, []*netlink.Addr, []*net.IPNet, []*net.IPNet, int, *slog.Logger) error {
				return tt.setupErr
			}

			server := &logBuffer{}
			err := tt.operation(operationArgs(startLogServer(t, server.ServeHTTP), "info"))
			assert.Equal(t, tt.wantLevel == "ERROR", err != nil, "error: %v", err)

			lines := server.lines(t)
			require.Len(t, lines, 1)
			assert.Equal(t, tt.wantLevel, lines[0]["level"])
			assert.Equal(t, tt.wantMsg, lines[0]["msg"])
			assert.Equal(t, "default", lines[0]["namespace"])
			assert.Equal(t, "my-pod", lines[0]["pod"])
			assert.Equal(t, "container-1", lines[0]["containerID"])
			assert.NotEmpty(t, lines[0]["duration"])
			for k, v := range tt.wantFields {
				assert.Equal(t, v, lines[0][k], k)
			}
			assert.Empty(t, fallback.String())

			report := server.operation(t)
			assert.Positive(t, report.DurationSeconds)
			report.DurationSeconds = 0
			assert.Equal(t, tt.wantReport, report)
		})
	}
}

// TestStatusLogsSuccessAtDebug tests that the frequent STATUS calls don't fill the logs.
func TestStatusLogsSuccessAtDebug(t *testing.T) {
	for level, want := range map[string]int{"info": 0, "debug": 2} {
		server := &logBuffer{}
		require.NoError(t, Status(operationArgs(startLogServer(t, server.ServeHTTP), level)))
		assert.Len(t, server.lines(t), want, level)
		assert.Equal(t, "succeeded", server.operation(t).Outcome, "must be reported at every log level")
	}
}

// TestConfigErrorsAreLogged tests that a config that can't be parsed is still logged.
func TestConfigErrorsAreLogged(t *testing.T) {
	t.Run("to the configured socket", func(t *testing.T) {
		server := &logBuffer{}
		args := operationArgs(startLogServer(t, server.ServeHTTP), "info")
		args.StdinData = bytes.Replace(args.StdinData, []byte(`{"cniVersion":"1.0.0"}`), []byte(`"invalid"`), 1)

		err := Add(args)
		require.ErrorContains(t, err, "unable to parse CNI ADD configuration")

		lines := server.lines(t)
		require.Len(t, lines, 1)
		assert.Equal(t, "CNI ADD failed", lines[0]["msg"])
		assert.Equal(t, err.Error(), lines[0]["error"])
		assert.Equal(t, "my-pod", lines[0]["pod"])
		assert.Equal(t, "failed", server.operation(t).Outcome)
	})

	t.Run("to stderr if the config has no usable socket", func(t *testing.T) {
		fallback := captureFallback(t)
		args := operationArgs("", "info")
		args.StdinData = []byte("{invalid")

		require.Error(t, Del(args))

		// The default socket exists only on nodes that run the installer
		lines := parseLines(t, fallback.String())
		require.Len(t, lines, 1)
		assert.Equal(t, "CNI DEL failed", lines[0]["msg"])
	})
}

// TestLogFallback tests that lines are written to the fallback, in order, if the server
// can't be reached or doesn't accept them.
func TestLogFallback(t *testing.T) {
	refuse := func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusBadRequest) }
	for name, socket := range map[string]string{
		"no server":        filepath.Join(t.TempDir(), "missing.sock"),
		"request rejected": startLogServer(t, refuse),
	} {
		t.Run(name, func(t *testing.T) {
			var fallback bytes.Buffer
			w := NewUDSLogWriter(socket, &fallback)
			var want strings.Builder
			for i := range 20 {
				_, err := fmt.Fprintf(io.MultiWriter(w, &want), "line %d\n", i)
				require.NoError(t, err)
			}
			require.NoError(t, w.Close())
			assert.Equal(t, want.String(), fallback.String())

			_, err := w.Write([]byte("late\n"))
			assert.ErrorIs(t, err, io.ErrClosedPipe)
		})
	}
}

// TestStalledLogServer tests that a server that never answers doesn't block logging, and
// delays the end of the operation by no more than logCloseTimeout.
func TestStalledLogServer(t *testing.T) {
	release := make(chan struct{})
	socket := startLogServer(t, func(http.ResponseWriter, *http.Request) { <-release })
	t.Cleanup(func() { close(release) }) // runs before the server is closed

	var fallback bytes.Buffer
	w := NewUDSLogWriter(socket, &fallback)
	start := time.Now()
	var want strings.Builder
	for i := range 20 {
		_, err := fmt.Fprintf(io.MultiWriter(w, &want), "line %d\n", i)
		require.NoError(t, err)
	}
	assert.Less(t, time.Since(start), logCloseTimeout, "writing must not wait for the server")

	w.Report(udslog.Operation{Command: "ADD"})
	require.NoError(t, w.Close())
	assert.Less(t, time.Since(start), 2*logCloseTimeout)
	assert.Equal(t, want.String(), fallback.String())
}

// TestLogsAreSentBeforeClose tests that lines are sent while an operation is running, so
// that they are not lost if the container runtime kills the plugin.
func TestLogsAreSentBeforeClose(t *testing.T) {
	server := &logBuffer{}
	w := NewUDSLogWriter(startLogServer(t, server.ServeHTTP), io.Discard)
	defer w.Close()
	_, err := io.WriteString(w, "{}\n")
	require.NoError(t, err)
	assert.Eventually(t, func() bool { return len(server.lines(t)) == 1 }, 5*time.Second, 5*time.Millisecond)
}
