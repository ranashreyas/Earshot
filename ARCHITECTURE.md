# Earshot: design doc

*Working name. Status: design only, not implemented. 2026-12-13.*

**What it is:** you call your own Twilio number and put the phone on the table. The agent stays silent and transcribes the room. Tap a key and it works out what you need from the last minute of conversation, your memory and your work tools, then **texts you the answer within seconds**. Memory updates live during the call. When you hang up you get a summary.

**Out of scope:** adding the agent to an existing phone call, and taking actions such as sending email or creating tickets. It only reads, remembers and texts *you*.

---

## 1. Goals and budgets

| Goal | Target |
|---|---|
| Key press → phone buzzes (p50) | **≤ 4 s** (p90 ≤ 7 s) |
| Speech → finalized transcript | ≤ 1 s |
| Speech → memory updated | ≤ 15 s (one extraction tick) |
| Call connect → context preloaded | ≤ 3 s, finished before the first tap is likely |
| Harness overhead per tap (our own code) | **< 30 ms** |

Where the 4 s goes when the needed context is already preloaded:

| Step | Budget | Notes |
|---|---|---|
| DTMF → our server | ~50–100 ms | Twilio `dtmf` event on the Media Streams WebSocket |
| Assemble context | < 20 ms | All in memory: transcript ring buffer, prefetch cache, memory hits |
| Model call (structured answer) | ~1–2 s | Prompt cache warm. **Measure this first** (§9) |
| Twilio Messages API POST | ~200–400 ms | |
| Carrier delivery | ~1–3 s | Not ours to control |

Model and carrier time dominate. Every design decision below either keeps work **off** the tap path or makes the one model call on it as small as possible.

---

## 2. Language and runtime: Go, one binary

You asked whether C would be faster. Twilio Media Streams is a **plain JSON-over-WebSocket protocol**, so any language works and nothing requires a Twilio SDK.

The audio load is tiny: 8 kHz μ-law is 8 KB/s, about 50 base64 frames a second. Whatever language you choose, its own processing time is under 1 ms per event. Every network hop costs 10–100 ms and the model call costs over 1,000 ms. A faster language therefore buys almost nothing, so pick on SDK coverage and simplicity:

| Option | Twilio | Deepgram | Anthropic SDK | MCP client | Verdict |
|---|---|---|---|---|---|
| C | none (hand-rolled TLS/WS/JSON/OAuth) | none | none | none | Months of plumbing for under 1 ms gained. **No.** |
| Rust | community | community | **no official SDK** | official | Fast, but you'd hand-write the Claude client. |
| **Go** | official `twilio-go` (webhook signature validation, SMS) | official | **official `anthropic-sdk-go`** | official `go-sdk` | **Chosen.** Goroutine per call, one static binary, low GC pauses. |
| TypeScript/Node | official | official | official | official | Fine, but uses more memory and has heavier event-loop contention. |
| Python | official | official | official | official | GIL and async overhead in the hot loop. Avoid. |

**No web framework, no queue, no separate services.** One Go process holds:
- the `net/http` server for the TwiML webhook,
- the WebSocket handler,
- in-process SQLite,
- goroutines per call.

Deploy it on one small VM **in US East** (e.g., Fly.io `iad`), close to Twilio's US1 region, Deepgram and the Anthropic API. Serverless doesn't fit, because the call holds a WebSocket open the whole time.

---

## 3. System overview

```mermaid
flowchart LR
  Phone[Your phone\nmic on table] -->|PSTN| TW[Twilio number]
  TW -->|POST /voice| SRV
  TW <-->|Media Streams WS\nμ-law frames + dtmf| SRV[earshot (Go)]
  SRV <-->|streaming WS| DG[Deepgram nova-3\ninterim + diarize]
  SRV -->|Messages API| CL[Claude]
  SRV <-->|MCP over HTTP| GW[Google Workspace MCP\nGmail · Calendar · Drive · Docs]
  SRV <-->|MCP over HTTP| AT[Atlassian Rovo MCP\nJira · Confluence]
  SRV --- DB[(SQLite: calls + memories\nwrite-through)]
  SRV -->|REST| SMS[Twilio Messaging] --> Phone
```

