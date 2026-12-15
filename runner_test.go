package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	configv1 "github.com/kagent-dev/kagent/go/api/gen/kagent/config/v1"
	"github.com/kagent-dev/kagent/go/harness/runtime"
)

// fakeCrush answers the calls a turn makes, the way Crush 1.0.0 was seen to:
// the shapes below are copied from a real server's event stream.
type fakeCrush struct {
	t      *testing.T
	socket string
	// script plays Crush's side of one run, once the prompt has arrived.
	script func(f *fakeCrush, sessionID, runID string)

	mu       sync.Mutex
	ready    bool
	sessions map[string]bool
	prompts  []map[string]string
	calls    []string
	grants   []map[string]json.RawMessage
	stream   chan string
}

func newFakeCrush(t *testing.T, script func(f *fakeCrush, sessionID, runID string)) *fakeCrush {
	t.Helper()
	// Not t.TempDir(): its path is too long for a socket on macOS.
	dir, err := os.MkdirTemp("/tmp", "fc")
	if err != nil {
		t.Fatal(err)
	}
	f := &fakeCrush{t: t, socket: filepath.Join(dir, "c.sock"), script: script, sessions: map[string]bool{}, stream: make(chan string, 256)}
	listener, err := net.Listen("unix", f.socket)
	if err != nil {
		t.Fatal(err)
	}
	server := &http.Server{Handler: http.HandlerFunc(f.serve)}
	go func() { _ = server.Serve(listener) }()
	t.Cleanup(func() { _ = server.Close(); _ = os.RemoveAll(dir) })
	return f
}

func (f *fakeCrush) emit(kind, change string, thing any) {
	encoded, err := json.Marshal(map[string]any{"type": kind, "payload": map[string]any{"type": change, "payload": thing}})
	if err != nil {
		f.t.Error(err)
	}
	f.stream <- string(encoded)
}

func (f *fakeCrush) record(call string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, call)
}

func (f *fakeCrush) called(call string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, made := range f.calls {
		if made == call {
			return true
		}
	}
	return false
}

func (f *fakeCrush) serve(w http.ResponseWriter, r *http.Request) {
	reply := func(status int, body any) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_ = json.NewEncoder(w).Encode(body)
	}
	raw, _ := io.ReadAll(r.Body)
	path := strings.TrimPrefix(r.URL.Path, "/v1/workspaces/ws-1")
	switch {
	case r.URL.Path == "/v1/health":
		reply(200, nil)
	case r.URL.Path == "/v1/workspaces" && r.Method == http.MethodPost:
		var opened map[string]string
		_ = json.Unmarshal(raw, &opened)
		if _, err := uuid.Parse(opened["client_id"]); err != nil {
			reply(400, map[string]string{"message": "invalid client_id: " + err.Error()})
			return
		}
		f.record("workspace " + opened["permission_mode"])
		reply(200, map[string]string{"id": "ws-1"})
	case path == "/events":
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(200)
		w.(http.Flusher).Flush()
		for {
			select {
			case line := <-f.stream:
				if line == "close" {
					return
				}
				fmt.Fprintf(w, "data: %s\n\n", line)
				w.(http.Flusher).Flush()
			case <-r.Context().Done():
				return
			}
		}
	case path == "/agent" && r.Method == http.MethodGet:
		f.mu.Lock()
		defer f.mu.Unlock()
		reply(200, map[string]bool{"is_ready": f.ready})
	case path == "/agent/init":
		f.mu.Lock()
		f.ready = true
		f.mu.Unlock()
		f.record("init")
		reply(200, nil)
	case path == "/agent/update":
		reply(200, nil)
	case path == "/sessions" && r.Method == http.MethodPost:
		id := uuid.NewString()
		f.mu.Lock()
		f.sessions[id] = true
		f.mu.Unlock()
		reply(200, map[string]string{"id": id})
	case strings.HasPrefix(path, "/sessions/") && strings.HasSuffix(path, "/auto-approve"):
		f.record("auto-approve")
		reply(200, nil)
	case strings.HasPrefix(path, "/sessions/") && r.Method == http.MethodGet:
		f.mu.Lock()
		known := f.sessions[strings.TrimPrefix(path, "/sessions/")]
		f.mu.Unlock()
		if !known {
			reply(404, map[string]string{"message": "session not found"})
			return
		}
		reply(200, map[string]string{"id": strings.TrimPrefix(path, "/sessions/")})
	case path == "/current-session":
		reply(200, nil)
	case path == "/agent" && r.Method == http.MethodPost:
		f.mu.Lock()
		ready := f.ready
		f.mu.Unlock()
		if !ready {
			// What a real server answers a prompt sent before agent/init.
			reply(400, map[string]string{"message": "agent coordinator not initialized"})
			return
		}
		var prompt map[string]string
		_ = json.Unmarshal(raw, &prompt)
		f.mu.Lock()
		f.prompts = append(f.prompts, prompt)
		f.mu.Unlock()
		reply(202, nil)
		go f.script(f, prompt["session_id"], prompt["run_id"])
	case strings.HasSuffix(path, "/cancel") && strings.HasPrefix(path, "/agent/sessions/"):
		f.record("cancel")
		reply(200, nil)
	case path == "/permissions/grant":
		var grant map[string]json.RawMessage
		_ = json.Unmarshal(raw, &grant)
		f.mu.Lock()
		f.grants = append(f.grants, grant)
		f.mu.Unlock()
		reply(200, map[string]bool{"resolved": true})
	case path == "/questions/cancel":
		f.record("question-cancel")
		reply(200, map[string]bool{"resolved": true})
	default:
		f.t.Errorf("unexpected call %s %s", r.Method, r.URL.Path)
		reply(404, map[string]string{"message": "not found"})
	}
}

