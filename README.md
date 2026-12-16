# kagent-crush-harness

Run [Crush](https://github.com/charmbracelet/crush) as a [kagent](https://kagent.dev) agent.

kagent 1.0 has native harnesses for Claude Code and Codex. Any other agent runtime comes in as a
"bring your own" `Harness`: an image that serves kagent's private A2A contract, which means A2A over
gRPC on port 80, with its settings read from kagent's bootstrap bundle. Crush does neither, so this
program sits in between. It reads the bundle, writes Crush's config from the compiled `Agent`, and
answers each turn by driving `crush server` over its Unix socket.

The kagent side is kagent's own Go code, used as a library: the bootstrap bundle, the A2A executor,
the plugin fetch and the continuation store. What lives here is the Crush side.

## Status

Early. It is tested against kagent 1.0.2 and Crush 1.0.0, and it runs one agent in production
today, on an OpenAI-compatible model served through LiteLLM. Its current limits:

- **Model.** The `Agent`'s `ModelConfig` must use the OpenAI provider with `openAI.baseUrl` and an
  `apiKeySecret`: any chat completions API at a base URL. Anthropic and the other kagent providers
  aren't supported yet.
- **Nobody approves anything.** Crush's permission prompts are approved and the questions its agent
  would ask a person are dismissed, as `crush run` does. The sandbox and its egress rules are what
  contain the agent.
- **Skills, not plugins.** The `skills/` folder of each plugin on the `Agent` is passed to Crush.
  Commands, hooks and agents in a plugin are ignored.
- **Crush starts on the first message**, not with the sandbox. While kagent builds the snapshot that
  every conversation starts from, the sandbox can reach only kagent itself, so nothing is fetched
  or started then. The first reply in a conversation takes a few seconds longer.

There's no published image yet. The binary needs `crush` on `PATH` and runs as the image's
`command`.

## Configuration

The `Agent` supplies the model, its instruction, its MCP servers and its plugins. The rest is set in
the `Harness`'s `env`:

| Variable | Default | What it does |
|---|---|---|
| `CRUSH_PROVIDER_TYPE` | `openai-compat` | Which Crush provider type talks to the model: `openai-compat` for any chat completions API, `litellm` for a LiteLLM proxy (adds LiteLLM's session-affinity header), `openai` for OpenAI's Responses API. |
| `CRUSH_CONTEXT_WINDOW` | unset | The model's context window in tokens. kagent's `ModelConfig` has no field for it, and without it Crush can't tell when to summarize a conversation. |
| `CRUSH_CONFIG_OVERLAY` | unset | A JSON object merged over the `crush.json` the harness writes. Objects merge key by key, and any other value replaces what was there. Crush expands `$VAR` and `$(command)` in its config, so treat this as code. |

For example, to stop Crush adding attribution to commits:

```yaml
env:
  - name: CRUSH_CONFIG_OVERLAY
    value: '{"options": {"attribution": {"trailer_style": "none", "generated_with": false}}}'
```

kagent itself sets about a dozen variables in the sandbox, and Substrate allows 32 in all.

## How a turn works

1. kagent starts the image. The harness reads the bundle, checks the model settings, and writes
   `crush.json` plus the `Agent`'s instruction under `/data/crush`. It reaches no network.
2. The first turn fetches the `Agent`'s plugins and starts `crush server` on a socket outside
   `/data`, so the socket never lands in a snapshot.
3. Each turn sends the new user text to the Crush session for that conversation, and turns Crush's
   events into kagent's text, tool call and tool result events.
4. The Crush session ID is stored as kagent's continuation, so the next turn, or the next sandbox
   that picks up the conversation, carries on in the same session.

No credential passes through the harness. Crush's config names `OPENAI_API_KEY`, which in a kagent
sandbox holds a placeholder. Substrate, the sandbox layer under kagent, swaps in the real key after
the request leaves.

## Developing

```sh
make check   # gofmt, go vet, and the tests
make build   # static Linux binary in ./bin
make crush   # the pinned Crush release in ./bin (Linux only)
```

The suite includes a test against a real Crush. It runs when the pinned Crush version is on `PATH`
and is skipped otherwise; with `CRUSH_LIVE=1` set, a missing or different Crush fails it. CI runs it
that way.

## Versions

The harness is pinned to one kagent commit (`go.mod`) and one Crush release (`Makefile`, and
`crushVersion` in `live_test.go`). kagent's harness packages aren't a stable public API yet, so for
each new kagent release, move `go.mod` to that release's commit and run the tests again.

## Contributing

This repository is mirrored to GitHub as
[stump-wtf/kagent-crush-harness](https://github.com/stump-wtf/kagent-crush-harness). The mirror is
read-only, so pull requests opened there can't be merged. Issues there are welcome.

## License

MIT. See [LICENSE](LICENSE). Crush is licensed separately by Charm under FSL-1.1-MIT, and kagent
under Apache-2.0.