### Per-call goroutines
```
call ─┬─ twilioReader    Twilio WS → (audio → Deepgram) / (dtmf → tapCh) / (stop → end)
      ├─ deepgramReader  Deepgram WS → transcript ring buffer (interim + final, speaker-labeled)
      ├─ fastSpotter     on each final utterance: regex for Jira keys, URLs, emails, $/dates → instant prefetch
      ├─ ticker (N=10s)  live loop: extract → reconcile memory → prefetch      (§5, §6)
      ├─ tapHandler      tapCh → answer → SMS                                  (§7)
      └─ onEnd           consolidation pass + summary SMS                      (§8)
```
Shared per-call state is one struct behind a mutex: transcript ring, prefetch cache, linked event, working memory set. The tap path only *reads* it. The whole memory corpus is also in RAM (§6.2), so the tap path never touches the database.

---

## 4. Twilio: the voice layer

**Inbound webhook `POST /voice`:**
- Validate `X-Twilio-Signature`.
- Check `From` against an **allowlist** (your number).
- Return:

```xml
<Response>
  <Connect>
    <Stream url="wss://earshot.example.com/media">
      <Parameter name="callToken" value="{signed, short-lived}"/>
    </Stream>
  </Connect>
</Response>
```

- **`<Connect><Stream>` (bidirectional) is required.** Only bidirectional streams emit `dtmf` events, and DTMF support there has been GA since Feb 2024. Unidirectional `<Start><Stream>` gets no keypad events.
- **We never send media back, so the agent stays silent.** The call stays up while the WebSocket is open.
- **Messages handled:** `start` (callSid, custom params), `media` (base64 μ-law, 8 kHz), `dtmf` (`digit`), `stop`.
- **Recording:** we already hold the audio, so the server writes raw μ-law to `calls/{id}/audio.ulaw` and final utterances to `calls/{id}/transcript.jsonl` itself. No Twilio Recording is needed.
- **Security:**
  - Caller ID can be spoofed, but **answers are only ever texted to your registered number, never spoken into the call.** A spoofer learns nothing. At worst they inject fake transcript.
  - Optional: a 4-digit PIN entered as DTMF at the start.

**Outbound text:** Twilio Messages API from a Messaging Service.
- **Register A2P 10DLC or toll-free now, because approval takes days.**
- The sole-proprietor brand only applies if you have no EIN.
- Fallback channel for the demo: the WhatsApp sandbox, behind the same `Notifier` interface.

---

## 5. Transcription

- **Deepgram streaming, `nova-3`:**
  - `encoding=mulaw&sample_rate=8000&channels=1`. Twilio's format needs no resampling.
  - `interim_results=true&diarize=true&smart_format=true&punctuate=true`.
  - `diarize_model` is rejected on streaming requests. Use `diarize=true`.
- **Ring buffer:** holds the last ~10 min of utterances `{speaker, text, t0, t1, final}`. The tap path reads it including interim words, so words spoken a moment ago are already there.
- **Speaker naming:** "Speaker 0/1/…" are mapped to names over the call. The owner is the speaker who presses keys, or the loudest and closest voice. Others are named from calendar attendees as names come up (§6.4). Treat this as a best guess.
- **Phone mic risk:** iPhone **Voice Isolation** suppresses voices other than the holder's, which here means exactly the people you want. The user should set Mic Mode to Standard or Wide Spectrum. **Test this before anything else** (§9).

---

## 6. Memory: mem0-style, updated live

### 6.1 What mem0 does, and what we change
- **mem0:** an LLM **extracts** salient facts from new conversation. A second step retrieves similar existing memories and the LLM picks **ADD / UPDATE / DELETE / NOOP** for each fact. Every change is logged. Mem0g adds an entity/relation graph.
- **Our changes:**
  1. Run it **every N seconds during the call**, not after.
  2. Merge it with **prefetch-query extraction**, so one model call feeds both memory and prefetch.
  3. **Soft-delete with validity intervals** instead of hard delete, so "it was X, now it's Y" keeps its history.
  4. Link every memory to **the call, the source utterances and a calendar event** when one is found.

### 6.2 Storage: two tables, no joins, no reads on the hot path

**Principle:** one user's whole memory fits easily in RAM (10k memories × 512-dim embeddings ≈ 20 MB). So:
- The Go process **loads every memory at startup and keeps it in RAM.**
- SQLite (in-process, WAL, `synchronous=NORMAL`) is **write-through persistence only**: no reads during a call, so no round trips.
- **Searching is done in Go**, not by SQL. The data tables are the only tables: no FTS5 or sqlite-vec virtual tables, and no extensions.

```sql
CREATE TABLE calls (
  id         TEXT PRIMARY KEY,   -- Twilio CallSid
  started_at INTEGER NOT NULL,   -- unix seconds
  doc        TEXT NOT NULL       -- JSON, see below
);

CREATE TABLE memories (
  id   INTEGER PRIMARY KEY,
  text TEXT NOT NULL,            -- the memory itself, e.g. "Dana wants the Acme renewal priced by Friday"
  emb  BLOB,                     -- float32 embedding; NULL until the async embed lands
  doc  TEXT NOT NULL             -- JSON, see below
);
```

