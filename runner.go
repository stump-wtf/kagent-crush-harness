// One Turn Of A Conversation
//
// kagent hands this a prompt and a sink. It sends the prompt to Crush, turns
// the events Crush sends back into text, tool calls and tool results, and
// returns when Crush says the run is over.
//
// One kagent conversation is one Crush session. The session's id is what
// kagent stores as the continuation, so the next turn, or the next sandbox
// that picks the conversation up, goes on in the same session.
//
// Nobody is there to answer a prompt. Crush's permission questions are
// approved, as `crush run` does, and the questions its agent asks a user are
// dismissed. The sandbox is what holds the agent in, not the prompts.
//
// @joestump 12/15/2026 - Added.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/kagent-dev/kagent/go/harness/runtime"
)

// How long Crush gets to set its agent up, which includes reaching its MCP
// servers.
const readyTimeout = 60 * time.Second

type runner struct {
	server    *crushServer
	settings  settings
	workspace string
	// Crush's own files for the workspace, kept out of the checkout.
	projectDir string
	configDir  string
	// fetchSkills returns the directories of the Agent's skills, fetching
	// what is not there yet.
	fetchSkills func(context.Context) ([]string, error)
	logger      *slog.Logger

	// kagent runs one turn at a time. This is for the day it does not.
	mu       sync.Mutex
	prepared bool
}

// prepare fetches the Agent's plugins and writes Crush's config, once for
// each start of this program. It is done here and not at start-up because
// this is the first moment the sandbox can reach anything.
func (r *runner) prepare(ctx context.Context) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.prepared {
		return nil
	}
	if err := os.MkdirAll(r.workspace, 0o755); err != nil {
		return fmt.Errorf("create the workspace: %w", err)
	}
	paths, err := r.fetchSkills(ctx)
	if err != nil {
		return &pluginError{err}
	}
	r.settings.SkillsPaths = paths
	if err := r.settings.write(r.configDir); err != nil {
		return err
	}
	r.prepared = true
	return nil
}

// A pluginError is a plugin that could not be fetched. The person is told,
// because the next turn tries again and may well work.
type pluginError struct{ err error }

func (e *pluginError) Error() string { return e.err.Error() }
func (e *pluginError) Unwrap() error { return e.err }

type message struct {
	ID        string `json:"id"`
	Role      string `json:"role"`
	SessionID string `json:"session_id"`
	Parts     []struct {
		Type string          `json:"type"`
		Data json.RawMessage `json:"data"`
	} `json:"parts"`
}

type runComplete struct {
	SessionID string `json:"session_id"`
	RunID     string `json:"run_id"`
	MessageID string `json:"message_id"`
	Text      string `json:"text"`
	Error     string `json:"error"`
	Cancelled bool   `json:"cancelled"`
}

