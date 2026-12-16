package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	configv1 "github.com/kagent-dev/kagent/go/api/gen/kagent/config/v1"
	"github.com/kagent-dev/kagent/go/harness/runtime"
)

// The Crush this is written against. The image build runs this test with
// that release on PATH; anywhere else it is skipped.
const crushVersion = "v1.0.0"

// liveDeadline is a turn's budget when the real Crush is in it: starting the
// server, initializing its agent and its MCP clients all count. The shared
// 20s deadline fits the fake server, which is instant; on a loaded CI runner
// a cold Crush start took most of it, and the turn died on the deadline
// rather than on anything Crush did wrong (run 22781).
//
// @joestump 12/16/2026 - Added for the import PR's first CI run.
func liveDeadline(t *testing.T) context.Context {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	t.Cleanup(cancel)
	return ctx
}

// standInServices is LiteLLM as far as Crush can tell: a chat API that streams
// a canned answer, or one command to run first, and an MCP endpoint with one
// tool. It keeps what it was sent.
type standInServices struct {
	mu       sync.Mutex
	chatAuth []string
	affinity []string
	mcpAuth  []string
	systems  []string
	tools    []string
}

func (s *standInServices) handler(t *testing.T) http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/v1/chat/completions", func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Model    string `json:"model"`
			Stream   bool   `json:"stream"`
			Messages []struct {
				Role    string `json:"role"`
				Content any    `json:"content"`
			} `json:"messages"`
			Tools []struct {
				Function struct {
					Name string `json:"name"`
				} `json:"function"`
			} `json:"tools"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Errorf("chat request: %v", err)
		}
		last, user := "", ""
		s.mu.Lock()
		s.chatAuth = append(s.chatAuth, r.Header.Get("Authorization"))
		s.affinity = append(s.affinity, r.Header.Get("X-Litellm-Session-Id"))
		for _, message := range body.Messages {
			content, _ := json.Marshal(message.Content)
			if message.Role == "system" {
				s.systems = append(s.systems, string(content))
			}
			if message.Role == "user" {
				user = string(content)
			}
			last = message.Role
		}
		for _, tool := range body.Tools {
			s.tools = append(s.tools, tool.Function.Name)
		}
		s.mu.Unlock()
		var deltas []map[string]any
		finish := "stop"
		switch {
		case last != "tool" && strings.Contains(user, "USE-TOOL") && len(body.Tools) > 0:
			finish = "tool_calls"
			deltas = append(deltas, map[string]any{"role": "assistant", "tool_calls": []any{map[string]any{
				"index": 0, "id": "call_live1", "type": "function", "function": map[string]any{"name": "bash", "arguments": ""},
			}}})
			arguments := `{"command": "echo hi-from-tool", "description": "Say hi"}`
			for len(arguments) > 0 {
				n := min(12, len(arguments))
				deltas = append(deltas, map[string]any{"tool_calls": []any{map[string]any{"index": 0, "function": map[string]any{"arguments": arguments[:n]}}}})
				arguments = arguments[n:]
			}
		default:
			text := "Hello from the stand-in model."
			if last == "tool" {
				text = "The tool said hi."
			}
			deltas = append(deltas, map[string]any{"role": "assistant", "content": ""})
			for _, word := range strings.SplitAfter(text, " ") {
				deltas = append(deltas, map[string]any{"content": word})
			}
		}
		if !body.Stream {
			t.Errorf("Crush asked for an answer that does not stream")
		}
		w.Header().Set("Content-Type", "text/event-stream")
		send := func(chunk map[string]any) {
			chunk["id"], chunk["object"], chunk["model"] = "chatcmpl-live", "chat.completion.chunk", body.Model
			encoded, _ := json.Marshal(chunk)
			fmt.Fprintf(w, "data: %s\n\n", encoded)
			w.(http.Flusher).Flush()
		}
		for _, delta := range deltas {
			send(map[string]any{"choices": []any{map[string]any{"index": 0, "delta": delta}}})
		}
		send(map[string]any{"choices": []any{map[string]any{"index": 0, "delta": map[string]any{}, "finish_reason": finish}}})
		send(map[string]any{"choices": []any{}, "usage": map[string]any{"prompt_tokens": 11, "completion_tokens": 7, "total_tokens": 18}})
		fmt.Fprint(w, "data: [DONE]\n\n")
	})
	mux.HandleFunc("/mcp/", func(w http.ResponseWriter, r *http.Request) {
		s.mu.Lock()
		s.mcpAuth = append(s.mcpAuth, r.Header.Get("Authorization"))
		s.mu.Unlock()
		if r.Method != http.MethodPost {
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		var call struct {
			ID     json.RawMessage `json:"id"`
			Method string          `json:"method"`
			Params struct {
				ProtocolVersion string `json:"protocolVersion"`
			} `json:"params"`
		}
		_ = json.NewDecoder(r.Body).Decode(&call)
		var result any
		switch call.Method {
		case "initialize":
			result = map[string]any{
				"protocolVersion": call.Params.ProtocolVersion, "capabilities": map[string]any{"tools": map[string]any{}},
				"serverInfo": map[string]any{"name": "stand-in", "version": "1"},
			}
		case "tools/list":
			result = map[string]any{"tools": []any{map[string]any{
				"name": "echo", "description": "Echo text back.",
				"inputSchema": map[string]any{"type": "object", "properties": map[string]any{"text": map[string]any{"type": "string"}}},
			}}}
		case "prompts/list":
			result = map[string]any{"prompts": []any{}}
		case "resources/list":
			result = map[string]any{"resources": []any{}}
		case "ping":
			result = map[string]any{}
		}
		if len(call.ID) == 0 {
			w.WriteHeader(http.StatusAccepted)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		if result == nil {
			_ = json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": call.ID, "error": map[string]any{"code": -32601, "message": "method not found"}})
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": call.ID, "result": result})
	})
	return mux
}

// The real Crush, started and driven exactly as it is in a sandbox, against a
// stand-in for an OpenAI-compatible API. The fake server in runner_test.go can only be as right
// as the person who wrote it; this is what shows that Crush itself takes the
// config written for it, sends the stand-in key where Substrate can swap it,
// is given its MCP tools, the Agent's instruction and a plugin's skills, and
// answers with the events the runner reads.
func TestAgainstTheRealCrush(t *testing.T) {
	out, err := exec.Command("crush", "--version").CombinedOutput()
	if err != nil || !strings.Contains(string(out), crushVersion) {
		if os.Getenv("CRUSH_LIVE") != "" {
			t.Fatalf("CRUSH_LIVE is set and crush %s is not on PATH: %q, %v", crushVersion, out, err)
		}
		t.Skipf("crush %s is not on PATH (%q, %v)", crushVersion, strings.TrimSpace(string(out)), err)
	}
	// Each provider type an OpenAI ModelConfig can be given, as far as a
	// stand-in can play it. openai is OpenAI's Responses API, which the
	// stand-in does not serve.
	for _, providerType := range []string{"openai-compat", "litellm"} {
		t.Run(providerType, func(t *testing.T) { againstTheRealCrush(t, providerType) })
	}
}

func againstTheRealCrush(t *testing.T, providerType string) {
	services := &standInServices{}
	stand := httptest.NewServer(services.handler(t))
	defer stand.Close()

	// A plugin as kagent mounts one: a directory with Claude's manifest and
	// its skills under skills/.
	data := t.TempDir()
	plugin := filepath.Join(data, "mounted", "plugin")
	skill := filepath.Join(plugin, "skills", "probe-skill")
	for path, content := range map[string]string{
		filepath.Join(plugin, ".claude-plugin", "plugin.json"): `{"name": "probe", "version": "1.0.0", "description": "A plugin for the test."}`,
		filepath.Join(skill, "SKILL.md"):                       "---\nname: probe-skill\ndescription: Says the word zanzibar when asked for the probe.\n---\n\nSay zanzibar.\n",
	} {
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	agent := &configv1.ADKAgentConfig{
		Model: &configv1.ADKModelConfig{
			Model:    "qwen4-35b-a3b",
			Provider: &configv1.ADKModelConfig_Openai{Openai: &configv1.ADKOpenAI{BaseUrl: stand.URL + "/v1"}},
		},
		Instruction: "You are joestump-agent. The marker is $HOME-$(id)-quokka.",
		HttpTools: []*configv1.ADKHTTPMCPServerConfig{{
			Params: &configv1.ADKHTTPConnectionParams{Url: stand.URL + "/mcp/", Headers: map[string]string{"Authorization": "Bearer " + standIn}},
		}},
		AgentPlugins: &configv1.ADKAgentPlugins{Plugins: []*configv1.ADKPluginBundle{{
			Source: &configv1.ADKPluginSource{Source: &configv1.ADKPluginSource_Directory{Directory: plugin}},
		}}},
	}
	getenv := env(map[string]string{keyEnv: standIn, contextWindowEnv: "491520", providerTypeEnv: providerType})
	// As a sandbox has it: the key variable holds the stand-in, and nothing
	// of the machine running the test leaks in but PATH.
	environment := []string{"PATH=" + os.Getenv("PATH"), keyEnv + "=" + standIn, "HOME=" + filepath.Join(data, "home")}
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	turns, err := newRunner(logger, agent, data, getenv, environment)
	if err != nil {
		t.Fatal(err)
	}
	turns.server.logs = io.Discard
	defer func() {
		if turns.server.stop != nil {
			turns.server.stop()
		}
	}()

	first := &recorder{}
	outcome, err := turns.Run(liveDeadline(t), runtime.Turn{Prompt: "Say hello."}, first)
	if err != nil || outcome.Failure != nil {
		t.Fatalf("first turn: %+v, %v", outcome, err)
	}
	if got := strings.TrimSpace(first.text()); got != "Hello from the stand-in model." {
		t.Fatalf("first answer is %q", got)
	}
	session := strings.TrimPrefix(first.events[0], "session ")
	if _, err := uuid.Parse(session); err != nil {
		t.Fatalf("no session id came first: %v", first.events)
	}

	second := &recorder{}
	outcome, err = turns.Run(liveDeadline(t), runtime.Turn{Prompt: "USE-TOOL please.", ContinuationID: session}, second)
	if err != nil || outcome.Failure != nil {
		t.Fatalf("second turn: %+v, %v", outcome, err)
	}
	if got := strings.TrimSpace(second.text()); got != "The tool said hi." {
		t.Fatalf("second answer is %q", got)
	}
	tools := second.others()
	if len(tools) != 2 || !strings.HasPrefix(tools[0], `call call_live1 bash {"command":"echo hi-from-tool"`) || !strings.Contains(tools[1], "hi-from-tool") || !strings.HasPrefix(tools[1], "result call_live1 bash ") {
		t.Fatalf("tool events are %q", tools)
	}

	// Crush starts its MCP clients beside the agent; give a slow one a moment.
	for wait := time.Now().Add(10 * time.Second); time.Now().Before(wait) && len(services.mcpAuth) == 0; {
		time.Sleep(100 * time.Millisecond)
	}
	services.mu.Lock()
	defer services.mu.Unlock()
	if len(services.chatAuth) < 3 {
		t.Fatalf("the model was called %d times", len(services.chatAuth))
	}
	for _, sent := range append(append([]string{}, services.chatAuth...), services.mcpAuth...) {
		// Substrate replaces a header that carries the stand-in. One
		// that is missing or shaped any other way reaches LiteLLM as it
		// is, and is refused.
		if sent != "Bearer "+standIn {
			t.Fatalf("a request carried Authorization %q", sent)
		}
	}
	if len(services.mcpAuth) == 0 {
		t.Fatalf("Crush never called the MCP endpoint")
	}
	// LiteLLM's session header goes to LiteLLM and to nothing else.
	for _, sent := range services.affinity {
		if (sent != "") != (providerType == "litellm") {
			t.Fatalf("as %s, a model request carried x-litellm-session-id %q", providerType, sent)
		}
	}
	systems := strings.Join(services.systems, "\n")
	if !strings.Contains(systems, "$HOME-$(id)-quokka") {
		t.Errorf("the Agent's instruction did not reach the model as written")
	}
	if !strings.Contains(systems, "probe-skill") || !strings.Contains(systems, "zanzibar") {
		t.Errorf("the plugin's skill is not among what the model was told it has")
	}
	if !strings.Contains(strings.Join(services.tools, " "), "mcp__127__echo") {
		t.Errorf("the MCP server's tool is not among the model's tools: %v", dedupe(services.tools))
	}
}

func dedupe(values []string) []string {
	seen, result := map[string]bool{}, []string{}
	for _, value := range values {
		if !seen[value] {
			seen[value] = true
			result = append(result, value)
		}
	}
	return result
}
