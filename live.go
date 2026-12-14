package main

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"strings"
	"sync"
	"time"

	"github.com/anthropics/anthropic-sdk-go/v2"
)

const tickEvery = 10 * time.Second

var memKinds = []string{"fact", "preference", "commitment", "decision", "number", "person_attr", "todo_for_me", "person", "project", "org", "ticket"}

const extractSystem = `You maintain the long-term memory of one person ("me", the owner) from a live, silently recorded conversation. The transcript comes from a phone lying on a table, so it has diarization and recognition errors.

From the NEW lines only (older lines are context), extract:
- facts: durable, specific information worth remembering later: decisions, commitments (who owes what by when), numbers, dates, prices, names and roles, preferences, plans, todo items for me. One self-contained sentence each, with names resolved ("Dana will send the Acme pricing by Friday", not "she'll send it"). Skip small talk, filler, and anything not useful a week from now. If the owner dictates something to remember, always extract it.
  For a new person, project, org or ticket worth tracking, add a fact of that kind whose text is "Name — short description".
  src: the [n] line numbers the fact came from.
- entities: people, projects, orgs, tickets, docs mentioned.
- prefetch: up to 4 search queries that would fetch context the owner may need in the next minute (an email thread, a doc, a ticket, a calendar event). Short keyword queries in the source's own search syntax. Empty if nothing is worth fetching.
- speakers: map diarized speaker numbers to names only when the transcript makes it clear (someone addressed by name, or introducing themselves). Speaker of the owner is "me".
- topic: a few words for what the conversation is about right now.
Return empty arrays when nothing qualifies. Never invent facts.`

const reconcileSystem = `You decide how new facts change a person's memory store. For each new fact (by index) you see the most similar existing memories (by id). Choose one op per fact:
- ADD: new information not already stored.
- UPDATE: refines, corrects or supersedes an existing memory; give memory_id and the full merged text.
- DELETE: the fact shows an existing memory is no longer true and nothing replaces it; give memory_id.
- NOOP: already stored, or not worth keeping.
Prefer UPDATE over ADD when a memory is about the same thing. For memory_id with ADD or NOOP use 0. text is the final memory text (empty for DELETE and NOOP).`

var extractSchema = obj(map[string]any{
	"facts": arr(obj(map[string]any{
		"text": str(), "kind": enum(memKinds...), "entities": arr(str()), "src": arr(integer()), "confidence": num(),
	})),
	"entities": arr(obj(map[string]any{"name": str(), "kind": enum("person", "project", "org", "ticket", "doc", "other")})),
	"prefetch": arr(obj(map[string]any{"source": enum(sourceNames...), "query": str()})),
	"speakers": arr(obj(map[string]any{"speaker": integer(), "name": str()})),
	"topic":    str(),
})

var reconcileSchema = obj(map[string]any{
	"ops": arr(obj(map[string]any{
		"fact_index": integer(), "op": enum("ADD", "UPDATE", "DELETE", "NOOP"), "memory_id": integer(), "text": str(),
	})),
})

type extracted struct {
	Facts []struct {
		Text       string   `json:"text"`
		Kind       string   `json:"kind"`
		Entities   []string `json:"entities"`
		Src        []int    `json:"src"`
		Confidence float64  `json:"confidence"`
	} `json:"facts"`
	Entities []struct {
		Name string `json:"name"`
		Kind string `json:"kind"`
	} `json:"entities"`
	Prefetch []struct {
		Source string `json:"source"`
		Query  string `json:"query"`
	} `json:"prefetch"`
	Speakers []struct {
		Speaker int    `json:"speaker"`
		Name    string `json:"name"`
	} `json:"speakers"`
	Topic string `json:"topic"`
}

// liveLoop runs the memory/prefetch tick every 10 s while the call is up.
func (c *Call) liveLoop() {
	t := time.NewTicker(tickEvery)
	defer t.Stop()
	for {
		select {
		case <-c.done:
			return
		case <-t.C:
			ctx, cancel := context.WithTimeout(context.Background(), 40*time.Second)
			c.liveTick(ctx, false)
			cancel()
		}
	}
}

