// kagent-crush-harness: Crush Behind kagent
//
// kagent runs an agent's own image as a "bring your own" runtime when it
// serves A2A over gRPC on port 80 and takes its settings from kagent's
// bootstrap bundle. Crush does neither. This program is the piece in between:
// it reads the bundle, writes Crush's config from it, fetches the Agent's
// plugins for their skills, and then answers kagent's turns by driving
// `crush server` (runner.go).
//
// Everything on kagent's side is kagent's own code, used as a library at the
// commit of the release named in go.mod: the bundle, the A2A service, the
// plugin fetch and the record of which Crush session a conversation is. What
// is written here is the Crush half.
//
// @joestump 12/15/2026 - Added, for kagent 1.0.2 and Crush 1.0.0.
package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	a2atype "github.com/a2aproject/a2a-go/v2/a2a"
	"github.com/google/uuid"
	"github.com/kagent-dev/kagent/go/adk/pkg/app"
	"github.com/kagent-dev/kagent/go/adk/pkg/bootstrap"
	"github.com/kagent-dev/kagent/go/adk/pkg/config"
	configv1 "github.com/kagent-dev/kagent/go/api/gen/kagent/config/v1"
	"github.com/kagent-dev/kagent/go/core/pkg/agentplugins"
	runtimea2a "github.com/kagent-dev/kagent/go/harness/runtime/a2a"
	"github.com/kagent-dev/kagent/go/harness/runtime/continuation"
	"github.com/kagent-dev/kagent/go/pkg/logging"
	"github.com/kagent-dev/kagent/go/pkg/tracing"
)

const (
	// The directory kagent keeps across the life of a conversation.
	dataDir = "/data"
	// kagent's gateway reaches a runtime on this port and no other.
	privatePort = "80"
)

func main() {
	check := flag.Bool("check", false, "print the Crush this would run, then exit")
	flag.Parse()
	if *check {
		out, err := exec.Command("crush", "--version").CombinedOutput()
		fmt.Print(string(out))
		if err != nil {
			fmt.Fprintln(os.Stderr, "crush --version:", err)
			os.Exit(1)
		}
		return
	}
	logger, err := logging.New(os.Stderr, "info")
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	ctx := logging.IntoContext(context.Background(), logger)
	if err := run(ctx, logger, os.Getenv, os.Environ()); err != nil {
		logger.ErrorContext(ctx, "crush harness stopped", "error", err)
		os.Exit(1)
	}
}

func run(ctx context.Context, logger *slog.Logger, getenv func(string) string, environment []string) error {
	bundle, err := bootstrap.FromEnvironment(ctx, getenv)
	if err != nil {
		return err
	}
	application, err := build(logger, bundle.AgentCardJson, bundle.ConfigJson, dataDir, getenv, environment)
	if err != nil {
		return err
	}
	return application.Run()
}

// build is everything between kagent's bundle and a service ready to listen:
// the card kagent wrote for the Agent, and the Agent as kagent compiled it.
func build(logger *slog.Logger, cardJSON, configJSON []byte, data string, getenv func(string) string, environment []string) (*app.KAgentApp, error) {
	var card a2atype.AgentCard
	if err := json.Unmarshal(cardJSON, &card); err != nil {
		return nil, fmt.Errorf("decode agent card: %w", err)
	}
	if strings.TrimSpace(card.Name) == "" {
		return nil, fmt.Errorf("agent card name is required")
	}
	var compiled configv1.ADKConfig
	if err := config.Unmarshal(configJSON, &compiled); err != nil {
		return nil, fmt.Errorf("decode the compiled agent: %w", err)
	}
	runtimeConfig := config.ProcessConfig(&compiled)
	if level := runtimeConfig.GetLogLevel(); level != "" {
		leveled, err := logging.New(os.Stderr, level)
		if err != nil {
			return nil, err
		}
		logger = leveled
	}
	executor, err := newExecutor(logger, compiled.GetAgent(), data, getenv, environment)
	if err != nil {
		return nil, err
	}
	application, err := app.New(app.AppConfig{
		AgentCard: card, Port: privatePort, AppName: card.Name,
		ControlPlaneURL: runtimeConfig.GetControlPlaneUrl(), MaxContentLength: runtimeConfig.MaxContentLength, Logger: logger,
	}, executor)
	if err != nil {
		return nil, fmt.Errorf("construct private A2A app: %w", err)
	}
	return application, nil
}

