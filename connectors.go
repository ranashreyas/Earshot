package main

import (
	"context"
	"fmt"
	"log"
	"regexp"
	"strings"
	"sync"
	"time"
)

var sourceNames = []string{"gmail", "drive", "calendar", "jira", "confluence"}

// Event is a calendar event (snapshot stored on calls.doc.event).
type Event struct {
	ID          string    `json:"gcal_id"`
	Title       string    `json:"title"`
	Start       time.Time `json:"start"`
	End         time.Time `json:"end"`
	Attendees   []string  `json:"attendees,omitempty"`
	Description string    `json:"description,omitempty"`
	URL         string    `json:"url,omitempty"`
	Score       float64   `json:"score,omitempty"`
}

// Connectors routes searches to whichever sources are configured.
type Connectors struct {
	google    *Google
	atlassian *Atlassian
}

func NewConnectors(cfg Config, s *Secrets) *Connectors {
	c := &Connectors{}
	if cfg.GoogleClientID != "" && cfg.GoogleClientSecret != "" {
		c.google = NewGoogle(cfg, s)
	}
	if cfg.AtlassianSite != "" && cfg.AtlassianEmail != "" && cfg.AtlassianToken != "" {
		c.atlassian = NewAtlassian(cfg)
	}
	return c
}

func (cs *Connectors) Search(ctx context.Context, source, q string) ([]Item, error) {
	switch source {
	case "gmail", "drive", "calendar":
		if cs.google == nil || !cs.google.Ready() {
			return nil, fmt.Errorf("google not connected")
		}
		switch source {
		case "gmail":
			return cs.google.SearchMail(ctx, q, 4)
		case "drive":
			return cs.google.SearchDrive(ctx, q, 4)
		default:
			return cs.google.SearchCalendar(ctx, q, 4)
		}
	case "jira", "confluence":
		if cs.atlassian == nil {
			return nil, fmt.Errorf("atlassian not configured")
		}
		if source == "jira" {
			return cs.atlassian.SearchJira(ctx, q, 4)
		}
		return cs.atlassian.SearchConfluence(ctx, q, 4)
	}
	return nil, fmt.Errorf("unknown source %q", source)
}

// ---- warm-up at call connect (ARCHITECTURE.md §6.5) ----

func (c *Call) warmup() {
	ctx, cancel := context.WithTimeout(c.ctx, 8*time.Second)
	defer cancel()
	t0 := time.Now()
	g := c.app.conns.google
	if g != nil && g.Ready() {
		evs, err := g.EventsAround(ctx, c.Started, 30*time.Minute)
		if err != nil {
			log.Printf("[%s] warmup calendar: %v", short(c.ID), err)
		}
		c.mu.Lock()
		c.eventCands = evs
		c.mu.Unlock()
		c.updateEventLink(nil)
	}
	// prefetch around the (tentative) event and its people
	c.mu.Lock()
	var ev *Event
	if c.doc.Event != nil {
		e := *c.doc.Event
		ev = &e
	} else if len(c.eventCands) > 0 {
		e := c.eventCands[0]
		ev = &e
	}
	c.mu.Unlock()
	var wg sync.WaitGroup
	if ev != nil {
		for _, a := range ev.Attendees {
			email := extractEmail(a)
			if email == "" || g == nil {
				continue
			}
			wg.Add(1)
			go func() {
				defer wg.Done()
				items, err := g.SearchMail(ctx, fmt.Sprintf("(from:%s OR to:%s) newer_than:60d", email, email), 3)
				if err == nil {
					c.addPrefetch(items, 0.8)
				}
			}()
		}
		for _, src := range []string{"drive", "jira", "confluence"} {
			wg.Add(1)
			go func() {
				defer wg.Done()
				if items, err := c.app.conns.Search(ctx, src, ev.Title); err == nil {
					c.addPrefetch(items, 0.7)
				}
			}()
		}
	}
	wg.Wait()
	n := len(c.topPrefetch(100))
	log.Printf("[%s] warm-up done in %dms: event=%v prefetched=%d", short(c.ID), time.Since(t0).Milliseconds(), ev != nil, n)

	// pay the prompt-cache write before the first tap
	c.app.llm.Prewarm(ctx, tapSystem, c.stableContext(), tapSchema)
}

// ---- fast spotter: no LLM, runs on every final utterance ----