// Run is one turn. It returns a Failure for what the person can be told and
// an error for the rest.
func (r *runner) Run(ctx context.Context, turn runtime.Turn, sink runtime.EventSink) (runtime.Outcome, error) {
	if turn.InputResponse != nil {
		// This never asks kagent for input, so there is nothing to answer.
		return runtime.Outcome{}, fmt.Errorf("the Crush harness has no pending request to answer")
	}
	if err := r.prepare(ctx); err != nil {
		var plugins *pluginError
		if errors.As(err, &plugins) {
			r.logger.Error("could not fetch the Agent's plugins", "error", err)
			return runtime.Outcome{Failure: &runtime.Failure{Message: "The agent's plugins could not be fetched, so the turn did not start. Send the message again to retry."}}, nil
		}
		return runtime.Outcome{}, err
	}
	if err := r.server.ensure(ctx); err != nil {
		return runtime.Outcome{}, err
	}
	// A client is one event stream. A new one each turn means a turn never
	// inherits what an earlier one left half read.
	clientID := uuid.NewString()
	var workspace struct {
		ID string `json:"id"`
	}
	if err := r.server.must(ctx, http.MethodPost, "/v1/workspaces", map[string]any{
		"path": r.workspace, "client_id": clientID, "permission_mode": "yolo", "data_dir": r.projectDir,
	}, &workspace); err != nil {
		return runtime.Outcome{}, err
	}
	base := "/v1/workspaces/" + workspace.ID
	streamCtx, closeStream := context.WithCancel(ctx)
	defer closeStream()
	stream, streamErr, err := r.server.events(streamCtx, workspace.ID, clientID)
	if err != nil {
		return runtime.Outcome{}, err
	}
	if err := r.waitForAgent(ctx, base); err != nil {
		return runtime.Outcome{}, err
	}
	sessionID, err := r.session(ctx, base, turn.ContinuationID, sink)
	if err != nil {
		return runtime.Outcome{}, err
	}
	// Both are best effort. Without the first a tool that needs permission
	// raises a request, which the loop below approves anyway.
	if status, err := r.server.call(ctx, http.MethodPost, base+"/sessions/"+sessionID+"/auto-approve", nil, nil); err != nil || status >= 300 {
		r.logger.Warn("crush did not turn on auto-approve for the session", "status", status, "error", err)
	}
	if status, err := r.server.call(ctx, http.MethodPost, base+"/current-session?client_id="+clientID, map[string]string{"session_id": sessionID}, nil); err != nil || status >= 300 {
		r.logger.Warn("crush did not take the current session", "status", status, "error", err)
	}

	// Crush runs the prompt for the workspace, not for this request, so a
	// turn that is cancelled has to say so or the run goes on.
	cancelRun := func() {
		cancelCtx, done := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer done()
		if status, err := r.server.call(cancelCtx, http.MethodPost, base+"/agent/sessions/"+sessionID+"/cancel", nil, nil); err != nil || status >= 300 {
			r.logger.Warn("crush did not cancel the run", "status", status, "error", err)
		}
	}
	runID := uuid.NewString()
	if err := r.server.must(ctx, http.MethodPost, base+"/agent", map[string]string{
		"session_id": sessionID, "run_id": runID, "prompt": turn.Prompt,
	}, nil); err != nil {
		return runtime.Outcome{}, err
	}

	seen := newTranscript(r.settings, sink)
	for {
		select {
		case <-ctx.Done():
			cancelRun()
			return runtime.Outcome{}, ctx.Err()
		case next, open := <-stream:
			if !open {
				cancelRun()
				return runtime.Outcome{}, fmt.Errorf("crush's event stream ended before the run did: %w", cmpErr(streamErr(), errors.New("stream closed")))
			}
			switch next.Type {
			case "message":
				var current message
				if err := json.Unmarshal(next.Payload.Payload, &current); err != nil {
					cancelRun()
					return runtime.Outcome{}, fmt.Errorf("decode a message from crush: %w", err)
				}
				// A subagent's messages are in a session of its own.
				if current.SessionID != sessionID {
					continue
				}
				if err := seen.add(current); err != nil {
					cancelRun()
					return runtime.Outcome{}, err
				}
			case "permission_request":
				var request struct {
					SessionID string `json:"session_id"`
				}
				if json.Unmarshal(next.Payload.Payload, &request) != nil || request.SessionID != sessionID {
					continue
				}
				// The request goes back whole; crush refuses one without its params.
				grant := map[string]any{"permission": next.Payload.Payload, "action": "allow"}
				if status, err := r.server.call(ctx, http.MethodPost, base+"/permissions/grant", grant, nil); err != nil || status >= 300 {
					r.logger.Warn("crush did not take a permission grant", "status", status, "error", err)
				}
			case "question_batch_request":
				if status, err := r.server.call(ctx, http.MethodPost, base+"/questions/cancel", nil, nil); err != nil || status >= 300 {
					r.logger.Warn("crush did not dismiss a question", "status", status, "error", err)
				}
			case "run_complete":
				var done runComplete
				if json.Unmarshal(next.Payload.Payload, &done) != nil {
					continue
				}
				// A prompt sent to a busy session waits its turn, and the
				// first run to finish may be the one ahead of it.
				if done.RunID != runID {
					continue
				}
				if done.Error != "" {
					return runtime.Outcome{Failure: &runtime.Failure{Message: "Crush could not finish the turn: " + done.Error}}, nil
				}
				if done.Cancelled {
					return runtime.Outcome{Failure: &runtime.Failure{Message: "The turn was cancelled in Crush."}}, nil
				}
				// Events are not replayed. If the answer's own events were
				// missed, the text here is all of it.
				if err := seen.finish(done.MessageID, done.Text); err != nil {
					return runtime.Outcome{}, err
				}
				return runtime.Outcome{}, nil
			}
		}
	}
}

func cmpErr(first, second error) error {
	if first != nil {
		return first
	}
	return second
}

// waitForAgent sets Crush's agent up and waits for it. A workspace opened over
// the API starts without one.
func (r *runner) waitForAgent(ctx context.Context, base string) error {
	deadline := time.Now().Add(readyTimeout)
	asked := false
	for {
		var info struct {
			IsReady bool `json:"is_ready"`
		}
		status, err := r.server.call(ctx, http.MethodGet, base+"/agent", nil, &info)
		if err == nil && status < 300 && info.IsReady {
			// As `crush run` does, so the agent has its MCP tools.
			if status, err := r.server.call(ctx, http.MethodPost, base+"/agent/update", nil, nil); err != nil || status >= 300 {
				r.logger.Warn("crush did not reload its agent", "status", status, "error", err)
			}
			return nil
		}
		if !asked {
			asked = true
			if status, err := r.server.call(ctx, http.MethodPost, base+"/agent/init", nil, nil); err != nil || status >= 300 {
				return fmt.Errorf("crush could not set its agent up (status %d): check the model and its key: %v", status, err)
			}
			continue
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("crush's agent was not ready within %s", readyTimeout)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(200 * time.Millisecond):
		}
	}
}