var tickMu sync.Map // per-call guard so ticks never overlap

// liveTick: extract -> (prefetch ∥ candidates) -> reconcile -> apply.
func (c *Call) liveTick(ctx context.Context, final bool) {
	lock, _ := tickMu.LoadOrStore(c.ID, &sync.Mutex{})
	mu := lock.(*sync.Mutex)
	if !mu.TryLock() {
		if !final {
			return // previous tick still running; its window will grow
		}
		mu.Lock()
	}
	defer mu.Unlock()

	c.mu.Lock()
	from, to := c.processed, len(c.utts)
	var since float64
	if from < to {
		since = c.utts[from].T0 - 60
	}
	c.mu.Unlock()
	if from == to {
		return
	}
	window := c.transcriptSince(since, false)
	newLines := fmt.Sprintf("NEW lines are [%d] and later.", from)

	var ex extracted
	u, err := c.app.llm.JSON(ctx, Req{
		System: extractSystem, Stable: c.stableContext(),
		Volatile: "Transcript:\n" + window + "\n" + newLines,
		Schema:   extractSchema, Effort: anthropic.BetaOutputConfigEffortLow, MaxTokens: 8000,
	}, &ex)
	if err != nil {
		log.Printf("[%s] extract: %v", short(c.ID), err)
		return
	}
	c.mu.Lock()
	c.processed = to
	for _, s := range ex.Speakers {
		if s.Name != "" {
			c.doc.Speakers[fmt.Sprint(s.Speaker)] = s.Name
		}
	}
	if ex.Topic != "" {
		c.doc.Topic = ex.Topic
	}
	c.mu.Unlock()
	log.Printf("[%s] tick: %d facts, %d prefetch, topic=%q (%s, cache %d)", short(c.ID), len(ex.Facts), len(ex.Prefetch), ex.Topic, u.Took.Round(time.Millisecond), u.CacheRead)

	var ents []string
	for _, e := range ex.Entities {
		ents = append(ents, e.Name)
	}
	// prefetch runs in parallel with reconcile; nothing waits on it
	go c.runPrefetch(ex.Prefetch, ents)
	go c.updateEventLink(ents)
	go c.embedWindow(window)

	if len(ex.Facts) == 0 {
		return
	}
	// candidates for each fact (in RAM)
	var b strings.Builder
	for i, f := range ex.Facts {
		fmt.Fprintf(&b, "NEW FACT %d (%s): %s\n", i, f.Kind, f.Text)
		for _, m := range c.app.store.Search(f.Text, f.Entities, nil, 5) {
			fmt.Fprintf(&b, "   existing id=%d (%s): %s\n", m.ID, m.Doc.Kind, m.Text)
		}
	}
	var rec struct {
		Ops []struct {
			FactIndex int    `json:"fact_index"`
			Op        string `json:"op"`
			MemoryID  int64  `json:"memory_id"`
			Text      string `json:"text"`
		} `json:"ops"`
	}
	if _, err := c.app.llm.JSON(ctx, Req{
		System: reconcileSystem, Volatile: b.String(), Schema: reconcileSchema,
		Effort: anthropic.BetaOutputConfigEffortLow, MaxTokens: 6000,
	}, &rec); err != nil {
		log.Printf("[%s] reconcile: %v", short(c.ID), err)
		return
	}
	var ops []MemOp
	for _, r := range rec.Ops {
		if r.FactIndex < 0 || r.FactIndex >= len(ex.Facts) || r.Op == "NOOP" {
			continue
		}
		f := ex.Facts[r.FactIndex]
		text := r.Text
		if text == "" {
			text = f.Text
		}
		src := make([][2]any, 0, len(f.Src))
		for _, n := range f.Src {
			src = append(src, [2]any{c.ID, n})
		}
		conf := f.Confidence
		if conf <= 0 {
			conf = 0.7
		}
		ops = append(ops, MemOp{Op: r.Op, ID: r.MemoryID, Text: text, Kind: f.Kind, Conf: conf, Entities: f.Entities, Src: src})
	}
	c.applyOps(ops)
}

