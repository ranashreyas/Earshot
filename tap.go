package main

import (
	"context"
	"fmt"
	"log"
	"net/http"
	"strings"
	"time"

	"github.com/anthropics/anthropic-sdk-go/v2"
)

const tapSystem = `You are Earshot, a silent assistant listening to a live, in-person conversation through the owner's phone. The owner just pressed a key because they need something RIGHT NOW, discreetly, as a text message. Work out what they most likely need from the last minute of conversation, then answer it using the context provided (prefetched emails, docs, tickets, calendar, and the owner's memory).

Keys: 1 = infer what I need now; 2 = recall exactly what was just said (numbers, names, dates, terms); 3 = pull up the doc, email or ticket just referenced; 4 = brief me on who I'm with and our history; other = infer.

Rules:
- sms: the text itself. Lead with the answer. Plain text, no markdown, no preamble, at most 300 characters. Exact numbers, dates and names. It will be read at a glance mid-conversation.
- If a source supports the answer, put its link in url (else empty).
- If the context lacks what's needed and one search would find it, set lookup_source and lookup_query (else "none" and ""). Still give your best partial sms.
- Never invent facts. If you can't tell, say what you'd need in a few words.
- full: optional longer version (under 1500 characters) when the sms had to leave out something useful; else empty.`

var tapSchema = obj(map[string]any{
	"intent":        enum("infer", "recall", "lookup", "brief", "other"),
	"sms":           str(),
	"full":          str(),
	"url":           str(),
	"confidence":    num(),
	"lookup_source": enum(append([]string{"none"}, sourceNames...)...),
	"lookup_query":  str(),
})

type tapReply struct {
	Intent       string  `json:"intent"`
	SMS          string  `json:"sms"`
	Full         string  `json:"full"`
	URL          string  `json:"url"`
	Confidence   float64 `json:"confidence"`
	LookupSource string  `json:"lookup_source"`
	LookupQuery  string  `json:"lookup_query"`
}

// Digit handles one keypad press from the Media Stream.
func (c *Call) Digit(d string) {
	c.mu.Lock()
	if !c.pinOK {
		c.pinBuf += d
		ok := strings.HasSuffix(c.pinBuf, c.app.cfg.CallPIN)
		c.pinOK = ok
		c.mu.Unlock()
		if ok {
			log.Printf("[%s] PIN accepted", short(c.ID))
		}
		return
	}
	t := c.elapsed()
	switch d {
	case "0":
		c.doc.Bookmarks = append(c.doc.Bookmarks, t)
		c.mu.Unlock()
		log.Printf("[%s] bookmark at %.0fs", short(c.ID), t)
		return
	case "5":
		c.mu.Unlock()
		go c.pin()
		return
	}
	// debounce: a new key within 1.5 s replaces the previous request
	if c.tapCancel != nil && time.Since(c.lastTap) < 1500*time.Millisecond {
		c.tapCancel()
	}
	ctx, cancel := context.WithTimeout(c.ctx, 20*time.Second)
	c.tapCancel, c.lastTap = cancel, time.Now()
	c.mu.Unlock()
	go func() {
		defer cancel()
		c.tap(ctx, d, t)
	}()
}

// tap is the hot path: snapshot -> one model call -> (optional one lookup
// + one more call) -> text. No agent loop.
func (c *Call) tap(ctx context.Context, key string, t float64) {
	t0 := time.Now()
	ms := map[string]int64{}
	vol := c.tapContext(key, nil)
	ms["context"] = time.Since(t0).Milliseconds()

	var r tapReply
	u, err := c.app.llm.JSON(ctx, Req{
		System: tapSystem, Stable: c.stableContext(), Volatile: vol, Schema: tapSchema,
		Effort: anthropic.BetaOutputConfigEffortLow, Fast: c.app.cfg.TapFast, MaxTokens: 4000,
	}, &r)
	ms["model"] = u.Took.Milliseconds()
	if err != nil {
		if ctx.Err() != nil {
			return // replaced by a newer key press
		}
		log.Printf("[%s] tap %s: %v", short(c.ID), key, err)
		// degrade gracefully: the last thing said is still useful
		msg := "Earshot couldn't answer just now."
		if last := c.lastLines(2); last != "" {
			msg += " Last said:\n" + truncate(last, 280)
		}
		c.app.notify.Send(context.Background(), msg)
		return
	}
	if r.LookupSource != "" && r.LookupSource != "none" && r.LookupQuery != "" && time.Since(t0) < 2500*time.Millisecond {
		lt := time.Now()
		lctx, cancel := context.WithTimeout(ctx, 1500*time.Millisecond)
		items, lerr := c.app.conns.Search(lctx, r.LookupSource, r.LookupQuery)
		cancel()
		ms["lookup"] = time.Since(lt).Milliseconds()
		if lerr == nil && len(items) > 0 {
			c.addPrefetch(items, 1.5)
			var r2 tapReply
			u2, err := c.app.llm.JSON(ctx, Req{
				System: tapSystem, Stable: c.stableContext(), Volatile: c.tapContext(key, items), Schema: tapSchema,
				Effort: anthropic.BetaOutputConfigEffortLow, Fast: c.app.cfg.TapFast, MaxTokens: 4000,
			}, &r2)
			ms["model2"] = u2.Took.Milliseconds()
			if err == nil {
				r = r2
			}
		}
	}
	if ctx.Err() != nil {
		return
	}
	body := strings.TrimSpace(r.SMS)
	if r.URL != "" {
		body += "\n" + r.URL
	}
	n := c.logTap(TapLog{T: t, Key: key, Intent: r.Intent, SMS: r.SMS, Full: r.Full, MS: ms})
	if strings.TrimSpace(r.Full) != "" {
		body += "\nMore: " + c.app.cfg.PublicURL + "/a/" + c.answerToken(n)
	}
	st := time.Now()
	if err := c.app.notify.Send(ctx, body); err != nil {
		log.Printf("[%s] send: %v", short(c.ID), err)
	}
	ms["send"] = time.Since(st).Milliseconds()
	log.Printf("[%s] tap %s → %s in %dms %v (cache read %d)", short(c.ID), key, r.Intent, time.Since(t0).Milliseconds(), ms, u.CacheRead)
}

