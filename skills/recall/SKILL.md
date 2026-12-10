---
name: recall
description: "Search the user's own past AI chat history across Cursor, Claude Code, Codex, and pi via the `recall` CLI. Use when the user references earlier work — \"how did we fix…\", \"what did I decide about…\", \"continue the…\", \"didn't we already…\" — that may live in a prior conversation."
---

# recall — search past AI chat history

Read-only full-text search over your past Cursor, Claude Code, Codex and pi sessions. It covers only your own AI chats, not the web or docs. If `recall` is missing, `go install github.com/pratikgajjar/recall@latest`; if the index is stale, `recall index` (incremental).

```bash
recall find "import cycle proto" --limit 5   # ranked hits with session_id and msg; --json to parse
recall show cursor:94dc8775-…                # a hit's transcript
recall last --repo .                          # latest session in this repo
recall related <id>                           # neighbouring sessions on the same topic
recall memory "deploy policy"                 # memory files and Sova's notes
recall memory system:sova                     # an exact subject prints all its notes
recall skill github                           # an exact skill name prints the skill
```

It is FTS, not semantic: query with concrete identifiers (errors, symbols, paths).

Where Sova runs, `recall memory` also searches Sova's notes, one document per subject (`person:<id>`, `project:<slug>`, `system:<slug>`); a newer note `replaces` an id. `recall index --wait` first shows a note written in this session.

## Inside a big session: search, don't page

Sessions can be 30k+ messages, and an outline costs about 10x what a search inside costs for the same landing spot. For a known topic:

```bash
recall find "connection pool timeout" --in cursor:94dc8775-… --context 10
```

`--context N` prints the messages around each hit, like `grep -C`: 5 to check a detail, 10 to read the exchange. `--in .` is the current Pi session (`PI_SESSION_ID`), which recovers something said before a compaction. Without `--context`, `find --in` gives `msg=N`; read `show <id> --range N-5:N+5`.

For a session you know nothing about: `--outline` (table of contents), `--range 305:315` (absolute indices), `--role user,assistant`, `--tool-chars 0` (unclipped tool output), `--max-chars 0` (no page cap). Output is bounded and always says how to get the rest (`Continue with range=…`, `next:`/`prev:` lines); a wide range like `0:500` still returns only its first page.

## Tags and filters

```bash
recall tag . deploy-rca                  # current Pi session (needs PI_SESSION_ID; never guesses)
recall tag cursor:94dc8775-… deploy-rca # another session
recall tag                                # all tags and counts; -d <id> <tag> removes, -l [id] lists
recall sessions --tag deploy-rca          # filter; repeat --tag to AND; --tag source:cursor filters by source
```

Tags survive `recall index --full`, which is only for a corrupt index. Other filters: `--repo PATH` (`.` = cwd), `--after 7d`, `--before WHEN` (a duration, an epoch-ms `at_ms`, or `YYYY-MM-DD`), `--limit N`, `--json`.
