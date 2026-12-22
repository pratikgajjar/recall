package index

import (
	"encoding/json"
	"strings"
	"time"
)

// PiParser reads a pi session's entries (JSONL lines, from a file or Sova's
// store) one at a time into the messages recall indexes. It carries what
// the entries say about their session: its id, cwd, times, first prompt and
// usage. Start one at a known point by setting SessionID and Next.
type PiParser struct {
	SessionID, Project string
	StartedAt, EndedAt int64
	FirstUser          string
	Usage              Session // usage fields only; see Session
	// Next is the index the next message gets.
	Next int
	// Truncate caps each message at IndexTextMax, for indexing.
	Truncate bool
}

// Entry reads one entry; ok reports it was a message worth indexing.
func (p *PiParser) Entry(line []byte) (m Message, ok bool) {
	var ev PiEvent
	if jsonUnmarshal(line, &ev) != nil {
		return m, false
	}
	ts := ParseTime(ev.Timestamp)
	switch ev.Type {
	case "session":
		if ev.ID != "" {
			p.SessionID = ev.ID
		}
		if ev.CWD != "" {
			p.Project = ev.CWD
		}
		p.StartedAt = ts
	case "model_change":
		if ev.ModelID != "" {
			p.Usage.Model = ev.ModelID
		}
	case "custom_message":
		// What an extension delivers into the conversation: Slack
		// replies, agent messages, wakeups. Shown ones read as user turns.
		if ev.Display != nil && !*ev.Display {
			return m, false
		}
		ev.Message = PiMessage{Role: "user:" + ev.CustomType, Content: ev.Content}
		fallthrough
	case "message":
		if u := ev.Message.Usage; u != nil {
			if ev.Message.Model != "" {
				p.Usage.Model = ev.Message.Model
			}
			p.Usage.TokensIn += u.Input
			p.Usage.TokensOut += u.Output
			p.Usage.CacheRead += u.CacheRead
			p.Usage.CacheWrite += u.CacheWrite
			p.Usage.CostUSD += u.Cost.Total
		}
		text := ev.Message.Text()
		if text == "" {
			return m, false
		}
		p.Usage.Chars += int64(len(text))
		if ts > p.EndedAt {
			p.EndedAt = ts
		}
		if p.StartedAt == 0 || (ts > 0 && ts < p.StartedAt) {
			p.StartedAt = ts
		}
		if ev.Message.Role == "user" && p.FirstUser == "" && !LooksLikeWrapper(text) {
			p.FirstUser = text
		}
		if p.Truncate && len(text) > IndexTextMax {
			text = text[:IndexTextMax]
		}
		m = Message{SourceID: p.SessionID, Idx: p.Next, Role: ev.Message.qualifiedRole(), TS: ts, Text: text}
		p.Next++
		return m, true
	}
	return m, false
}

// Session is the session the entries read so far describe, holding msgs
// messages, with the usage pi records on every assistant turn: the same
// numbers `/usage` reports.
func (p *PiParser) Session(sourceID string, msgs int) Session {
	s := p.Usage
	s.Source, s.SourceID = "pi", sourceID
	s.Project, s.Title = p.Project, TitleFromPrompt(p.FirstUser)
	s.StartedAt, s.EndedAt = p.StartedAt, p.EndedAt
	s.MsgCount = msgs
	return s
}

// ParseTime reads an RFC 3339 time as Unix ms, 0 when it is not one.
func ParseTime(s string) int64 {
	if s == "" {
		return 0
	}
	for _, layout := range []string{time.RFC3339Nano, time.RFC3339} {
		if t, err := time.Parse(layout, s); err == nil {
			return t.UnixMilli()
		}
	}
	return 0
}

// LooksLikeWrapper reports a prompt a harness wrote around the user's, which
// makes a poor title.
func LooksLikeWrapper(text string) bool {
	t := strings.TrimSpace(text)
	return strings.HasPrefix(t, "<command-message>") ||
		strings.HasPrefix(t, "<command-name>") ||
		strings.HasPrefix(t, "<local-command-") ||
		strings.HasPrefix(t, "# AGENTS.md") ||
		strings.HasPrefix(t, "<environment_context>") ||
		strings.HasPrefix(t, "<user_instructions>")
}

// TitleFromPrompt makes a session's title from its first prompt.
func TitleFromPrompt(p string) string {
	p = strings.TrimSpace(p)
	if p == "" {
		return ""
	}

	if i := strings.Index(p, "</command-args>"); i > 0 {
		p = p[:i]
	}
	p = strings.NewReplacer("<command-name>", "", "</command-name>", " ",
		"<command-args>", "", "<command-message>", "", "</command-message>", " ").Replace(p)
	p = strings.Join(strings.Fields(hide(p)), " ")
	if len(p) > 80 {
		p = ClipUTF8(p, 80)
	}
	return p
}