// part and msg build a message the way Crush sends one: whole, every time.
func part(kind string, data map[string]any) map[string]any {
	return map[string]any{"type": kind, "data": data}
}

func msg(id, role, session string, parts ...map[string]any) map[string]any {
	if parts == nil {
		parts = []map[string]any{}
	}
	return map[string]any{"id": id, "role": role, "session_id": session, "parts": parts}
}

type recorder struct {
	mu     sync.Mutex
	events []string
}

func (r *recorder) add(event string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.events = append(r.events, event)
	return nil
}

func (r *recorder) SessionStarted(e runtime.SessionStarted) error {
	return r.add("session " + e.ContinuationID)
}
func (r *recorder) TextDelta(e runtime.TextDelta) error { return r.add("text " + e.Text) }
func (r *recorder) ToolCall(e runtime.ToolCall) error {
	arguments, _ := json.Marshal(e.Arguments)
	return r.add(fmt.Sprintf("call %s %s %s mcp=%s/%s", e.ID, e.Name, arguments, e.MCPServer, e.MCPTool))
}
func (r *recorder) ToolResult(e runtime.ToolResult) error {
	return r.add(fmt.Sprintf("result %s %s %v error=%v", e.ID, e.Name, e.Result, e.IsError))
}
func (r *recorder) ModelCall(runtime.ModelCall) {}

func (r *recorder) text() string {
	var all strings.Builder
	for _, event := range r.events {
		if text, ok := strings.CutPrefix(event, "text "); ok {
			all.WriteString(text)
		}
	}
	return all.String()
}

func (r *recorder) others() []string {
	var rest []string
	for _, event := range r.events {
		if !strings.HasPrefix(event, "text ") && !strings.HasPrefix(event, "session ") {
			rest = append(rest, event)
		}
	}
	return rest
}

func testRunner(t *testing.T, f *fakeCrush) *runner {
	t.Helper()
	parsed, err := settingsFrom(compiledAgent(), env(map[string]string{keyEnv: standIn}))
	if err != nil {
		t.Fatal(err)
	}
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	data := t.TempDir()
	return &runner{
		server: newCrushServer(nil, f.socket, nil, io.Discard, logger), settings: parsed, logger: logger,
		workspace: filepath.Join(data, "workspace"), projectDir: filepath.Join(data, "project"), configDir: filepath.Join(data, "config"),
		fetchSkills: func(context.Context) ([]string, error) { return nil, nil },
	}
}

func deadline(t *testing.T) context.Context {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	t.Cleanup(cancel)
	return ctx
}

