# recall

Search your AI chat history from the terminal. recall reads the history of
pi and Codex (Claude Code, Cursor and Cursor Agent through plugins), and finds
a past conversation in milliseconds.

Why: each coding agent keeps its own history in its own format, and searches
only that, if at all. "How did we fix that flaky test?" can be in any of them.
On a laptop with 6,060 sessions, `recall find` searches all of them in 38 ms
(median).

![A pi agent uses recall to find how a flaky test was fixed in an earlier session, then answers](packages/pi-recall/assets/demo.png)

_Above: a real pi session. The agent searches the project's history with
`recall find`, reads the matching messages with `--context`, and answers with
the commit. The history in the image is a synthetic demo._

## How it works

![recall index reads new lines into a local SQLite FTS5 index; find searches it; show reads the full session from its source](docs/flow.svg)

1. `recall index` reads only the new lines of each session file.
2. One writer adds them to a local SQLite FTS5 index.
3. `recall find` ranks the hits with BM25 in about 40 ms.
4. `recall show` reads the full session again from its source.

recall reads each tool's own files and does not change them. It keeps one
search index at `~/.recall/index.sqlite`. You can delete the index at any
time and build it again.

`find` and `show` print `<masked>` in place of a credential: a token by its
prefix, a private key, an `Authorization` value, a URL password, a random
value under a name such as `password`, and base64 that decodes to one of
these. A password that is a plain word is not recognized. The source files
keep what they hold, and the index can hold some of it too: a session title,
or text that an older recall indexed. Share neither.

## Install

Use one of these commands:

```bash
brew install pratikgajjar/tap/recall
curl -fsSL https://raw.githubusercontent.com/pratikgajjar/recall/main/install.sh | sh
go install github.com/pratikgajjar/recall@latest
```