// newExecutor checks what can be checked without the network, so a bad model
// or a missing key stops the revision from becoming ready.
//
// It fetches nothing. kagent starts a runtime once to take the snapshot every
// conversation begins from, and during that start the sandbox reaches kagent's
// control plane and nothing else: a plugin fetched here fails to resolve its
// host and the revision never builds. Plugins are fetched by the first turn,
// when the Agent's own egress is in force (runner.prepare).
func newExecutor(logger *slog.Logger, agent *configv1.ADKAgentConfig, data string, getenv func(string) string, environment []string) (*runtimea2a.Executor, error) {
	turns, err := newRunner(logger, agent, data, getenv, environment)
	if err != nil {
		return nil, err
	}
	store, err := continuation.New(filepath.Join(data, "adapter"), "crush", func(id string) error {
		// Crush's session ids are UUIDs, and one becomes part of a URL.
		_, err := uuid.Parse(id)
		return err
	})
	if err != nil {
		return nil, err
	}
	return runtimea2a.New(turns, store, tracing.RuntimeTelemetry{})
}

func newRunner(logger *slog.Logger, agent *configv1.ADKAgentConfig, data string, getenv func(string) string, environment []string) (*runner, error) {
	crushDir := filepath.Join(data, "crush")
	parsed, err := settingsFrom(agent, getenv)
	if err != nil {
		return nil, err
	}
	// Outside /data: a socket is not something to snapshot, and a path
	// under a long data directory can pass the 104 bytes a socket allows.
	socketDir, err := os.MkdirTemp("", "crush-")
	if err != nil {
		return nil, fmt.Errorf("create a directory for Crush's socket: %w", err)
	}
	server := newCrushServer([]string{"crush"}, filepath.Join(socketDir, "crush.sock"), crushEnvironment(environment, getenv, data, crushDir), os.Stderr, logger)
	turns := &runner{
		server: server, settings: parsed, logger: logger,
		workspace: filepath.Join(data, "workspace"), projectDir: filepath.Join(crushDir, "project"), configDir: filepath.Join(crushDir, "config"),
		fetchSkills: func(ctx context.Context) ([]string, error) { return fetchSkills(ctx, agent, crushDir) },
	}
	// The same file the first turn writes, less the skills: it proves the
	// directory can be written before anybody is waiting on an answer.
	if err := parsed.write(turns.configDir); err != nil {
		return nil, err
	}
	return turns, nil
}

// crushEnvironment is the sandbox's environment plus where Crush keeps its
// own files. The commands Crush's agent runs inherit it, which is how git,
// tea and gh get their settings.
func crushEnvironment(environment []string, getenv func(string) string, data, crushDir string) []string {
	result := append([]string{}, environment...)
	if getenv("HOME") == "" {
		result = append(result, "HOME="+data)
	}
	return append(result,
		"CRUSH_GLOBAL_CONFIG="+filepath.Join(crushDir, "config"),
		"CRUSH_GLOBAL_DATA="+filepath.Join(crushDir, "state"),
		"CRUSH_CACHE_DIR="+filepath.Join(crushDir, "cache"),
	)
}

// fetchSkills fetches the Agent's plugins and skills with kagent's own code
// and returns the directories Crush should read skills from. A source kagent
// mounts into the sandbox is read where it is; a git source is cloned with
// the sandbox's own git, so it is reached, and signed in, as the agent is.
// What is already fetched is not fetched again.
//
// Crush has no notion of a plugin. A Claude-format plugin is a directory with
// its skills under skills/, and that directory is what Crush is pointed at.
// Whatever else a plugin carries (commands, hooks, agents) Crush does not see.
func fetchSkills(ctx context.Context, agent *configv1.ADKAgentConfig, crushDir string) ([]string, error) {
	if agent.GetAgentPlugins() == nil {
		return nil, nil
	}
	fetched, err := agentplugins.Materialize(ctx, config.PluginResources(agent.GetAgentPlugins()), agentplugins.Paths{
		Packages: filepath.Join(crushDir, "packages"),
		Skills:   filepath.Join(crushDir, "skills"),
	})
	if err != nil {
		return nil, fmt.Errorf("fetch the Agent's plugins: %w", err)
	}
	paths := []string{fetched.SkillsDirectory}
	for _, root := range fetched.ClaudeFormatPluginRoots() {
		skills := filepath.Join(root, "skills")
		if info, err := os.Stat(skills); err == nil && info.IsDir() {
			paths = append(paths, skills)
		}
	}
	return paths, nil
}
