package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	configv1 "github.com/kagent-dev/kagent/go/api/gen/kagent/config/v1"
)

const standIn = "kagent-credential-injected"

func compiledAgent() *configv1.ADKAgentConfig {
	return &configv1.ADKAgentConfig{
		Model: &configv1.ADKModelConfig{
			Model:    "qwen4-35b-a3b",
			Provider: &configv1.ADKModelConfig_Openai{Openai: &configv1.ADKOpenAI{BaseUrl: "https://litellm.example.com/v1"}},
		},
		Instruction: "You are joestump-agent. Never print $HOME or $(id).",
		HttpTools: []*configv1.ADKHTTPMCPServerConfig{{
			Params: &configv1.ADKHTTPConnectionParams{
				Url: "https://litellm.example.com/mcp/", Headers: map[string]string{"Authorization": "Bearer " + standIn},
			},
		}},
	}
}

func env(values map[string]string) func(string) string {
	return func(name string) string { return values[name] }
}

// The key never lands in the file Crush reads. Crush is told the variable's
// name, and in a sandbox that variable holds the stand-in.
func TestConfigNamesTheKeyVariableAndNeverItsValue(t *testing.T) {
	parsed, err := settingsFrom(compiledAgent(), env(map[string]string{keyEnv: "sk-a-real-key-would-be-here", contextWindowEnv: "491520"}))
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	if err := parsed.write(dir); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(filepath.Join(dir, "crush.json"))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), "sk-a-real-key-would-be-here") {
		t.Fatalf("the key's value is in crush.json")
	}
	var written struct {
		Providers map[string]struct {
			Type           string `json:"type"`
			BaseURL        string `json:"base_url"`
			APIKey         string `json:"api_key"`
			DiscoverModels bool   `json:"discover_models"`
			Models         []struct {
				ID            string `json:"id"`
				ContextWindow int64  `json:"context_window"`
			} `json:"models"`
		} `json:"providers"`
		Models map[string]struct{ Model, Provider string } `json:"models"`
		MCP    map[string]struct {
			Type, URL string
			Headers   map[string]string
		} `json:"mcp"`
		Options struct {
			DisableDefaultProviders bool     `json:"disable_default_providers"`
			GlobalContextPaths      []string `json:"global_context_paths"`
		} `json:"options"`
	}
	if err := json.Unmarshal(raw, &written); err != nil {
		t.Fatal(err)
	}
	provider := written.Providers[providerName]
	// Checked on its own and never printed: if this ever reads the
	// environment, a failure here would put a real key in a CI log.
	if provider.APIKey != "$"+keyEnv {
		t.Fatalf("api_key is not the variable's name (%d characters, not shown)", len(provider.APIKey))
	}
	if provider.BaseURL != "https://litellm.example.com/v1" || provider.Type != "litellm" || provider.DiscoverModels {
		t.Fatalf("provider is %s %s discover_models=%v", provider.Type, provider.BaseURL, provider.DiscoverModels)
	}
	if len(provider.Models) != 1 || provider.Models[0].ID != "qwen4-35b-a3b" || provider.Models[0].ContextWindow != 491520 {
		t.Fatalf("models are %+v", provider.Models)
	}
	// A key for one model: the small model Crush uses for titles has to be
	// the same one, or every title is a 401.
	for _, size := range []string{"large", "small"} {
		if got := written.Models[size]; got.Model != "qwen4-35b-a3b" || got.Provider != providerName {
			t.Fatalf("%s model is %+v", size, got)
		}
	}
	if !written.Options.DisableDefaultProviders {
		t.Fatalf("Crush's own provider list is on; it would offer models the key cannot call")
	}
	server := written.MCP["litellm"]
	if server.Type != "http" || server.URL != "https://litellm.example.com/mcp/" || server.Headers["Authorization"] != "Bearer "+standIn {
		t.Fatalf("MCP server is %+v", written.MCP)
	}
	// Crush expands $NAME and $(command) in its config. The instruction is
	// prose and may hold either, so it goes in a file Crush only reads.
	if strings.Contains(string(raw), "$(id)") {
		t.Fatalf("the instruction is in crush.json, where Crush would run what it holds")
	}
	if len(written.Options.GlobalContextPaths) != 1 {
		t.Fatalf("context paths are %v", written.Options.GlobalContextPaths)
	}
	instruction, err := os.ReadFile(written.Options.GlobalContextPaths[0])
	if err != nil || !strings.Contains(string(instruction), "Never print $HOME or $(id).") {
		t.Fatalf("instruction file: %q, %v", instruction, err)
	}
}

