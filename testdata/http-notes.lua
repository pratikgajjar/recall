-- http-notes.lua — test fixture for a kind = "http" plugin. It was Sova's
-- memory source; Sova no longer serves GET /memory.
--
-- Sova keeps the notes; this index is a cache of them. Sova serves its
-- owner's notes as JSONL at GET /memory?since=<ms> (since = the last wroteMs
-- seen). Each subject (person:<id>, project:<slug>, ...) is one document whose
-- title is the subject and whose messages are its notes in time order, so
-- `recall memory <terms>` finds a note and `recall memory system:sova` prints
-- the subject's whole log. Where Sova doesn't run, recall skips this plugin.

local function note_text(n)
  local out = { n.text or "" }
  if type(n.src) == "table" and #n.src > 0 then
    out[#out + 1] = "src: " .. table.concat(n.src, " ")
  end
  local meta = "how: " .. (n.how or "") .. " · id: " .. (n.sk or "")
  if type(n.replaces) == "table" and #n.replaces > 0 then
    meta = meta .. " · replaces: " .. table.concat(n.replaces, " ")
  end
  out[#out + 1] = meta
  return table.concat(out, "\n")
end

return {
  id = "sova-memory",
  kind = "http",
  url = "http://127.0.0.1:7717/memory?since={since}",

  docs = function(body, st)
    local since = tonumber(st.since) or 0
    local cursor = since
    local by, order, touched = {}, {}, {}
    for _, ln in ipairs(recall.lines(body)) do
      local n = ln ~= "" and recall.json(ln) or nil
      if type(n) == "table" and type(n.subject) == "string" and n.subject ~= "" then
        local notes = by[n.subject]
        if not notes then
          notes = {}
          by[n.subject] = notes
          order[#order + 1] = n.subject
        end
        notes[#notes + 1] = n
        local wrote = tonumber(n.wroteMs) or 0
        if wrote > since then touched[n.subject] = true end
        if wrote > cursor then cursor = wrote end
      end
    end
    st.since = cursor

    local docs = {}
    for _, subject in ipairs(order) do
      if touched[subject] then
        local notes = by[subject]
        table.sort(notes, function(a, b)
          if a.atMs ~= b.atMs then return (a.atMs or 0) < (b.atMs or 0) end
          return (a.sk or "") < (b.sk or "")
        end)
        local msgs = {}
        for i, n in ipairs(notes) do
          msgs[i] = { role = "memory", ts = n.atMs, text = note_text(n) }
        end
        docs[#docs + 1] = {
          id = subject,
          title = subject,
          project = "sova",
          started_at = notes[1].atMs,
          ended_at = notes[#notes].atMs,
          messages = msgs,
        }
      end
    end
    return docs
  end,
}