Prebuilt binaries for macOS and Linux are on the
[releases page](https://github.com/pratikgajjar/recall/releases). recall is
one static Go binary. It does not need CGO.

## Quick start

```bash
recall index
recall doctor
recall find "flaky checkout test"
```

`index` builds the index (about 1 minute for 6,000 sessions), `doctor` shows
the sources that recall found, and `find` searches them.

![recall find shows ranked hits from pi, Claude Code and Codex; --context shows the messages around a hit](docs/cli.png)

One search covers all sources. Each hit shows the source, the project, the
session id and the matched text. `--context N` also shows the N messages
around each hit.

### Try it on a demo history

This runs on a synthetic history (three pi sessions, two Codex sessions, one
Claude Code session) in a scratch home. The subshell keeps your own HOME and
index untouched, and turns off the local session store request (see Limits):

```bash
rm -rf /tmp/recall-demo /tmp/recall-corpus.py
curl -fsSL -o /tmp/recall-corpus.py https://raw.githubusercontent.com/pratikgajjar/recall/main/scripts/demo/corpus.py &&
python3 /tmp/recall-corpus.py /tmp/recall-demo &&
( export HOME=/tmp/recall-demo RECALL_SOVA_URL=off; unset RECALL_INDEX SOVA_URL
  recall plugin install claude
  recall index
  recall find "flaky checkout test" --limit 3 )
```

Output:

```
installed claude → /tmp/recall-demo/.recall/plugins/claude.lua
  codex        2 sessions        4 messages  6ms
  pi           3 sessions       14 messages  2ms
  claude       1 sessions        2 messages  1ms
indexed 6 sessions in 21ms → /tmp/recall-demo/.recall/index.sqlite
2026-12-12 17:00  pi      ~/code/shop-api           The checkout test fails about one run in twenty on CI. Find…
    id=pi:d55c7672-c4c7-5f18-9158-6150809d66b4  msg=-1  role=title
    [The «checkout» «test» fails about one run in twenty on CI. Find…]

2026-12-08 14:00  claude  ~/code/web                The checkout button double-submits on slow networks.
    id=claude:94b0155c-81ff-5626-99c2-75039ee9da01  msg=-1  role=title
    [The «checkout» button double-submits on slow networks.]

2026-11-27 11:02  codex   ~/code/shop-api           Stripe retries our webhook and we create duplicate orders.
    id=codex:bef4bbbe-b710-5cc2-9f62-32aaaac885e7  msg=1  role=assistant
    …The «checkout» flow is now idempotent for webhook retries.

next: recall find "flaky checkout test" --limit 3 --before 1795777320000
```

Your dates, times and `--before` value differ: the demo history is dated
relative to today and shown in your time zone. The ms timings depend on your
machine. The hits, ids and their order are the same.

One query found hits in pi, Claude Code and Codex. To read the first one, in
the same scratch home:

```bash
( export HOME=/tmp/recall-demo RECALL_SOVA_URL=off; unset RECALL_INDEX SOVA_URL
  recall show pi:d55c7672-c4c7-5f18-9158-6150809d66b4 )
```

## Use recall with an agent

An agent uses the same CLI that you use. recall has no server and no tool
schema. A skill file tells the agent which commands to run.

| Agent | Setup |
|---|---|
| pi | `pi install npm:@pratikgajjar/pi-recall` ([details](packages/pi-recall)) |
| Claude Code | `recall skill install ~/.claude/skills/recall` |
| Other skill systems | `npx skills add pratikgajjar/recall` |
| Any agent with a shell | Tell the agent to read `recall --help` |

The binary contains the skill file. `recall skill install DIR` writes it to
DIR. Without DIR, the command updates each copy that is already installed.
`recall doctor` shows a copy that is older than the binary.

Then ask the agent a question about earlier work. For example: _"Use recall
to find how we fixed the flaky checkout test."_

## Commands

```
recall find <query>                search; show ranked hits
recall show <session-id>           show one session, read again from its source
recall open <session-id>           open the session in its own tool
recall stats                       sessions, messages, tokens and cost
recall index [--full] [--prune] [--wait] [--compact]
                                   update the index
recall memory [terms]              search memory files; an exact title shows the file
recall plugin list|install|remove|test  manage Lua plugins
recall skill install [DIR]         install or update the agent skill
recall doctor                      show sources, index size and skill status
```

### Search flags

You can put a flag anywhere on the command line.

| Flag | Effect |
|---|---|
| `--repo PATH` | Search one project and its subfolders. `.` is the Git repository of the current directory. |
| `--in SESSION-ID` | Search one session. `.` is the current pi session. |
| `--after WHEN`, `--since WHEN` | Messages said after WHEN (sessions active since then, with no query): `7d`, `YYYY-MM-DD` or epoch milliseconds. |
| `--before WHEN` | Messages said before WHEN (sessions started before then, with no query). |
| `--tag source:<id>` | One source, for example `source:pi` or `source:docs`. Tags written before v0.13.0 also still filter. |
| `--context N` | Show N messages before and after each hit. |
| `--limit N` | Show at most N hits. The default is 30. |
| `--json` | Write JSON. |

In a pi shell, `find` leaves out the calling session (`PI_SESSION_ID`): its
own transcript holds the words just typed. Search it with `--in .`.

A first word that is not a command is an error, not a search: `recall flaky`
fails and names `recall find flaky`. A query with spaces still searches.

Text output ends with `next:` and `prev:` lines. In a list of hits each is a
complete command for the next page. In `show` and `--context` it is the
`--range` to add.

If `--repo` or a time flag removes all hits, recall says so. It also gives
the newest hit outside the filter and the command without the filter:

```
$ recall find "flaky checkout" --since 7d
no matches
// 3 hits are outside the time range. The newest is from 2026-10-24 in ~/code/shop-api. To search them: recall find "flaky checkout" --limit 30
```

An agent that guesses `--since 30d` for "last month" can then correct the
guess. Without the hint, the agent can tell you that the work never
happened.

### Read a long session

Some sessions have thousands of messages. Do not read all of them.

1. To find a topic in a session, search the session:
   `recall find "pool timeout" --in pi:019f... --context 3`.
2. To see the structure of a session, use `recall show <id> --outline`.
   The outline shows one line for each turn. It shows a run of tool calls
   as one line.
3. To read part of a session, use `--range`. The value is a Python slice:
   `305:315`, `:50` or `-50:`.
4. To remove tool output, use `--role user,assistant`.

Each message has a `## N role` header, so each part of a session shows its
position. Output has limits. A session with more than 200 messages shows the
outline first. A read stops at about 20,000 bytes and tells you the next
range. A tool result stops at 600 bytes. Use `--tool-chars 0` to see all
of it.

### Tokens and cost

`recall stats` shows sessions, messages, tokens and cost by source, project
and model. In this sample the figures and names are made up, and the total and
the `… N more` lines are left out.

```
$ recall stats --projects 2 --models 3
SOURCE  SESSIONS  MESSAGES  TOKENS  COST    PROJECT
pi      100       2000      10.0M   $10.00  (all)
        20        500       3.0M    $3.00     ~/code/shop-api
        10        400       2.0M    $2.00     ~/code/web
codex   50        1000      5.0M    -       (all)
        15        300       1.5M    -         ~/code/shop-api
        10        200       1.0M    -         ~/code/web

MODEL          SOURCE  SESSIONS  TOKENS  CACHED  COST
example-large  pi      60        6.0M    50%     $8.00
example-small  pi      40        4.0M    50%     $2.00
example-code   codex   50        5.0M    50%     -
```

recall does not have a price list. It shows only the values that each tool
wrote:

| Source | Model | Tokens | Cost |
|---|---|---|---|
| pi | `message.model` | `usage` of each message, added together | `usage.cost.total` |
| codex | `turn_context.model` | last `token_count` total | not recorded |
| cursor | `modelConfig.modelName` | `contextTokensUsed` | `usageData.costInCents` |
| claude, cursor-agent, plugins | not recorded | estimate | not recorded |

An estimate starts with `~`. recall calculates it from the length of the
text. A `-` means that the source does not record the value.

`recall stats --csv usage-` writes `usage-projects.csv` and
`usage-models.csv`. The files contain raw numbers and an `estimated` column.
All filters apply. Row limits do not apply.

## Sources

| Tool | Files | Notes |
|---|---|---|
| pi | `~/.pi/agent/sessions/<cwd>/*.jsonl`, `~/.pi/agent/subagents/` | Append-only JSONL. recall reads only the new lines. |
| Codex CLI | `~/.codex/sessions/YYYY/MM/DD/rollout-*.jsonl`, `~/.codex/archived_sessions/` | Append-only JSONL, and the `.jsonl.zst` files Codex compresses it to. |
| Claude Code (plugin) | `~/.claude/projects/<cwd>/*.jsonl` | `recall plugin install claude`. |
| Cursor (plugin) | `~/Library/Application Support/Cursor/User/globalStorage/state.vscdb` | `recall plugin install cursor`. SQLite, opened read-only. |
| Cursor Agent CLI (plugin) | `~/.cursor/projects/<slug>/agent-transcripts/<id>/<id>.jsonl` | `recall plugin install cursor-agent`. No timestamps in the file, so recall uses the file time. |

To index another source, add a Lua plugin. See [Index anything](#index-anything).

## The index

recall stores the index at `~/.recall/index.sqlite`. Set `RECALL_INDEX` to use
a different file.

- **Search.** SQLite FTS5 with BM25 ranking. The first 1,500 bytes of a
  message have full weight. recall indexes the remainder in windows with less
  weight. Thus recall also finds text deep in a long message.
- **Updates.** `recall index` reads only the new lines of each changed
  file. When nothing changed, a run takes about 50 ms. The pi extension runs
  it after each agent turn.
- **Concurrent runs.** A lock file lets only one `recall index` write at a
  time. A second run exits at once: the first one indexes every source, and
  the next run picks up what it missed. `recall index --wait` waits for it
  instead.
- **Maintenance.** FTS5 keeps deleted rows until it merges the index. recall
  counts the deleted rows. When they are more than 10% of the live rows,
  recall merges the index and returns the free space to the disk. It also
  does this after `--full`. If another program, such as an older recall,
  wrote to the index, recall finds its deletes too. The work goes in short
  steps, at most 20 seconds per run, and the next run continues it.
  `recall index --compact` finishes it in one go; when a quarter or more of
  the file is free, that is one `VACUUM` of the live data.
- **Removed sessions.** `recall index --full --prune` removes sessions that
  are no longer in their source.

Measured on one Apple silicon laptop with 6,060 sessions and 1.1 million
indexed rows:

| Operation | Time |
|---|---|
| Search, median | 38 ms |
| Search, p95 | 68 ms |
| `recall index`, no changes | 55 ms |
| `recall index --full` | 70 s |
| Index size | 1.5 GB |

## Index anything

![A Lua plugin changes JSONL, Markdown or SQLite bytes into sessions and messages; recall gives every source the same BM25 index and commands](docs/plugins.svg)

recall is not limited to chat history. It indexes any data that you can
change into a list of text records. All sources use one contract:

| Part | Fields | Purpose |
|---|---|---|
| Session | `id`, `title`, `project`, `started_at` | One unit to find and open: a chat, a note, a document |
| Message | `role`, `ts`, `text` | One searchable record in the session |
| Checkpoint | opaque string | The point where the next scan continues |

The built-in adapters for pi and Codex are Go code that makes this contract. A Lua plugin makes the same contract without a new build
of recall. `recall memory` is a Lua plugin.

Each source that makes the contract gets these functions from recall:

- BM25 search with `recall find`, with the same ranking as the chat sources
- Incremental scans: recall reads only new lines or changed files
- `show`, `--repo`, `--json` and `stats`
- A `source:<id>` facet, for example `--tag source:docs`. It also selects
  the sources named `<name>-<id>`, so `recall memory` searches `memory` and
  a `work-memory` plugin.

### Write a plugin

This plugin makes each Markdown file under `~/code` searchable. Save it as
`~/.recall/plugins/docs.lua`:

```lua
return {
  id = "docs",
  kind = "file",
  roots = { "~/code" },
  glob = "*.md",
  resume = "file://{id}",

  file = function(doc)
    local title = doc.text:match("^#%s+([^\n]+)") or doc.basename
    local session = { id = doc.path, project = doc.dir, title = title, started_at = doc.mtime }
    return session, { { role = "doc", ts = doc.mtime, text = doc.text } }
  end,
}
```

Then test it, index and search:

```bash
recall plugin test ~/.recall/plugins/docs.lua ~/code/api/docs/runbook.md
recall index
recall find "rotate postgres password" --tag source:docs
```

recall does not go into `.git`, `node_modules` or `vendor` directories.

### Plugin kinds

| Kind | Input | recall calls | Resume |
|---|---|---|---|
| `line` | A JSONL file | `line(line, st)` for each line. `st` keeps state for the file. | Byte offset. recall reads only new lines. |
| `file` | A whole file | `file(doc)` one time for each changed file | File size and time |
| `kv` | A SQLite key/value table | `session(id, header, related_rows, st)` one time for each session | An integer `watermark` column. Without one, a full scan. |
| `http` | The body of a GET to a `url` on this machine | `docs(body, st)` returns a list of sessions, each with its `messages` | `st.since`. recall puts it in the URL's `{since}`. If that answer is empty, nothing changed. Otherwise recall gets `since=0` and the plugin returns the documents that changed. |

An `http` plugin's URL must be `localhost` or a loopback address. When
nothing listens there, recall skips the plugin.

A plugin can also set `model`, `tokens_in`, `tokens_out`, `cache_read`,
`cache_write` and `cost_usd`. Then `recall stats` shows real usage for the
source.

### Helpers

A plugin does not parse JSON or time itself. Go does this work:

| Helper | Result |
|---|---|
| `recall.get(bytes, "a.b[0].c")` | One value from JSON, by path |
| `recall.json(bytes)` | The full JSON value as a Lua table |
| `recall.lines(s)` | An array of lines |
| `recall.time(s [, fmt])` | Unix milliseconds. `fmt` is `rfc3339`, `unix_ms`, `unix_s` or a Go layout. |
| `recall.truncate(s, n)` | `s`, cut to at most `n` bytes, never inside a character |

### Safety

recall runs each plugin in a Lua VM without the `os`, `io`, `package` and
network functions. A plugin cannot read files, run commands or connect to a
network. For an `http` plugin, recall makes the request and gives the
plugin the body. If a plugin runs for more than 60 s on one file, recall stops it,
skips that file and continues. If a plugin fails to load, recall skips the plugin and
indexes the other sources.

### Manage plugins

| Command | What it does |
|---|---|
| `recall plugin list` | Shows bundled and installed plugins. |
| `recall plugin install obsidian` | Copies a bundled plugin to `~/.recall/plugins`. |
| `recall plugin remove obsidian` | Deletes it and forgets what it indexed. |
| `recall plugin test my.lua sample` | Shows the records that a plugin makes from a file. |

Bundled plugins: `obsidian`, `memory`, `claude`, `cursor`, `cursor-agent`, and
Lua versions of `pi` and `codex`. A plugin with the same `id` as a built-in
adapter replaces it. Use this to change a source without a new
build. Tests check that the Lua versions of `pi`, `claude`, `codex` and
`cursor` give the same records as the Go adapters.

See [`plugins/`](plugins/) for examples and
[`architecture.md`](architecture.md) for the full contract.

## Use it from Go

Two packages work without the command:

- [`index`](https://pkg.go.dev/github.com/pratikgajjar/recall/index): the search
  index, for messages you ingest yourself.
- [`mask`](https://pkg.go.dev/github.com/pratikgajjar/recall/mask): hides
  credentials in text someone else will read.

Each has a runnable example (`index/example_test.go`, `mask/example_test.go`).
Before v1 their API may change in a minor version.

## Design

- **Read-only.** The source files stay the source of truth.
- **No copies.** The index contains only text for search and session data.
  `show` reads the session again from its source.
- **One binary.** One Go executable, 12 to 16 MB, without CGO.
- **One interface.** Each source implements the `Adapter` interface in
  `types.go`.

[`autoresearch.md`](autoresearch.md) records how the search and index
behaviour was measured, and the experiments that failed.

The images in this README come from [`scripts/demo`](scripts/demo) and a
synthetic history: `capture-pi.sh` records the pi session, `render.py` makes
the screenshots, and `diagrams.py` makes the animated diagrams.

## Compared with other tools

These tools also search coding-agent history. The rows come from each
project's README (December 2026), not from our own tests.

| | recall | [cass](https://github.com/Dicklesworthstone/coding_agent_session_search) | [ah](https://github.com/nihen/ah) | An agent's own resume search |
|---|---|---|---|---|
| Sources | pi and Codex; Claude Code, Cursor, Cursor Agent and Obsidian through bundled plugins | 35 agents | 12 agents | That agent only |
| Search | BM25 over a SQLite FTS5 index that reads only new lines | Lexical; semantic too once you download a model | Regex over the session files on each query, no index | Varies |
| Your own data | Any source, through a sandboxed Lua plugin | Built-in connectors | A custom agent that reuses a built-in parser | No |
| Interface | CLI, agent skill, pi extension that indexes after each turn | TUI, CLI, JSON mode for agents | CLI with JSON output, fzf picker, resume, MCP server | The agent's UI |
| License | MIT | MIT with an OpenAI/Anthropic rider | MIT | n/a |

To cover the most agents, or to search by meaning, use cass. recall is
smaller: one static Go binary with keyword search, and a short Lua plugin
makes any text source searchable.

## Limits

- **Keyword search only.** BM25 ranks messages that share words with the
  query. A search for "auth bug" does not find "login failure".
- **Fewer sources.** pi and Codex are built in. Claude Code, Cursor and Cursor
  Agent need `recall plugin install`. Other agents need a Lua plugin.
- **Size.** The 6,060-session index above is 1.5 GB. There, a first index or
  `--full` run takes about 70 s.
- **Usage numbers.** Tokens and cost show only what each tool wrote.
  Sessions with no recorded usage, which includes all Claude Code and Cursor
  Agent ones, show estimates (`~`). Codex records no cost.
- **A local request.** For pi sessions, `recall find`, `show` and `open` also
  ask `http://127.0.0.1:7717`, where an external session store can serve the
  sessions it keeps. When nothing listens there and no store ever answered,
  recall goes on without a message. When one that you set or used before does
  not answer, `find` ends with a note that its sessions were not searched.
  `RECALL_SOVA_URL` (or `SOVA_URL`) sets another address, with its `http://`,
  and `RECALL_SOVA_URL=off` turns the request off. By default recall sends
  nothing off the machine.
- **Platforms.** Release binaries are for macOS and Linux. Windows is not
  built or tested.
- **Cursor Agent** transcripts have no timestamps, so recall uses the file
  time.

## License

MIT.