func (c *Call) applyOps(ops []MemOp) {
	touched, err := c.app.store.Apply(ops, c.ID, c.eventID())
	if err != nil {
		log.Printf("[%s] apply: %v", short(c.ID), err)
		return
	}
	for i, m := range touched {
		op := ops[min(i, len(ops)-1)].Op
		log.Printf("[%s] memory %s #%d: %s", short(c.ID), op, m.ID, m.Text)
	}
	go c.app.embedMemories(touched)
}

func (a *App) embedMemories(ms []*Memory) {
	var texts []string
	var ids []int64
	for _, m := range ms {
		if m.live() {
			texts, ids = append(texts, m.Text), append(ids, m.ID)
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	embs, err := a.llm.Embed(ctx, texts, "document")
	if err != nil {
		log.Printf("embed: %v", err)
		return
	}
	for i, e := range embs {
		if e != nil {
			a.store.SetEmbedding(ids[i], e)
		}
	}
}

// embedWindow keeps an embedding of the recent conversation for tap-time
// retrieval, so the tap path never waits on an embedding call.
func (c *Call) embedWindow(window string) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	embs, err := c.app.llm.Embed(ctx, []string{window}, "query")
	if err != nil || len(embs) == 0 {
		return
	}
	c.mu.Lock()
	c.windowEmb = embs[0]
	c.mu.Unlock()
}

// stableContext is the cached per-call prefix: who I am, linked event,
// speaker names. It changes rarely (when the event link or names change).
func (c *Call) stableContext() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	var b strings.Builder
	fmt.Fprintf(&b, "Call started %s.\n", c.Started.Format("Mon Jan 2 2006 15:04 MST"))
	if e := c.doc.Event; e != nil {
		fmt.Fprintf(&b, "Likely calendar event: %q, %s–%s, attendees: %s.\n", e.Title,
			e.Start.Format("15:04"), e.End.Format("15:04"), strings.Join(e.Attendees, ", "))
		if e.Description != "" {
			fmt.Fprintf(&b, "Event description: %s\n", truncate(e.Description, 600))
		}
	}
	if len(c.doc.Speakers) > 0 {
		b.WriteString("Known speakers: ")
		for k, v := range c.doc.Speakers {
			fmt.Fprintf(&b, "Speaker %s = %s; ", k, v)
		}
		b.WriteString("\n")
	}
	return b.String()
}

// summarize writes the end-of-call summary and texts it.
func (c *Call) summarize(ctx context.Context) {
	c.mu.Lock()
	n := len(c.utts)
	marks := append([]float64{}, c.doc.Bookmarks...)
	c.mu.Unlock()
	if n == 0 {
		return
	}
	transcript := c.transcriptSince(0, false)
	if len(transcript) > 120000 {
		transcript = transcript[len(transcript)-120000:]
	}
	var out struct {
		Summary string `json:"summary"`
	}
	vol := "Full transcript:\n" + transcript
	if len(marks) > 0 {
		vol += fmt.Sprintf("\nThe owner bookmarked moments at these call offsets (seconds): %v. Call them out.", marks)
	}
	_, err := c.app.llm.JSON(ctx, Req{
		System: `Write the post-call text message for the owner of this silently recorded conversation. Plain text, no markdown, under 900 characters. Lines: who it was with and the topic; decisions; numbers and dates mentioned; what I owe others; what others owe me; bookmarked moments. Omit empty sections. Be specific.`,
		Stable: c.stableContext(), Volatile: vol,
		Schema: obj(map[string]any{"summary": str()}), Effort: anthropic.BetaOutputConfigEffortMedium, MaxTokens: 8000,
	}, &out)
	if err != nil {
		log.Printf("[%s] summary: %v", short(c.ID), err)
		return
	}
	c.mu.Lock()
	c.doc.Summary = out.Summary
	c.mu.Unlock()
	if err := c.app.notify.Send(ctx, "Earshot summary\n"+out.Summary); err != nil {
		log.Printf("[%s] send summary: %v", short(c.ID), err)
	}
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "…"
}

func mustJSON(v any) string {
	b, _ := json.Marshal(v)
	return string(b)
}