**`calls.doc`** holds everything about one call:
```json
{
  "ended_at": 1765700000,
  "event": {"gcal_id": "…", "title": "Acme sync", "start": 0, "end": 0,
            "attendees": ["Dana Lee <dana@acme.com>"], "score": 0.92},
  "speakers": {"0": "me", "1": "Dana Lee"},
  "taps": [{"t": 312.4, "key": "1", "intent": "recall", "sms": "…", "ms": {"model": 1430, "sms": 260}}],
  "bookmarks": [845.1],
  "summary": "…"
}
```

**`memories.doc`** holds the metadata, provenance and history of one memory:
```json
{
  "kind": "commitment",
  "conf": 0.9,
  "entities": ["Dana Lee", "Acme", "renewal"],
  "call_id": "CA…", "event_id": "gcal…",
  "src": [["CA…", 41], ["CA…", 42]],
  "valid_from": 1765699000, "valid_to": null,
  "pinned": false,
  "history": [{"op": "UPDATE", "at": 1765699500, "call_id": "CA…", "before": "…by Thursday"}]
}
```

Seven tables became two:

| Was | Now |
|---|---|
| `utterances` table | Append-only file `calls/{id}/transcript.jsonl` next to `audio.ulaw`. Memories point to lines with `[call_id, line_no]` in `src`. |
| `memory_sources`, `memory_ops` | Inline in `memories.doc` (`src`, `history`). An UPDATE appends to `history`; a DELETE sets `valid_to`. |
| `entities`, `edges` | **Entities are memories** of kind `person`, `project`, `org` or `ticket`, with `aliases` in `doc`. Links are the `doc.entities` name arrays. The graph is built in RAM at startup by indexing those arrays. |
| `events` cache | A snapshot of the linked event in `calls.doc.event`. Live calendar data comes from the connector. |
| `prefetch_cache` | Per-call RAM only. Never persisted. |
| OAuth tokens | Encrypted `secrets.json` on disk, outside the DB. |

**Retrieval, all in Go over the in-RAM slice** (milliseconds at this size):

`score = 0.45 × cosine(emb) + 0.35 × keyword(BM25-lite over text) + 0.20 × entity overlap`

- Only memories that are still valid count (`valid_to` is null).
- A memory with no embedding yet is scored on keyword and entity only, so the tap path never waits for an embed.
- **Embeddings:** Voyage, computed asynchronously after each write.
- `kind`: `fact | preference | commitment | decision | number | person_attr | todo_for_me | person | project | org | ticket`.

**Writes:** one transaction per tick. It upserts the changed `memories` rows and rewrites one `calls.doc`; the transcript file is appended separately.
- Go owns the full JSON for each row and writes whole docs. There's no `json_set` and no read-modify-write in SQL.
- Indexes: primary keys only.

**When to grow:** if memories pass ~100k, add an FTS5 index and sqlite-vec over `memories` as indexes, not new data tables. The schema stays the same.

### 6.3 The live loop (every N = 10 s, skipped when there's no new final speech)

```
1. window   = new final utterances since last tick + 60 s of context
2. EXTRACT  (one Claude call, structured output):
     { facts[{text, kind, entities[], utterance_ids[]}],
       entities[{name, kind}],
       prefetch[{source, query, why}],     ← feeds §6.5
       topic, event_hints[] }
3. in parallel:
     a. PREFETCH  run prefetch[] against connectors (timeout 1.5 s each)  → per-call RAM cache
     b. CANDIDATES for each fact: top-5 similar memories (hybrid retrieval in RAM, a few ms)
4. RECONCILE (Claude call, structured output):
     ops[{op: ADD|UPDATE|DELETE|NOOP, memory_id?, text, kind, confidence}]
5. apply ops in RAM → one write transaction (upsert memories with `history` appended in `doc`) → async embed
```

This costs two model calls per tick, and **both run off the tap path**. Ticks don't overlap: if one runs long, the next tick takes the combined window.

**Explicit CRUD by you:**
- Key `5` pins the last ~20 s as a memory (`pinned=1`, confidence 1.0).
- Saying it aloud works too ("remember that…"): the extractor treats it as high priority.
- **Memo mode:** call the agent alone and dictate. The same pipeline handles it, so no special mode is needed.

