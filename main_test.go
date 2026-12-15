package main

import (
	"encoding/json"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"

	a2atype "github.com/a2aproject/a2a-go/v2/a2a"
	"github.com/kagent-dev/kagent/go/adk/pkg/config"
	"github.com/kagent-dev/kagent/go/api/bootstrap"
	configv1 "github.com/kagent-dev/kagent/go/api/gen/kagent/config/v1"
)

// kagentsBundle is what kagent 1.0.2 hands a "bring your own" runtime for an
// Agent with an OpenAI-style model and one MCP server: its compiler's own
// card (translator/byo/compiler.go, agentTemplateCard) and its own encoding
// of the compiled Agent, wrapped and digested as its bootstrap service does.
func kagentsBundle(t *testing.T) (card, compiled []byte) {
	t.Helper()
	card, err := json.Marshal(&a2atype.AgentCard{
		Name: "joestump_agent_crush", Description: "Joe's coding agent, on Crush.", Version: "v1",
		SupportedInterfaces: []*a2atype.AgentInterface{{URL: "http://127.0.0.1:80", ProtocolBinding: a2atype.TransportProtocolGRPC, ProtocolVersion: a2atype.Version}},
		Capabilities:        a2atype.AgentCapabilities{Streaming: true}, Skills: []a2atype.AgentSkill{},
		DefaultInputModes: []string{"text"}, DefaultOutputModes: []string{"text"},
	})
	if err != nil {
		t.Fatal(err)
	}
	compiled, err = config.Marshal(&configv1.ADKConfig{
		Runtime: &configv1.ADKRuntimeConfig{
			ControlPlaneUrl: "http://kagent-controller.kagent.svc.cluster.local:8083", Name: "joestump-agent-crush", Namespace: "kagent",
		},
		Agent: compiledAgent(),
	})
	if err != nil {
		t.Fatal(err)
	}
	bundle, err := bootstrap.NewBundle(strings.Repeat("ab", 32), compiled, card)
	if err != nil {
		t.Fatalf("kagent would not have sent this bundle: %v", err)
	}
	return bundle.AgentCardJson, bundle.ConfigJson
}

// The adapter is built on kagent's own packages at one release, and nothing
// else says the two still fit: a bundle it cannot read is a sandbox that
// stops at start-up, which kagent reports as GoldenActorCrashed and retries
// for as long as it is left.
//
// So this goes from kagent's bundle to the service that would listen, with no
// network: nothing here may dial, fetch or start Crush, because at this point
// in a sandbox there is only kagent's control plane to reach.
func TestKagentsBundleBecomesAServiceWithoutTheNetwork(t *testing.T) {
	card, compiled := kagentsBundle(t)
	data := t.TempDir()
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	// No crush to find, for this process or for one it starts: start-up
	// must not need to run it.
	t.Setenv("PATH", t.TempDir())
	environment := []string{"PATH=" + os.Getenv("PATH"), keyEnv + "=" + standIn}
	application, err := build(logger, card, compiled, data, env(map[string]string{keyEnv: standIn}), environment)
	if err != nil || application == nil {
		t.Fatalf("a bundle as kagent compiles one was refused: %v", err)
	}
	written, err := os.ReadFile(filepath.Join(data, "crush", "config", "crush.json"))
	if err != nil {
		t.Fatalf("start-up wrote no config for Crush: %v", err)
	}
	if !strings.Contains(string(written), `"$`+keyEnv+`"`) {
		t.Fatalf("Crush's config does not name the key variable")
	}
	// The record of which Crush session a conversation is in. kagent's
	// executor refuses to start without somewhere to keep it.
	if _, err := os.Stat(filepath.Join(data, "adapter")); err != nil {
		t.Fatalf("no continuation store was made: %v", err)
	}

	// What stops a revision from ever becoming ready is said at start-up,
	// where kagent shows it, and not to the first person who writes in.
	_, err = build(logger, card, compiled, t.TempDir(), env(nil), nil)
	if err == nil || !strings.Contains(err.Error(), "apiKeySecret") {
		t.Fatalf("a ModelConfig with no key started anyway: %v", err)
	}
	if _, err := build(logger, []byte(`{"name": " "}`), compiled, t.TempDir(), env(map[string]string{keyEnv: standIn}), nil); err == nil {
		t.Fatalf("a card with no name started anyway")
	}
}