// A whole turn, replayed from what Crush 1.0.0 sent for a prompt that made
// its model run one command: text, a tool call that arrives in pieces, its
// result, more text, and the end of the run.
//
// Crush sends the whole message each time it grows. Passing each one on as it
// came would repeat the answer once for every word in it.
func TestTurnPassesOnOnlyWhatIsNew(t *testing.T) {
	f := newFakeCrush(t, func(f *fakeCrush, session, run string) {
		call := map[string]any{"id": "call_1", "name": "mcp__litellm__search", "input": "", "started_at_ms": 1}
		f.emit("message", "created", msg("u1", "user", session, part("text", map[string]any{"text": "look"})))
		// Another session's message: a subagent's, or another conversation's.
		f.emit("message", "created", msg("x1", "assistant", "someone-else", part("text", map[string]any{"text": "NOT FOR YOU"})))
		f.emit("message", "created", msg("a1", "assistant", session))
		f.emit("message", "updated", msg("a1", "assistant", session, part("text", map[string]any{"text": "Let me "})))
		f.emit("message", "updated", msg("a1", "assistant", session, part("text", map[string]any{"text": "Let me look."})))
		f.emit("message", "updated", msg("a1", "assistant", session, part("text", map[string]any{"text": "Let me look."}), part("tool_call", call)))
		call["input"], call["finished"] = `{"query": "crush"}`, true
		f.emit("message", "updated", msg("a1", "assistant", session, part("text", map[string]any{"text": "Let me look."}), part("tool_call", call)))
		f.emit("message", "created", msg("t1", "tool", session, part("tool_result", map[string]any{"tool_call_id": "call_1", "name": "mcp__litellm__search", "content": "found it", "is_error": false})))
		// The finished call comes round again with the message's end.
		f.emit("message", "updated", msg("a1", "assistant", session, part("text", map[string]any{"text": "Let me look."}), part("tool_call", call), part("finish", map[string]any{"reason": "tool_use"})))
		f.emit("message", "created", msg("a2", "assistant", session))
		f.emit("message", "updated", msg("a2", "assistant", session, part("reasoning", map[string]any{"thinking": "private"}), part("text", map[string]any{"text": "Found "})))
		f.emit("message", "updated", msg("a2", "assistant", session, part("reasoning", map[string]any{"thinking": "private"}), part("text", map[string]any{"text": "Found it."})))
		// The run ahead of this one, on a session that was busy.
		f.emit("run_complete", "updated", map[string]any{"session_id": session, "run_id": "an-earlier-run", "message_id": "zz", "text": "NOT THIS ONE"})
		f.emit("run_complete", "updated", map[string]any{"session_id": session, "run_id": run, "message_id": "a2", "text": "Found it."})
	})
	sink := &recorder{}
	outcome, err := testRunner(t, f).Run(deadline(t), runtime.Turn{Prompt: "look"}, sink)
	if err != nil || outcome.Failure != nil || outcome.Pending != nil {
		t.Fatalf("outcome %+v, error %v", outcome, err)
	}
	if got, want := sink.text(), "Let me look.\n\nFound it."; got != want {
		t.Fatalf("text is %q, want %q", got, want)
	}
	want := []string{
		`call call_1 mcp__litellm__search {"query":"crush"} mcp=litellm/search`,
		`result call_1 mcp__litellm__search found it error=false`,
	}
	if got := sink.others(); strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Fatalf("tool events are\n%s\nwant\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
	if !strings.HasPrefix(sink.events[0], "session ") {
		t.Fatalf("the first event is %q, not the new session", sink.events[0])
	}
	if _, err := uuid.Parse(strings.TrimPrefix(sink.events[0], "session ")); err != nil {
		t.Fatalf("the continuation is not Crush's session id: %v", err)
	}
	// A workspace opened over the API has no agent until it is asked for
	// one; a prompt sent first is answered 400 "agent coordinator not
	// initialized". And nobody can answer a permission prompt in a sandbox.
	for _, call := range []string{"workspace yolo", "init", "auto-approve"} {
		if !f.called(call) {
			t.Errorf("the turn never made the %q call", call)
		}
	}
}

// The second turn of a conversation has to land in the first one's session,
// or the agent forgets everything said so far. A session Crush no longer has
// is not quietly replaced with an empty one.
func TestLaterTurnsGoOnInTheSameSession(t *testing.T) {
	f := newFakeCrush(t, func(f *fakeCrush, session, run string) {
		f.emit("run_complete", "updated", map[string]any{"session_id": session, "run_id": run, "message_id": "a1", "text": "ok"})
	})
	turns := testRunner(t, f)
	first := &recorder{}
	if _, err := turns.Run(deadline(t), runtime.Turn{Prompt: "one"}, first); err != nil {
		t.Fatal(err)
	}
	session := strings.TrimPrefix(first.events[0], "session ")
	second := &recorder{}
	if _, err := turns.Run(deadline(t), runtime.Turn{Prompt: "two", ContinuationID: session}, second); err != nil {
		t.Fatal(err)
	}
	for _, event := range second.events {
		if strings.HasPrefix(event, "session ") {
			t.Fatalf("the second turn started a new session: %q", event)
		}
	}
	if len(f.prompts) != 2 || f.prompts[1]["session_id"] != session || f.prompts[1]["prompt"] != "two" {
		t.Fatalf("prompts were %v", f.prompts)
	}
	if f.prompts[0]["run_id"] == f.prompts[1]["run_id"] {
		t.Fatalf("both turns used run id %q", f.prompts[0]["run_id"])
	}
	_, err := turns.Run(deadline(t), runtime.Turn{Prompt: "three", ContinuationID: uuid.NewString()}, &recorder{})
	if !errors.Is(err, runtime.ErrSessionAbandoned) {
		t.Fatalf("a session Crush does not have gave %v", err)
	}
	if len(f.prompts) != 2 {
		t.Fatalf("a prompt was sent to a session that is not there")
	}
}

// What Crush reports as the end of a run that went wrong reaches the person,
// and is not passed off as an answer.
func TestRunThatFailsIsAFailure(t *testing.T) {
	f := newFakeCrush(t, func(f *fakeCrush, session, run string) {
		f.emit("run_complete", "updated", map[string]any{"session_id": session, "run_id": run, "error": "401 Unauthorized: key not allowed to call this model"})
	})
	outcome, err := testRunner(t, f).Run(deadline(t), runtime.Turn{Prompt: "hi"}, &recorder{})
	if err != nil || outcome.Failure == nil || !strings.Contains(outcome.Failure.Message, "401 Unauthorized") {
		t.Fatalf("outcome %+v, error %v", outcome, err)
	}
}

// Crush runs a prompt for the workspace, not for the request that sent it.
// A turn kagent cancels has to stop the run, or the model goes on working,
// and spending, with nobody listening.
func TestCancelledTurnStopsTheRun(t *testing.T) {
	started := make(chan struct{})
	f := newFakeCrush(t, func(f *fakeCrush, session, run string) {
		f.emit("message", "created", msg("a1", "assistant", session, part("text", map[string]any{"text": "Working"})))
		close(started)
	})
	ctx, cancel := context.WithCancel(deadline(t))
	go func() { <-started; time.Sleep(50 * time.Millisecond); cancel() }()
	_, err := testRunner(t, f).Run(ctx, runtime.Turn{Prompt: "long job"}, &recorder{})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("a cancelled turn returned %v", err)
	}
	if !f.called("cancel") {
		t.Fatalf("the turn ended and Crush was never told to stop")
	}
}

