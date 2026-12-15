// What Crush Is Told
//
// kagent compiles an Agent into one document: its model, its instruction, its
// MCP servers and its plugins. This turns that document into Crush's own
// config file, so the Agent stays the place where all of it is written.
//
// No credential passes through here. The key Crush sends is whatever
// OPENAI_API_KEY holds, and in a sandbox that is the stand-in kagent puts
// there. Substrate swaps in the real value after the request has left.
//
// @joestump 12/15/2026 - Added.
package main

import (
	"encoding/json"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"

	configv1 "github.com/kagent-dev/kagent/go/api/gen/kagent/config/v1"
)

const (
	// The one provider Crush gets, and the name its model goes by.
	providerName = "litellm"
	// kagent puts a model's key here for an OpenAI-compatible ModelConfig.
	keyEnv = "OPENAI_API_KEY"
	// The model's context window, in tokens. kagent's ModelConfig has no
	// field for it, and Crush never compacts a model whose window it does
	// not know.
	contextWindowEnv = "CRUSH_CONTEXT_WINDOW"
)

type mcpServer struct {
	Name    string
	Type    string // http or sse, as Crush names them
	URL     string
	Headers map[string]string
	Tools   []string
}

type settings struct {
	Model         string
	BaseURL       string
	Instruction   string
	ContextWindow int64
	MCP           []mcpServer
	SkillsPaths   []string
}

var notNameSafe = regexp.MustCompile(`[^a-z0-9]+`)

// settingsFrom reads the compiled Agent. It fails on anything Crush could not
// run with, so a mistake stops the revision and not the first conversation.
func settingsFrom(agent *configv1.ADKAgentConfig, getenv func(string) string) (settings, error) {
	model := agent.GetModel()
	if model.GetModel() == "" {
		return settings{}, fmt.Errorf("the Agent names no model")
	}
	if model.GetOpenai() == nil || model.GetOpenai().GetBaseUrl() == "" {
		return settings{}, fmt.Errorf("the Crush harness needs a ModelConfig with provider OpenAI and openAI.baseUrl set")
	}
	if getenv(keyEnv) == "" {
		// Crush leaves the Authorization header out when it has no key,
		// and Substrate fills a header that is there but never adds one.
		return settings{}, fmt.Errorf("%s is empty: the ModelConfig needs an apiKeySecret", keyEnv)
	}
	result := settings{Model: model.GetModel(), BaseURL: model.GetOpenai().GetBaseUrl(), Instruction: agent.GetInstruction()}
	if raw := getenv(contextWindowEnv); raw != "" {
		window, err := strconv.ParseInt(raw, 10, 64)
		if err != nil || window <= 0 {
			return settings{}, fmt.Errorf("%s must be a positive number of tokens, got %q", contextWindowEnv, raw)
		}
		result.ContextWindow = window
	}
	taken := map[string]bool{}
	add := func(kind, rawURL string, headers map[string]string, tools []string) error {
		parsed, err := url.Parse(rawURL)
		if err != nil || parsed.Hostname() == "" {
			return fmt.Errorf("MCP server URL %q is not an absolute URL", rawURL)
		}
		// Crush names a tool mcp__<server>__<tool>. The compiled document
		// carries no name, so the first label of the host stands in.
		base := strings.Trim(notNameSafe.ReplaceAllString(strings.ToLower(strings.SplitN(parsed.Hostname(), ".", 2)[0]), "-"), "-")
		if base == "" {
			base = "mcp"
		}
		name := base
		for n := 2; taken[name]; n++ {
			name = fmt.Sprintf("%s-%d", base, n)
		}
		taken[name] = true
		result.MCP = append(result.MCP, mcpServer{Name: name, Type: kind, URL: rawURL, Headers: headers, Tools: tools})
		return nil
	}
	for _, server := range agent.GetHttpTools() {
		if err := add("http", server.GetParams().GetUrl(), server.GetParams().GetHeaders(), server.GetTools()); err != nil {
			return settings{}, err
		}
	}
	for _, server := range agent.GetSseTools() {
		if err := add("sse", server.GetParams().GetUrl(), server.GetParams().GetHeaders(), server.GetTools()); err != nil {
			return settings{}, err
		}
	}
	return result, nil
}