// session returns the Crush session of this conversation, making one for a
// conversation that has none.
func (r *runner) session(ctx context.Context, base, continuation string, sink runtime.EventSink) (string, error) {
	if continuation != "" {
		status, err := r.server.call(ctx, http.MethodGet, base+"/sessions/"+continuation, nil, nil)
		if err != nil {
			return "", err
		}
		if status == http.StatusNotFound {
			// kagent keeps the id and Crush keeps the session, both under
			// /data. One without the other is a conversation that cannot go on.
			return "", fmt.Errorf("crush has no session %s: %w", continuation, runtime.ErrSessionAbandoned)
		}
		if status >= 300 {
			return "", fmt.Errorf("read crush session %s: crush answered %d", continuation, status)
		}
		return continuation, nil
	}
	var created struct {
		ID string `json:"id"`
	}
	if err := r.server.must(ctx, http.MethodPost, base+"/sessions", map[string]string{"title": "kagent"}, &created); err != nil {
		return "", err
	}
	if created.ID == "" {
		return "", fmt.Errorf("crush made a session with no id")
	}
	if err := sink.SessionStarted(runtime.SessionStarted{ContinuationID: created.ID}); err != nil {
		return "", err
	}
	return created.ID, nil
}

// A transcript remembers what of each message has been passed on. Crush sends
// a whole message every time it changes, and kagent wants only what is new.
type transcript struct {
	settings settings
	sink     runtime.EventSink
	// text sent so far, by message id and part index
	text map[string]string
	// tool calls and results passed on, by tool call id
	calls, results map[string]bool
	toolNames      map[string]string
	// whether any text has gone out, and whether the last ended a line
	wrote, endedLine bool
	lastTextMessage  string
}

func newTranscript(s settings, sink runtime.EventSink) *transcript {
	return &transcript{settings: s, sink: sink, text: map[string]string{}, calls: map[string]bool{}, results: map[string]bool{}, toolNames: map[string]string{}}
}

func (t *transcript) add(current message) error {
	for index, part := range current.Parts {
		switch {
		case current.Role == "assistant" && part.Type == "text":
			var text struct {
				Text   string `json:"text"`
				Hidden bool   `json:"hidden"`
			}
			if json.Unmarshal(part.Data, &text) != nil || text.Hidden {
				continue
			}
			if err := t.emit(fmt.Sprintf("%s/%d", current.ID, index), current.ID, text.Text); err != nil {
				return err
			}
		case current.Role == "assistant" && part.Type == "tool_call":
			var call struct {
				ID       string `json:"id"`
				Name     string `json:"name"`
				Input    string `json:"input"`
				Finished bool   `json:"finished"`
			}
			// Unfinished means the arguments are still arriving.
			if json.Unmarshal(part.Data, &call) != nil || !call.Finished || call.ID == "" || t.calls[call.ID] {
				continue
			}
			t.calls[call.ID], t.toolNames[call.ID] = true, call.Name
			arguments := map[string]any{}
			if strings.TrimSpace(call.Input) != "" && json.Unmarshal([]byte(call.Input), &arguments) != nil {
				arguments = map[string]any{"input": call.Input}
			}
			server, tool := t.settings.mcpTool(call.Name)
			if err := t.sink.ToolCall(runtime.ToolCall{ID: call.ID, Name: call.Name, Arguments: arguments, MCPServer: server, MCPTool: tool}); err != nil {
				return err
			}
		case current.Role == "tool" && part.Type == "tool_result":
			var result struct {
				ToolCallID string `json:"tool_call_id"`
				Name       string `json:"name"`
				Content    string `json:"content"`
				IsError    bool   `json:"is_error"`
			}
			if json.Unmarshal(part.Data, &result) != nil || result.ToolCallID == "" || t.results[result.ToolCallID] {
				continue
			}
			// kagent pairs a result with its call. A result whose call was
			// missed would have nothing to pair with.
			if !t.calls[result.ToolCallID] {
				continue
			}
			t.results[result.ToolCallID] = true
			name := result.Name
			if name == "" {
				name = t.toolNames[result.ToolCallID]
			}
			if err := t.sink.ToolResult(runtime.ToolResult{ID: result.ToolCallID, Name: name, Result: result.Content, IsError: result.IsError}); err != nil {
				return err
			}
		}
	}
	return nil
}

// emit passes on what a text part has gained since it was last seen.
func (t *transcript) emit(key, messageID, text string) error {
	sent := t.text[key]
	// Crush only ever adds to a part. One that changed some other way has
	// nothing that can be sent as an addition.
	if !strings.HasPrefix(text, sent) || len(text) == len(sent) {
		return nil
	}
	added := text[len(sent):]
	t.text[key] = text
	// kagent joins every piece into one answer. Text before a tool call and
	// text after it are separate messages in Crush, and run together without
	// a break.
	if t.wrote && t.lastTextMessage != messageID && !t.endedLine {
		added = "\n\n" + added
	}
	t.wrote, t.lastTextMessage, t.endedLine = true, messageID, strings.HasSuffix(added, "\n")
	return t.sink.TextDelta(runtime.TextDelta{Text: added})
}

// finish sends the final answer if its own events never arrived.
func (t *transcript) finish(messageID, text string) error {
	if messageID == "" || text == "" {
		return nil
	}
	for key := range t.text {
		if strings.HasPrefix(key, messageID+"/") {
			return nil
		}
	}
	return t.emit(messageID+"/0", messageID, text)
}