type PiEvent struct {
	Type      string    `json:"type"`
	ID        string    `json:"id"`
	CWD       string    `json:"cwd"`
	Timestamp string    `json:"timestamp"`
	ModelID   string    `json:"modelId"` // on type=model_change
	Message   PiMessage `json:"message"`
	// On type=custom_message: who delivered it, whether pi shows it, and
	// its text in place of a message.
	CustomType string        `json:"customType"`
	Display    *bool         `json:"display"`
	Content    PiMessageBody `json:"content"`
}

type PiMessage struct {
	Role    string        `json:"role"`
	Model   string        `json:"model"`
	Content PiMessageBody `json:"content"`
	Usage   *PiUsage      `json:"usage"`
	// pi names the tool behind every result and flags failures. Both were being
	// dropped, leaving a reader to match results to calls by position.
	ToolName string `json:"toolName"`
	IsError  bool   `json:"isError"`
}

// qualifiedRole tags a tool result with the tool that produced it, and marks
// failures. CanonicalRole still sees "tool" in the prefix, so role filtering is
// unaffected.
func (m PiMessage) qualifiedRole() string {
	if m.ToolName == "" {
		return m.Role
	}
	name := m.ToolName
	if m.IsError {
		name += "!err"
	}
	return m.Role + ":" + name
}

// PiUsage is the real per-assistant-message accounting pi writes to the
// session log. Cost is already computed against the model's price sheet.
type PiUsage struct {
	Input      int64 `json:"input"`
	Output     int64 `json:"output"`
	CacheRead  int64 `json:"cacheRead"`
	CacheWrite int64 `json:"cacheWrite"`
	Cost       struct {
		Total float64 `json:"total"`
	} `json:"cost"`
}

type PiMessageBody struct {
	str   string
	parts []PiPart
}

func (b *PiMessageBody) UnmarshalJSON(data []byte) error {
	for i, c := range data {
		switch c {
		case ' ', '\t', '\n', '\r':
			continue
		case '"':
			return jsonUnmarshal(data[i:], &b.str)
		case '[':
			return jsonUnmarshal(data[i:], &b.parts)
		}
		break
	}
	return nil
}

type PiPart struct {
	Type      string          `json:"type"`
	Text      string          `json:"text"`
	Name      string          `json:"name"`
	Content   PiToolResult    `json:"content"`
	Arguments json.RawMessage `json:"arguments"`
}

type PiToolResult struct {
	str   string
	parts []PiPart
}

func (r *PiToolResult) UnmarshalJSON(data []byte) error {
	for i, c := range data {
		switch c {
		case ' ', '\t', '\n', '\r':
			continue
		case '"':
			return jsonUnmarshal(data[i:], &r.str)
		case '[':
			return jsonUnmarshal(data[i:], &r.parts)
		}
		break
	}
	return nil
}

func (m PiMessage) Text() string {
	if m.Content.str != "" {
		return m.Content.str
	}
	var b strings.Builder
	for _, p := range m.Content.parts {
		switch p.Type {
		case "text":
			if p.Text == "" {
				continue
			}
			if b.Len() > 0 {
				b.WriteByte('\n')
			}
			b.WriteString(p.Text)
		case "thinking":

		case "toolCall":
			if p.Name == "" {
				continue
			}
			if b.Len() > 0 {
				b.WriteByte('\n')
			}
			b.WriteString("[tool:")
			b.WriteString(p.Name)
			b.WriteByte(']')
			if a := ToolCallText(p.Name, p.Arguments); a != "" {
				b.WriteByte(' ')
				b.WriteString(a)
			}
		case "toolResult":
			if s := hide(p.Content.str); s != "" {
				if len(s) > 400 {
					s = ClipUTF8(s, 400)
				}
				if b.Len() > 0 {
					b.WriteByte('\n')
				}
				b.WriteString("[result] ")
				b.WriteString(s)
			}
			for _, inner := range p.Content.parts {
				if inner.Text == "" {
					continue
				}
				t := hide(inner.Text)
				if len(t) > 400 {
					t = ClipUTF8(t, 400)
				}
				if b.Len() > 0 {
					b.WriteByte('\n')
				}
				b.WriteString("[result] ")
				b.WriteString(t)
			}
		}
	}
	return b.String()
}