// tapContext assembles the volatile part of the tap prompt from RAM only.
func (c *Call) tapContext(key string, extra []Item) string {
	var b strings.Builder
	fmt.Fprintf(&b, "KEY PRESSED: %s\n\nLAST ~90 SECONDS OF CONVERSATION:\n", key)
	since := c.elapsed() - 90
	b.WriteString(c.transcriptSince(since, true))

	items := append(extra, c.topPrefetch(12)...)
	if len(items) > 0 {
		b.WriteString("\nPREFETCHED CONTEXT:\n")
		for _, it := range items {
			fmt.Fprintf(&b, "- [%s] %s", it.Source, it.Title)
			if it.When != "" {
				fmt.Fprintf(&b, " (%s)", it.When)
			}
			if it.Snippet != "" {
				fmt.Fprintf(&b, ": %s", truncate(it.Snippet, 300))
			}
			if it.URL != "" {
				fmt.Fprintf(&b, " <%s>", it.URL)
			}
			b.WriteString("\n")
		}
	}

	recent := c.transcriptSince(c.elapsed()-45, true)
	c.mu.Lock()
	emb := c.windowEmb
	var ents []string
	for _, v := range c.doc.Speakers {
		if v != "me" {
			ents = append(ents, v)
		}
	}
	if c.doc.Event != nil {
		ents = append(ents, c.doc.Event.Title)
	}
	c.mu.Unlock()
	if mems := c.app.store.Search(recent, ents, emb, 10); len(mems) > 0 {
		b.WriteString("\nOWNER'S MEMORY:\n")
		for _, m := range mems {
			fmt.Fprintf(&b, "- (%s) %s\n", m.Doc.Kind, m.Text)
		}
	}
	return b.String()
}

func (c *Call) logTap(t TapLog) int {
	c.mu.Lock()
	c.doc.Taps = append(c.doc.Taps, t)
	n := len(c.doc.Taps) - 1
	doc := c.doc
	c.mu.Unlock()
	c.app.store.SaveCall(c.ID, c.Started, doc)
	return n
}

// pin saves the last couple of utterances verbatim as a pinned memory (key 5).
func (c *Call) pin() {
	text := c.lastLines(2)
	if text == "" {
		c.app.notify.Send(context.Background(), "Earshot: nothing to save yet")
		return
	}
	c.applyOps([]MemOp{{Op: "ADD", Text: "Pinned: " + text, Kind: "fact", Conf: 1, Pinned: true}})
	c.app.notify.Send(context.Background(), "✓ saved: "+truncate(text, 200))
}

// lastLines returns the last n finalized utterances (from the last 30 s) as
// "Name: text" lines.
func (c *Call) lastLines(n int) string {
	c.mu.Lock()
	defer c.mu.Unlock()
	cut := c.elapsed() - 30
	var lines []string
	for i := len(c.utts) - 1; i >= 0 && len(lines) < n; i-- {
		u := c.utts[i]
		if u.T1 < cut {
			break
		}
		lines = append([]string{c.speakerNameLocked(u.Speaker) + ": " + u.Text}, lines...)
	}
	return strings.Join(lines, "\n")
}

// ---- long-answer links ----

func (c *Call) answerToken(n int) string {
	id := fmt.Sprintf("%s.%d", c.ID, n)
	return id + "." + c.app.sign("a:"+id)
}

func (a *App) handleAnswer(w http.ResponseWriter, r *http.Request) {
	tok := r.PathValue("token")
	i := strings.LastIndex(tok, ".")
	if i < 0 || !a.verify("a:"+tok[:i], tok[i+1:]) {
		http.NotFound(w, r)
		return
	}
	id := tok[:i]
	j := strings.LastIndex(id, ".")
	callID, nStr := id[:j], id[j+1:]
	var n int
	fmt.Sscan(nStr, &n)
	var doc CallDoc
	a.mu.Lock()
	if c := a.calls[callID]; c != nil {
		c.mu.Lock()
		doc = c.doc
		c.mu.Unlock()
	}
	a.mu.Unlock()
	if doc.Taps == nil {
		doc, _ = a.store.LoadCall(callID)
	}
	if n < 0 || n >= len(doc.Taps) {
		http.NotFound(w, r)
		return
	}
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	fmt.Fprintf(w, "%s\n\n%s\n", doc.Taps[n].SMS, doc.Taps[n].Full)
}

func (a *App) handleDevMemories(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	for _, m := range a.store.All() {
		fmt.Fprintf(w, "#%d [%s] %s  %s\n", m.ID, m.Doc.Kind, m.Text, mustJSON(m.Doc.Entities))
	}
}