var (
	reJira  = regexp.MustCompile(`\b[A-Z][A-Z0-9]{1,9}-\d{1,6}\b`)
	reEmail = regexp.MustCompile(`[\w.+-]+@[\w-]+\.[\w.]+`)
	reURL   = regexp.MustCompile(`https?://\S+`)
)

func (c *Call) fastSpot(text string) {
	ctx, cancel := context.WithTimeout(c.ctx, 3*time.Second)
	defer cancel()
	if at := c.app.conns.atlassian; at != nil {
		for _, key := range uniq(reJira.FindAllString(strings.ToUpper(text), 3)) {
			if it, err := at.GetIssue(ctx, key); err == nil {
				c.addPrefetch([]Item{it}, 2.0)
			}
		}
	}
	if g := c.app.conns.google; g != nil && g.Ready() {
		for _, e := range uniq(reEmail.FindAllString(text, 2)) {
			if items, err := g.SearchMail(ctx, "from:"+e+" OR to:"+e, 3); err == nil {
				c.addPrefetch(items, 1.2)
			}
		}
	}
	for _, u := range reURL.FindAllString(text, 2) {
		c.addPrefetch([]Item{{Source: "link", ID: u, Title: u, URL: u}}, 1.0)
	}
}

// runPrefetch executes the extractor's queries in parallel (1.5 s cap each)
// and also looks up spoken entities in memory-free sources.
func (c *Call) runPrefetch(qs []struct {
	Source string `json:"source"`
	Query  string `json:"query"`
}, _ []string) {
	if len(qs) == 0 {
		return
	}
	var wg sync.WaitGroup
	for _, q := range qs {
		wg.Add(1)
		go func() {
			defer wg.Done()
			ctx, cancel := context.WithTimeout(c.ctx, 1500*time.Millisecond)
			defer cancel()
			items, err := c.app.conns.Search(ctx, q.Source, q.Query)
			if err != nil {
				return
			}
			c.addPrefetch(items, 1.0)
		}()
	}
	wg.Wait()
}

// updateEventLink scores candidate events by time overlap plus transcript
// evidence, and links the call when one clearly leads (§6.4).
func (c *Call) updateEventLink(entities []string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if len(c.eventCands) == 0 {
		return
	}
	var text strings.Builder
	for _, u := range c.utts {
		text.WriteString(strings.ToLower(u.Text))
		text.WriteString(" ")
	}
	for _, e := range entities {
		text.WriteString(strings.ToLower(e))
		text.WriteString(" ")
	}
	t := text.String()
	best, second := -1.0, -1.0
	bi := -1
	for i := range c.eventCands {
		e := &c.eventCands[i]
		s := 0.0
		switch {
		case !c.Started.Before(e.Start.Add(-10*time.Minute)) && !c.Started.After(e.End.Add(10*time.Minute)):
			s = 0.6
		default:
			gap := minDur(absDur(c.Started.Sub(e.Start)), absDur(c.Started.Sub(e.End)))
			s = 0.6 / (1 + gap.Minutes()/10)
		}
		for _, a := range e.Attendees {
			name := strings.ToLower(strings.Split(strings.TrimSpace(strings.Split(a, "<")[0]), " ")[0])
			if len(name) > 2 && strings.Contains(t, name) {
				s += 0.15
			}
		}
		for w := range termFreq(e.Title) {
			if len(w) > 3 && strings.Contains(t, w) {
				s += 0.1
			}
		}
		e.Score = s
		if s > best {
			second, best, bi = best, s, i
		} else if s > second {
			second = s
		}
	}
	if bi < 0 || best < 0.6 || best-second < 0.15 {
		return
	}
	e := c.eventCands[bi]
	if c.doc.Event == nil || c.doc.Event.ID != e.ID {
		c.doc.Event = &e
		log.Printf("[%s] linked to event %q (score %.2f)", short(c.ID), e.Title, best)
		go c.app.store.LinkEvent(c.ID, e.ID)
	}
}

func extractEmail(s string) string { return reEmail.FindString(s) }

func uniq(xs []string) []string {
	seen := map[string]bool{}
	var out []string
	for _, x := range xs {
		if !seen[x] {
			seen[x] = true
			out = append(out, x)
		}
	}
	return out
}

func absDur(d time.Duration) time.Duration {
	if d < 0 {
		return -d
	}
	return d
}

func minDur(a, b time.Duration) time.Duration {
	if a < b {
		return a
	}
	return b
}
