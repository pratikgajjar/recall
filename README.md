# recall

Search your AI chat history from pi, Codex, Claude Code, and Cursor in one terminal command.

![recall searches synthetic pi, Claude Code, and Codex sessions for a flaky checkout test, then prints the matching pi transcript with recall show](https://raw.githubusercontent.com/pratikgajjar/recall/main/assets/demo.gif)

## Install

Choose one of these commands.

```bash
brew install pratikgajjar/tap/recall
curl -fsSL https://raw.githubusercontent.com/pratikgajjar/recall/main/install.sh | sh
go install github.com/pratikgajjar/recall@latest
```

[Release binaries](https://github.com/pratikgajjar/recall/releases) are available for macOS and Linux. recall is a static Go binary and requires no CGO.

## Quick start

Install any plugins you need from [Sources](#sources), then index and search.

```bash
recall index
recall doctor
recall find "flaky checkout test" --limit 3
recall find "flaky checkout test" --limit 1 --context 2
```

`doctor` shows which sources recall found. Each hit includes the source, project, session ID, and matching text. Use `--context` for nearby messages or `recall show <session-id>` for the original transcript.

recall reads source files in place and adds new lines from append-only logs to a local SQLite FTS5 index. The index lives at `~/.recall/index.sqlite` unless you set `RECALL_INDEX`. You can delete and rebuild it.

### Try it on a demo history

This uses Python 3 to generate invented pi, Claude Code, and Codex sessions in a temporary home.

```bash
(
  set -e
  demo=$(mktemp -d /tmp/recall-demo.XXXXXX)
  trap 'rm -rf "$demo"' EXIT
  export HOME="$demo/home" RECALL_SOVA_URL=off
  unset RECALL_INDEX SOVA_URL PI_SESSION_ID
  curl -fsSL -o "$demo/corpus.py" https://raw.githubusercontent.com/pratikgajjar/recall/main/scripts/demo/corpus.py
  python3 "$demo/corpus.py" "$HOME"
  recall plugin install claude
  recall index
  recall find "flaky checkout test" --limit 3
)
```

## Use with an agent

The recall skill tells the agent how to use the same CLI.

| Agent | Setup |
|---|---|
| pi | `pi install npm:@pratikgajjar/pi-recall` ([extension details](packages/pi-recall)) |
| Claude Code | `recall skill install ~/.claude/skills/recall` |
| Other skill systems | `npx skills add pratikgajjar/recall` |
| Any agent with a shell | Ask it to read `recall --help`. |

Ask the agent, for example, *“Use recall to find how we fixed the flaky checkout test.”* The pi extension updates the index after each agent turn. Run `recall skill install` without a directory to refresh installed copies. `recall doctor` reports stale copies.

## Commands

| Command | Use |
|---|---|
| `recall find <query>` | Search across sources. |
| `recall show <session-id>` | Read a transcript from its source. |
| `recall open <session-id>` | Reopen a session in its original tool. |
| `recall index` | Update the index. Use `--full` to rebuild, `--full --prune` to drop missing sessions, `--wait` to wait for another writer, or `--compact` to finish maintenance. |
| `recall doctor` | Check sources, index size, and skill status. |
| `recall stats` | See session counts, messages, tokens, and cost by source, project, and model. Use `--csv PREFIX` for CSV. |
| `recall memory [terms]` | Search memory files. An exact title prints the file. |
| `recall plugin list\|install\|remove\|test` | Manage Lua source plugins. |
| `recall skill install [DIR]` | Install or update the agent skill. |

| Search flag | Use |
|---|---|
| `--repo PATH` | Search one project and its subfolders. Use `.` for the current Git repository. |
| `--in SESSION-ID` | Search one session. Use `.` for the current pi session. |
| `--tag source:NAME` | Search one source, such as `source:pi`. |
| `--after WHEN`, `--since WHEN`, `--before WHEN` | Filter by time using a duration such as `7d`, a date, or epoch milliseconds. |
| `--context N` | Show N messages before and after each hit. |
| `--limit N` | Cap hits. The default is 30. |
| `--json` | Write JSON. |

`find` skips the calling pi session by default. Use `--in .` to search it. If a project or time filter hides all hits, recall can point to the newest hit outside that filter. Use the printed `next:` or `prev:` commands to page through results.

For long transcripts, use `recall show <id> --outline` to see the turns, `--range 305:315` to read a message window, or `--role user,assistant` to skip tool output. A session with more than 200 messages shows an outline by default. Use `--max-chars` and `--tool-chars` to adjust the 20,000-byte transcript cap and 600-byte tool-result cap.

## Sources

| Source | Setup | Files |
|---|---|---|
| pi | Built in | `~/.pi/agent/sessions/`, `~/.pi/agent/subagents/` |
| Codex CLI | Built in | `~/.codex/sessions/`, `~/.codex/archived_sessions/` (including `.jsonl.zst`) |
| Claude Code | `recall plugin install claude` | `~/.claude/projects/<cwd>/*.jsonl` |
| Cursor | `recall plugin install cursor` | `~/Library/Application Support/Cursor/User/globalStorage/state.vscdb` |
| Cursor Agent CLI | `recall plugin install cursor-agent` | `~/.cursor/projects/<slug>/agent-transcripts/<id>/<id>.jsonl` |

Use `recall plugin list` to see bundled plugins, including Obsidian. To index your own text sources, see the [Lua plugin contract](architecture.md#lua-plugins-io-in-go-logic-in-lua) and [plugin examples](plugins/). Go programs can use the [index](https://pkg.go.dev/github.com/pratikgajjar/recall/index) and [mask](https://pkg.go.dev/github.com/pratikgajjar/recall/mask) packages directly.

## Compared with other tools

The comparison uses each project's README as of December 2026.

| | recall | [cass](https://github.com/Dicklesworthstone/coding_agent_session_search) | [ah](https://github.com/nihen/ah) | An agent's own resume search |
|---|---|---|---|---|
| Sources | pi and Codex, plus Claude Code, Cursor, Cursor Agent and Obsidian through bundled plugins | 35 agents | 12 agents | That agent only |
| Search | BM25 over a SQLite FTS5 index that reads only new lines | Lexical, with semantic search after a model download | Regex over the session files on each query, no index | Varies |
| Your own data | Any source, through a sandboxed Lua plugin | Built-in connectors | A custom agent that reuses a built-in parser | No |
| Interface | CLI, agent skill, pi extension that indexes after each turn | TUI, CLI, JSON mode for agents | CLI with JSON output, fzf picker, resume, MCP server | The agent's UI |
| License | MIT | MIT with an OpenAI/Anthropic rider | MIT | n/a |

## Limits

- **Keyword search.** BM25 ranks matching words. The [benchmark notes](autoresearch.md) describe how search and indexing were measured.
- **Index size.** On one Apple silicon laptop, 6,060 sessions took 1.5 GB and a full index took 70 seconds.
- **Credentials.** `find` and `show` mask recognized credentials, including tokens with known prefixes, private keys, and URL passwords. Plain-word passwords can pass through. Source files and the index can still contain sensitive text, so keep both private.
- **Local session store.** For pi sessions, `find`, `show`, and `open` also check `http://127.0.0.1:7717` by default. Set `RECALL_SOVA_URL` (or `SOVA_URL`) to use another address, or `RECALL_SOVA_URL=off` to disable the request. If a configured or previously used store is unavailable, `find` reports that its sessions were skipped.
- **Usage.** Sessions without recorded token counts show estimates (`~`). Cost is shown when recorded. Codex records no cost.
- **Cursor Agent timestamps.** recall uses the file time because the transcripts have no timestamps.
- **Platforms.** Release binaries are for macOS and Linux. Windows builds and tests are unavailable.

## License

MIT.