### 6.4 Linking to calendar events
1. **At call connect:** fetch events overlapping `[now − 30 min, now + 30 min]`. Score each by time overlap; for example, a call starting inside an event's window gets a high prior.
2. **During the call:** raise or lower the score using evidence from the transcript: attendee names spoken, title or description keywords, and the extractor's `event_hints`.
3. **Linking:**
   - Link when one event's score clearly leads, which takes about 1–2 ticks. Re-evaluate if new evidence flips it.
   - Two overlapping events: hold both candidates until the evidence picks one.
   - No event at all: a free-floating call.
4. **When linked:**
   - the call and all its memories get `event_id`;
   - attendees become `person` entities, which also drives speaker naming;
   - the event's description, attachments and linked docs go into prefetch.

The link is stored **locally only**. Nothing is written back to Google Calendar.

### 6.5 Prefetching, so a tap is answered from cache
Three layers, from fastest to slowest:

| Layer | Trigger | Examples | Latency |
|---|---|---|---|
| **Warm-up** | Call connect | Linked event and its docs. Recent emails and threads with the attendees. Jira issues for the projects they're on. Top memories about them. **Prompt-cache pre-warm.** | Done in ~3 s |
| **Fast spotter** (no LLM) | Each final utterance | Regex for `ABC-123` (→ Jira get), URLs (→ fetch title), emails and names (→ people lookup), money and dates | Sub-second |
| **Semantic** | Each tick (§6.3 step 2) | "pricing doc for Acme", "last email from Dana about the renewal" | ≤ 1.5 s after the tick |

**Cache policy:**
- Entries are scored by recency of mention × source relevance.
- Each call keeps the top ~30 items.
- Only titles and ~300-char snippets are stored, which keeps the tap prompt small.

---

## 7. The tap path (the hot path)

Default: **any key infers what you want.** Certain keys bias the guess:

| Key | Meaning |
|---|---|
| `1` | Infer: answer whatever I most likely need right now |
| `2` | Recall: what was *just said* (numbers, names, dates) |
| `3` | Pull it up: the doc, email or ticket just referenced (link + gist) |
| `4` | Brief me: who I'm with and our history |
| `5` | Remember this (pin, §6.3). Replies "✓ saved" |
| `0` | Bookmark this moment for the summary |

```
dtmf(d) ─► snapshot (lock-free copy, <20 ms):
             last 60 s transcript incl. interim, linked event,
             top-K prefetch cache, top-K memories for current entities
        ─► ONE Claude call, structured output:
             { intent, sms_text (≤ 300 chars), url?, confidence, needs_lookup? }
        ─► if needs_lookup && elapsed < 2.5 s:
             one direct connector query (no tool loop) → one more call
        ─► Twilio SMS; long answers carry a signed link to /a/{id} with the full text
```

- **No agent loop on the hot path.** Each tool round trip through the model adds ~1–2 s, so the model gets prefetched context and answers in one shot. When it can't answer confidently, it says what it *would* look up, and **our code**, not a tool loop, runs that one query.
- **Debounce:** pressing a key twice within 1.5 s cancels the first request.
- Every tap, answer and latency breakdown is appended to `calls.doc.taps` for tuning.

---

## 8. Connectors: MCP as the one interface

```go
type Connector interface {
    Name() string
    Search(ctx context.Context, q Query) ([]Item, error)   // used by prefetch + needs_lookup
    Get(ctx context.Context, ref string) (Item, error)      // fast-spotter direct fetch
}
```

- **Default implementation: an MCP client** (official Go SDK, streamable HTTP) **called directly from our code**, not through the model's tool loop. Adding a source means adding config, which covers your "the list will grow" requirement.
  - **Google Workspace:** Google's official remote MCP servers (GA Nov 24, 2026), one per product: Gmail, Calendar, Drive, Docs and more. OAuth per user.
  - **Atlassian:** the official Rovo remote MCP server, for Jira and Confluence.
  - New sources are any remote MCP server: Slack, Notion, Linear and so on.
- **Native adapter escape hatch:** if a hot source measures too slow through MCP (§9), write a small native REST adapter behind the same interface, e.g. Calendar `events.list` or Jira `GET /issue/{key}`.
- **Keeping fresh without polling** (later): Gmail `users.watch` → Pub/Sub, and Calendar push channels.
- **Billing note:** Google begins usage-tier billing for the Gmail, Calendar and Drive APIs and its MCP servers on Apr 1, 2027.
- **Auth:** a one-time OAuth flow at `/connect/{provider}`. Tokens are kept in an encrypted `secrets.json`, not in the database.

---

## 9. Claude usage