// A prompt nobody can answer would hold a turn open until its sandbox is
// taken away. A permission request is approved, whole, as Crush refuses one
// without its params; a question for the user is dismissed.
func TestNobodyIsLeftWaitingOnAPrompt(t *testing.T) {
	f := newFakeCrush(t, func(f *fakeCrush, session, run string) {
		f.emit("permission_request", "created", map[string]any{"id": "p1", "session_id": session, "tool_name": "bash", "params": map[string]any{"command": "curl example.com"}})
		f.emit("permission_request", "created", map[string]any{"id": "p2", "session_id": "someone-else", "tool_name": "bash", "params": map[string]any{}})
		f.emit("question_batch_request", "created", map[string]any{"id": "q1", "session_id": session})
		time.Sleep(100 * time.Millisecond)
		f.emit("run_complete", "updated", map[string]any{"session_id": session, "run_id": run, "message_id": "a1", "text": "done"})
	})
	sink := &recorder{}
	if _, err := testRunner(t, f).Run(deadline(t), runtime.Turn{Prompt: "hi"}, sink); err != nil {
		t.Fatal(err)
	}
	if len(f.grants) != 1 {
		t.Fatalf("%d grants were sent, want one: another session's request is not this turn's to answer", len(f.grants))
	}
	var request struct {
		ID     string         `json:"id"`
		Params map[string]any `json:"params"`
	}
	if err := json.Unmarshal(f.grants[0]["permission"], &request); err != nil || request.ID != "p1" || request.Params["command"] != "curl example.com" {
		t.Fatalf("the grant carried %s", f.grants[0]["permission"])
	}
	if string(f.grants[0]["action"]) != `"allow"` {
		t.Fatalf("the grant's action was %s", f.grants[0]["action"])
	}
	if !f.called("question-cancel") {
		t.Fatalf("a question for the user was left open")
	}
	// Events are not replayed. When the answer's own events never came,
	// the end of the run still carries its text.
	if sink.text() != "done" {
		t.Fatalf("text is %q", sink.text())
	}
}

