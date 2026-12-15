// Crush's Server, And How This Talks To It
//
// `crush server` listens on a Unix socket and speaks HTTP. This starts one,
// keeps it running, and makes the few calls a turn needs: open the workspace,
// follow its events, send a prompt.
//
// The server is started by the first turn and never before. Substrate takes a
// snapshot of a sandbox once it is ready and starts every conversation from
// it, with /data put back afterwards. Crush keeps its sessions in a SQLite
// file under /data and holds it open, so a server that was already running in
// the snapshot would be writing to a file that is no longer there.
//
// @joestump 12/15/2026 - Added.
package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/exec"
	"sync"
	"time"
)

// How long a new server gets to answer its health check.
const startTimeout = 30 * time.Second

type crushServer struct {
	// command starts the server; the socket is passed with --host.
	command []string
	socket  string
	env     []string
	logs    io.Writer
	logger  *slog.Logger

	mu     sync.Mutex
	exited chan struct{}
	// stop ends the server this started; the tests use it.
	stop   func()
	client *http.Client
}

func newCrushServer(command []string, socket string, env []string, logs io.Writer, logger *slog.Logger) *crushServer {
	dial := func(ctx context.Context, _, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, "unix", socket)
	}
	return &crushServer{
		command: command, socket: socket, env: env, logs: logs, logger: logger,
		// No timeout on the client: the event stream stays open for a turn.
		client: &http.Client{Transport: &http.Transport{DialContext: dial}},
	}
}

// ensure starts the server unless one this process started is still running.
func (s *crushServer) ensure(ctx context.Context) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.exited != nil {
		select {
		case <-s.exited:
		default:
			return nil
		}
	}
	exited := make(chan struct{})
	// With no command the server is somebody else's to run, as in the tests.
	if len(s.command) > 0 {
		// A socket left by a server that died would make the new one fail
		// to listen.
		if err := os.Remove(s.socket); err != nil && !errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("clear Crush's socket: %w", err)
		}
		// Not CommandContext: the server outlives the turn that started it.
		cmd := exec.Command(s.command[0], append(s.command[1:], "server", "--host", "unix://"+s.socket)...)
		cmd.Env, cmd.Stdout, cmd.Stderr = s.env, s.logs, s.logs
		if err := cmd.Start(); err != nil {
			return fmt.Errorf("start crush server: %w", err)
		}
		s.stop = func() { _ = cmd.Process.Kill(); <-exited }
		go func() {
			err := cmd.Wait()
			s.logger.Warn("crush server exited", "error", err)
			close(exited)
		}()
	}
	s.exited = exited
	deadline := time.Now().Add(startTimeout)
	for {
		status, err := s.call(ctx, http.MethodGet, "/v1/health", nil, nil)
		if err == nil && status == http.StatusOK {
			return nil
		}
		select {
		case <-exited:
			return fmt.Errorf("crush server exited before it was ready")
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(100 * time.Millisecond):
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("crush server did not answer within %s: %v", startTimeout, err)
		}
	}
}

// call makes one request and decodes a JSON answer into out, when both are
// there. An HTTP error status is returned, not turned into an error.
func (s *crushServer) call(ctx context.Context, method, path string, in, out any) (int, error) {
	var body io.Reader
	if in != nil {
		encoded, err := json.Marshal(in)
		if err != nil {
			return 0, err
		}
		body = bytes.NewReader(encoded)
	}
	request, err := http.NewRequestWithContext(ctx, method, "http://crush"+path, body)
	if err != nil {
		return 0, err
	}
	if in != nil {
		request.Header.Set("Content-Type", "application/json")
	}
	response, err := s.client.Do(request)
	if err != nil {
		return 0, err
	}
	defer response.Body.Close()
	raw, err := io.ReadAll(response.Body)
	if err != nil {
		return response.StatusCode, err
	}
	if out != nil && response.StatusCode < 300 && len(bytes.TrimSpace(raw)) > 0 {
		if err := json.Unmarshal(raw, out); err != nil {
			return response.StatusCode, fmt.Errorf("decode %s %s: %w", method, path, err)
		}
	}
	return response.StatusCode, nil
}

// must is call for a request that has to succeed.
func (s *crushServer) must(ctx context.Context, method, path string, in, out any) error {
	status, err := s.call(ctx, method, path, in, out)
	if err != nil {
		return fmt.Errorf("%s %s: %w", method, path, err)
	}
	if status >= 300 {
		return fmt.Errorf("%s %s: crush answered %d", method, path, status)
	}
	return nil
}

// An event is one line of the stream: what it is about, then what happened to
// it (created, updated, deleted) around the thing itself.
type event struct {
	Type    string `json:"type"`
	Payload struct {
		Type    string          `json:"type"`
		Payload json.RawMessage `json:"payload"`
	} `json:"payload"`
}

// events follows a workspace until ctx ends or the stream breaks. The channel
// is closed either way; a broken stream leaves its error in the returned
// function.
func (s *crushServer) events(ctx context.Context, workspaceID, clientID string) (<-chan event, func() error, error) {
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://crush/v1/workspaces/"+workspaceID+"/events?client_id="+clientID, nil)
	if err != nil {
		return nil, nil, err
	}
	request.Header.Set("Accept", "text/event-stream")
	response, err := s.client.Do(request)
	if err != nil {
		return nil, nil, fmt.Errorf("open crush's event stream: %w", err)
	}
	if response.StatusCode != http.StatusOK {
		response.Body.Close()
		return nil, nil, fmt.Errorf("open crush's event stream: crush answered %d", response.StatusCode)
	}
	stream := make(chan event, 64)
	var streamErr error
	go func() {
		defer close(stream)
		defer response.Body.Close()
		// A message event carries the whole message every time, so a
		// line can be far longer than a Scanner allows.
		reader := bufio.NewReaderSize(response.Body, 64<<10)
		for {
			line, err := reader.ReadBytes('\n')
			if data, ok := bytes.CutPrefix(bytes.TrimSpace(line), []byte("data:")); ok {
				var next event
				if decodeErr := json.Unmarshal(data, &next); decodeErr != nil {
					s.logger.Warn("skipping an event crush sent that is not JSON", "error", decodeErr)
				} else {
					select {
					case stream <- next:
					case <-ctx.Done():
						return
					}
				}
			}
			if err != nil {
				if ctx.Err() == nil {
					streamErr = err
				}
				return
			}
		}
	}()
	return stream, func() error { return streamErr }, nil
}