// crushConfig is the whole of Crush's config file.
func (s settings) crushConfig() map[string]any {
	model := map[string]any{"id": s.Model, "name": s.Model}
	if s.ContextWindow > 0 {
		model["context_window"] = s.ContextWindow
	}
	provider := map[string]any{
		"type":     "litellm",
		"name":     "LiteLLM",
		"base_url": s.BaseURL,
		// Crush reads the variable when it starts. The value never
		// lands in this file.
		"api_key": "$" + keyEnv,
		// The key allows the models it allows; asking for the list
		// would only add what it cannot call.
		"discover_models":         false,
		"session_affinity_header": "x-litellm-session-id",
		"models":                  []any{model},
	}
	selected := map[string]any{"model": s.Model, "provider": providerName}
	config := map[string]any{
		"$schema":   "https://charm.land/crush.json",
		"providers": map[string]any{providerName: provider},
		// Crush sends titles and summaries to a second, smaller model. A
		// key for one model has one model, so both names point at it.
		"models": map[string]any{"large": selected, "small": selected},
		"options": map[string]any{
			"disable_default_providers":    true,
			"disable_provider_auto_update": true,
			"disable_metrics":              true,
			// Crush gives up on a model that sends nothing for 60s. A
			// local model's first answer to a long prompt takes longer.
			"request_timeout": 300,
			"skills_paths":    append([]string{}, s.SkillsPaths...),
			// Joe's rule: no tool signs his commits or pull requests.
			"attribution": map[string]any{"trailer_style": "none", "generated_with": false},
		},
	}
	if len(s.MCP) > 0 {
		servers := map[string]any{}
		for _, server := range s.MCP {
			entry := map[string]any{"type": server.Type, "url": server.URL, "timeout": 120}
			if len(server.Headers) > 0 {
				entry["headers"] = server.Headers
			}
			if len(server.Tools) > 0 {
				entry["enabled_tools"] = server.Tools
			}
			servers[server.Name] = entry
		}
		config["mcp"] = servers
	}
	return config
}

// write puts the config file and the instruction where Crush is told to look.
// The instruction goes in a file of its own: Crush expands `$NAME` and
// `$(command)` in its config, and a prompt is free to contain either.
func (s settings) write(configDir string) error {
	if err := os.MkdirAll(configDir, 0o700); err != nil {
		return fmt.Errorf("create Crush's config directory: %w", err)
	}
	config := s.crushConfig()
	if strings.TrimSpace(s.Instruction) != "" {
		instruction := filepath.Join(configDir, "AGENT.md")
		if err := writePrivate(instruction, []byte(s.Instruction+"\n")); err != nil {
			return err
		}
		config["options"].(map[string]any)["global_context_paths"] = []string{instruction}
	}
	encoded, err := json.MarshalIndent(config, "", "  ")
	if err != nil {
		return fmt.Errorf("encode Crush's config: %w", err)
	}
	return writePrivate(filepath.Join(configDir, "crush.json"), append(encoded, '\n'))
}

// writePrivate replaces a file in one step, readable by its owner only.
func writePrivate(path string, content []byte) error {
	temporary := path + ".tmp"
	if err := os.WriteFile(temporary, content, 0o600); err != nil {
		return fmt.Errorf("write %s: %w", path, err)
	}
	if err := os.Rename(temporary, path); err != nil {
		return fmt.Errorf("write %s: %w", path, err)
	}
	return nil
}

// mcpTool splits Crush's name for an MCP tool into its server and the tool.
func (s settings) mcpTool(name string) (server, tool string) {
	// Crush 1.0.0 names one mcp__<server>__<tool>.
	rest, ok := strings.CutPrefix(name, "mcp__")
	if !ok {
		return "", ""
	}
	for _, candidate := range s.MCP {
		if tool, ok := strings.CutPrefix(rest, candidate.Name+"__"); ok && tool != "" {
			return candidate.Name, tool
		}
	}
	return "", ""
}