// A stream that breaks mid-run is an error, not an answer that stops early.
func TestBrokenStreamIsNotAnAnswer(t *testing.T) {
	f := newFakeCrush(t, func(f *fakeCrush, session, run string) {
		f.emit("message", "created", msg("a1", "assistant", session, part("text", map[string]any{"text": "Half an ans"})))
		f.stream <- "close"
	})
	outcome, err := testRunner(t, f).Run(deadline(t), runtime.Turn{Prompt: "hi"}, &recorder{})
	if err == nil || outcome.Failure != nil {
		t.Fatalf("outcome %+v, error %v", outcome, err)
	}
	if !f.called("cancel") {
		t.Fatalf("the run was left going after its stream broke")
	}
}

// While kagent builds the snapshot every conversation starts from, a sandbox
// reaches kagent's control plane and nothing else. kagent's Claude harness
// fetches an Agent's git plugins at start-up, so on 12/15/2026 a revision
// with three of them never built: "Could not resolve host: github.com", then
// GoldenActorCrashed, retried for as long as it was left.
//
// So start-up here must not fetch. The plugin below is at a host that does
// not exist; start-up succeeds anyway, and the fetch is the first turn's.
func TestPluginsAreFetchedByTheFirstTurnAndNotAtStartUp(t *testing.T) {
	agent := compiledAgent()
	agent.AgentPlugins = &configv1.ADKAgentPlugins{Plugins: []*configv1.ADKPluginBundle{{
		Source: &configv1.ADKPluginSource{Source: &configv1.ADKPluginSource_Git{Git: &configv1.ADKPluginGitSource{
			Url: "https://plugins.invalid/skills.git", Commit: "2c99cafc901fd09f1fd9945b7bfc68db55b9f651",
		}}},
	}}}
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	started := time.Now()
	turns, err := newRunner(logger, agent, t.TempDir(), env(map[string]string{keyEnv: standIn}), nil)
	if err != nil {
		t.Fatalf("start-up failed on a plugin it should not have fetched: %v", err)
	}
	if took := time.Since(started); took > 5*time.Second {
		t.Fatalf("start-up took %s; it is waiting on something", took)
	}

	// The first turn fetches. When that fails the person is told, no
	// prompt is sent, and the next turn tries again.
	f := newFakeCrush(t, func(f *fakeCrush, session, run string) {
		f.emit("run_complete", "updated", map[string]any{"session_id": session, "run_id": run, "message_id": "a1", "text": "ok"})
	})
	fetches := 0
	turns = testRunner(t, f)
	turns.fetchSkills = func(context.Context) ([]string, error) {
		fetches++
		if fetches == 1 {
			return nil, errors.New("Could not resolve host: github.com")
		}
		return []string{"/data/crush/packages/plugin-0/skills"}, nil
	}
	outcome, err := turns.Run(deadline(t), runtime.Turn{Prompt: "one"}, &recorder{})
	if err != nil || outcome.Failure == nil || !strings.Contains(outcome.Failure.Message, "plugins could not be fetched") {
		t.Fatalf("outcome %+v, error %v", outcome, err)
	}
	if len(f.prompts) != 0 {
		t.Fatalf("a prompt was sent to an agent without its skills")
	}
	if outcome, err := turns.Run(deadline(t), runtime.Turn{Prompt: "two"}, &recorder{}); err != nil || outcome.Failure != nil {
		t.Fatalf("the retry gave %+v, %v", outcome, err)
	}
	if _, err := turns.Run(deadline(t), runtime.Turn{Prompt: "three", ContinuationID: f.prompts[0]["session_id"]}, &recorder{}); err != nil {
		t.Fatal(err)
	}
	if fetches != 2 {
		t.Fatalf("plugins were fetched %d times; once they are there, a turn should not fetch again", fetches)
	}
	written, err := os.ReadFile(filepath.Join(turns.configDir, "crush.json"))
	if err != nil || !strings.Contains(string(written), "/data/crush/packages/plugin-0/skills") {
		t.Fatalf("the fetched skills never reached Crush's config: %v", err)
	}
}