| Job | When | Model / settings |
|---|---|---|
| Tap answer | On key press, **hot path** | `claude-opus-5-5`, `effort: "low"`, structured output via `output_config.format`, prompt cached |
| Extract (facts + entities + prefetch queries) | Every 10 s | `claude-opus-5-5`, `effort: "low"`, structured output |
| Reconcile memory ops | Every 10 s | `claude-opus-5-5`, `effort: "low"`, structured output |
| End-of-call consolidation + summary | Hang-up | `claude-opus-5-5`, `effort: "medium"` |

**Decisions for you, to be measured rather than assumed:**
- **Fast mode** (`speed: "fast"`): up to 2.5× faster output at 2× the price. A candidate for the tap call only.
- **Claude Haiku 5.5** (`claude-haiku-5-5`): the obvious candidate for the tap and extract calls if Opus at low effort misses the 4 s budget. That's a speed/quality trade-off for you to make once timings exist.

**Prompt caching:** tools and the system prompt are frozen, followed by stable per-call context (owner profile, linked event, attendee briefs), then a cache breakpoint. The volatile part (transcript window, prefetch hits, key) goes after it.
- At call connect, a pre-warm request (`max_tokens: 0`) pays the cache write **before** the first tap.
- Check `usage.cache_read_input_tokens` > 0 on every tap.

**Refusal handling:** check `stop_reason` on every response and enable server-side `fallbacks: "default"`. If a tap still fails, send "couldn't answer: <reason>" rather than nothing.

---

## 10. End of call
On `stop`, or the Twilio status callback:
1. A final extract and reconcile over the whole transcript at higher effort.
2. A summary: who, what was decided, numbers mentioned, what I owe and what's owed to me, plus bookmarks (`0`) and pins (`5`).
3. Send it by SMS with a link to the full page. Store it in `calls.doc.summary`.

No outbound actions: no emails sent, no tickets created.

---

## 11. Build order: measure the risky parts first
1. **Mic spike:** call a dumb number from your phone in a room, record, then transcribe with Deepgram. Compare the Voice Isolation, Standard and Wide Spectrum mic modes. *Go/no-go for the whole product.*
2. **Tap latency spike:**
   - DTMF → canned Claude call → SMS. Time each step.
   - Compare Opus 5.5 low effort, the same with fast mode, and Haiku 5.5, all with a warm cache.
   - Compare SMS vs WhatsApp delivery time.
3. Transcript ring, then the tap path with only the transcript as context.
4. Warm-up prefetch: Calendar link plus Gmail and Jira for the attendees.
5. The live memory loop: extract, reconcile, the in-RAM index and the two-table store.
6. Fast spotter and semantic prefetch. Embeddings last.
7. End-of-call summary.

## 12. Risks and open items
- **Phone call-mode audio processing and 8 kHz audio quality** limit how well far-field voices transcribe (see build-order step 1). Check whether Twilio's HD Audio (announced Nov 2026) applies to ordinary phone (PSTN) calls.
- **Consent:** CA, FL, IL, WA, PA, MA and others require all-party consent to record in-person conversations. The product must tell people they're being recorded, and the README should say so.
- **SMS registration lead time.** Toll-free or 10DLC approval takes days. Start now.
- Maximum length of a Twilio call held by a `<Connect><Stream>`. Check before relying on multi-hour sessions.
- Endpoints and quotas of the Google Workspace MCP servers. Docs differ on per-product hosts.
- Wrong speaker names from diarization on mixed 8 kHz audio. Names are best guesses, so answers must not depend on them.

## Sources
- [Twilio Media Streams](https://www.twilio.com/docs/voice/media-streams)
- [Media Streams WebSocket messages](https://www.twilio.com/docs/voice/media-streams/websocket-messages)
- [`<Connect><Stream>` DTMF GA](https://twilio.com/en-us/changelog/twilio-media-streams--connect--stream--dtmf-support-now-generall)
- [A2P 10DLC](https://www.twilio.com/docs/messaging/compliance/a2p-10dlc/direct-sole-proprietor-registration-overview)
- [Deepgram + Twilio](https://developers.deepgram.com/docs/twilio-and-deepgram-stt)
- [Deepgram changelog (`diarize` on streaming)](https://developers.deepgram.com/changelogs/voice-agent-changelog)
- [Mem0 paper](https://arxiv.org/abs/2504.19413v1)
- [Google Workspace MCP servers](https://developers.google.com/workspace/guides/configure-mcp-servers)
- [Workspace MCP GA (Nov 2026)](https://workspaceupdates.googleblog.com/2026/11/mcp-servers-cli-standardized-usage-tiers-now-available.html?hl=en)
- [Gmail push](https://developers.google.com/gmail/api/guides/push)