// Each of these would start a revision that looks ready and fails its first
// conversation: Crush with no key sends no Authorization header at all, and
// Substrate fills a header that is there but never adds one.
func TestSettingsRefuseWhatCrushCouldNotRunWith(t *testing.T) {
	withKey := env(map[string]string{keyEnv: standIn})
	cases := map[string]struct {
		change func(*configv1.ADKAgentConfig)
		getenv func(string) string
		want   string
	}{
		"no key":        {func(*configv1.ADKAgentConfig) {}, env(nil), "apiKeySecret"},
		"no model name": {func(a *configv1.ADKAgentConfig) { a.Model.Model = "" }, withKey, "names no model"},
		"anthropic model": {func(a *configv1.ADKAgentConfig) {
			a.Model.Provider = &configv1.ADKModelConfig_Anthropic{Anthropic: &configv1.ADKAnthropic{}}
		}, withKey, "provider OpenAI"},
		"no base url":      {func(a *configv1.ADKAgentConfig) { a.Model.GetOpenai().BaseUrl = "" }, withKey, "baseUrl"},
		"bad window":       {func(*configv1.ADKAgentConfig) {}, env(map[string]string{keyEnv: standIn, contextWindowEnv: "big"}), contextWindowEnv},
		"relative mcp url": {func(a *configv1.ADKAgentConfig) { a.HttpTools[0].Params.Url = "/mcp/" }, withKey, "absolute URL"},
	}
	for name, c := range cases {
		agent := compiledAgent()
		c.change(agent)
		if _, err := settingsFrom(agent, c.getenv); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: got %v, want an error naming %q", name, err, c.want)
		}
	}
}

// Two servers on hosts that start alike get different names, and a tool is
// traced back to the right one.
func TestMCPServersGetDistinctNames(t *testing.T) {
	agent := compiledAgent()
	agent.HttpTools = append(agent.HttpTools, &configv1.ADKHTTPMCPServerConfig{
		Params: &configv1.ADKHTTPConnectionParams{Url: "https://litellm.other.example/mcp"}, Tools: []string{"search"},
	})
	agent.SseTools = []*configv1.ADKSSEMCPServerConfig{{Params: &configv1.ADKSSEConnectionParams{Url: "https://Docs_Host.example.com/sse"}}}
	parsed, err := settingsFrom(agent, env(map[string]string{keyEnv: standIn}))
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, server := range parsed.MCP {
		names = append(names, server.Name+":"+server.Type)
	}
	if got := strings.Join(names, " "); got != "litellm:http litellm-2:http docs-host:sse" {
		t.Fatalf("names are %q", got)
	}
	if server, tool := parsed.mcpTool("mcp__litellm-2__search"); server != "litellm-2" || tool != "search" {
		t.Fatalf("mcp__litellm-2__search read as %q %q", server, tool)
	}
	if server, tool := parsed.mcpTool("mcp__litellm__get_docs"); server != "litellm" || tool != "get_docs" {
		t.Fatalf("mcp__litellm__get_docs read as %q %q", server, tool)
	}
	if server, _ := parsed.mcpTool("bash"); server != "" {
		t.Fatalf("bash read as an MCP tool of %q", server)
	}
	servers := parsed.crushConfig()["mcp"].(map[string]any)
	if tools := servers["litellm-2"].(map[string]any)["enabled_tools"]; len(tools.([]string)) != 1 {
		t.Fatalf("the Agent's tool list did not reach Crush: %v", tools)
	}
}
