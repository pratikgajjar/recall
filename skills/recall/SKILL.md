---
name: recall
description: "Search the user's own past AI chat history across pi, Codex and any installed plugin (Claude Code, Cursor) via the `recall` CLI. Use when the user references earlier work — \"how did we fix…\", \"what did I decide about…\", \"continue the…\", \"didn't we already…\" — that may live in a prior conversation."
---

# recall — search past AI chat history

Read-only full-text search over your past pi and Codex sessions (Claude Code and Cursor once their plugin is installed); pi sessions Sova keeps are searched in Sova. It covers only your own AI chats, not the web or docs. If `recall` is missing, `go install github.com/pratikgajjar/recall@latest`; if the index is stale, `recall index` (incremental).

```bash
recall find "import cycle proto" --limit 5   # ranked hits with session_id and msg; --json to parse
recall show pi:019f5c10-…                # a hit's transcript
recall memory "deploy policy"                 # memory files
```

In a Pi shell, `find` leaves out the calling session; `--in .` searches it. A first word that is not a command is an error: write `recall find <query>`.

It is FTS, not semantic: query with concrete identifiers (errors, symbols, paths).

## Inside a big session: search, don't page

Sessions can be 30k+ messages, and an outline costs about 10x what a search inside costs for the same landing spot. For a known topic:

```bash
recall find "connection pool timeout" --in pi:019f5c10-… --context 10
```

`--context N` prints the messages around each hit, like `grep -C`: 5 to check a detail, 10 to read the exchange. `--in .` is the current Pi session (`PI_SESSION_ID`), which recovers something said before a compaction. Without `--context`, `find --in` gives `msg=N`; read `show <id> --range N-5:N+5`.

For a session you know nothing about: `--outline` (table of contents), `--range 305:315` (absolute indices), `--role user,assistant`, `--tool-chars 0` (unclipped tool output), `--max-chars 0` (no page cap). Output is bounded and always says how to get the rest (`Continue with range=…`, `next:`/`prev:` lines); a wide range like `0:500` still returns only its first page.

## Filters

`--repo PATH` (`.` = cwd), `--after 7d`, `--before WHEN` (a duration, an epoch-ms `at_ms`, or `YYYY-MM-DD`), `--tag source:codex`, `--limit N`, `--json`. `recall index --full` is only for a corrupt index.
