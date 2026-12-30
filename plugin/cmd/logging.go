package cmd

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"sync"
	"time"

	"github.com/bartlettc22/gopher-cni/internal/udslog"
	"github.com/containernetworking/cni/pkg/skel"
	cnitypes "github.com/containernetworking/cni/pkg/types"
)

const (
	// logSendTimeout limits a single request to the log server
	logSendTimeout = 2 * time.Second

	// logCloseTimeout limits how long unsent logs can hold up the result of a CNI operation
	logCloseTimeout = 500 * time.Millisecond
)

// logFallback receives log lines that could not be sent to the log server. The container
// runtime collects the plugin's stderr; containerd writes it to its own log if the
// operation succeeded, and returns only the operation's error if it failed.
var logFallback io.Writer = os.Stderr

// UDSLogWriter is an io.Writer that sends log lines to the log server in the installer
// pod, over a Unix domain socket. Lines are sent in the background, so that a slow
// server does not slow down the CNI operation. Lines that can't be sent are written to
// the fallback writer.
type UDSLogWriter struct {
	client   *http.Client
	endpoint string
	fallback io.Writer

	ctx    context.Context
	cancel context.CancelFunc
	wake   chan struct{} // signals that there are pending lines, or that the writer is closed
	done   chan struct{} // closed when all lines have been handled

	mu      sync.Mutex
	pending []byte
	closed  bool
}

// NewUDSLogWriter creates a writer that sends logs to the server listening on socketPath.
// It must be closed for all lines to be sent.
func NewUDSLogWriter(socketPath string, fallback io.Writer) *UDSLogWriter {
	ctx, cancel := context.WithCancel(context.Background())
	w := &UDSLogWriter{
		client: &http.Client{
			Transport: &http.Transport{
				DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
					var d net.Dialer
					return d.DialContext(ctx, "unix", socketPath)
				},
			},
			Timeout: logSendTimeout,
		},
		// The scheme and host don't matter for UDS
		endpoint: "http://unix" + udslog.UDSLogPath,
		fallback: fallback,
		ctx:      ctx,
		cancel:   cancel,
		wake:     make(chan struct{}, 1),
		done:     make(chan struct{}),
	}
	go w.run()
	return w
}

// Write queues a log line to be sent. It never blocks on the log server.
func (w *UDSLogWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.closed {
		return 0, io.ErrClosedPipe
	}
	w.pending = append(w.pending, p...)
	w.signal()
	return len(p), nil
}

// Close waits for queued lines to be sent. Lines that have not been sent within
// logCloseTimeout are written to the fallback writer instead.
func (w *UDSLogWriter) Close() error {
	w.mu.Lock()
	w.closed = true
	w.signal()
	w.mu.Unlock()

	timer := time.AfterFunc(logCloseTimeout, w.cancel)
	defer timer.Stop()
	<-w.done
	w.cancel()
	w.client.CloseIdleConnections()
	return nil
}

func (w *UDSLogWriter) signal() {
	select {
	case w.wake <- struct{}{}:
	default:
	}
}

// run sends lines as they are queued, batching those that arrive during a request.
func (w *UDSLogWriter) run() {
	defer close(w.done)
	for range w.wake {
		w.mu.Lock()
		batch, closed := w.pending, w.closed
		w.pending = nil
		w.mu.Unlock()

		if len(batch) > 0 {
			if err := w.send(batch); err != nil {
				_, _ = w.fallback.Write(batch)
			}
		}
		// Nothing can be queued after closing, so this was the last batch
		if closed {
			return
		}
	}
}

func (w *UDSLogWriter) send(batch []byte) error {
	req, err := http.NewRequestWithContext(w.ctx, http.MethodPost, w.endpoint, bytes.NewReader(batch))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/x-ndjson")
	resp, err := w.client.Do(req)
	if err != nil {
		return fmt.Errorf("failed to send logs to UDS: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("UDS server returned status: %d", resp.StatusCode)
	}
	return nil
}

// logConfig is the part of the plugin config that is needed for logging. It is parsed
// separately so that problems with the rest of the config can be logged.
type logConfig struct {
	Level      string `json:"log_level"`
	UDSAddress string `json:"log_uds_address"`
}

// newLogger returns a logger for a CNI operation, and a function that must be called for
// all of its logs to be sent. If the config can't be parsed, it logs to the default socket.
func newLogger(args *skel.CmdArgs, command string) (*slog.Logger, func()) {
	var conf logConfig
	if err := json.Unmarshal(args.StdinData, &conf); err != nil {
		conf = logConfig{UDSAddress: udslog.DefaultSocketAddress}
	}
	if conf.UDSAddress == "" {
		// Send nowhere if UDS logging is disabled
		return slog.New(slog.DiscardHandler), func() {}
	}

	level := slog.LevelInfo
	switch conf.Level {
	case "debug":
		level = slog.LevelDebug
	case "warn":
		level = slog.LevelWarn
	case "error":
		level = slog.LevelError
	}

	writer := NewUDSLogWriter(conf.UDSAddress, logFallback)
	log := slog.New(slog.NewJSONHandler(writer, &slog.HandlerOptions{Level: level})).With(
		"eventID", rand.Text(),
		"cmd", command,
	)

	// STATUS is not about a specific container
	if args.ContainerID != "" {
		log = log.With(
			"containerID", args.ContainerID,
			"netNSName", args.Netns,
			"interface", args.IfName,
		)
	}
	k8sArgs := K8sArgs{}
	if err := cnitypes.LoadArgs(args.Args, &k8sArgs); err == nil && k8sArgs.K8S_POD_NAME != "" {
		log = log.With("namespace", string(k8sArgs.K8S_POD_NAMESPACE), "pod", string(k8sArgs.K8S_POD_NAME))
	}

	return log, func() { _ = writer.Close() }
}
