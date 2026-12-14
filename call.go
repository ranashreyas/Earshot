package main

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
)

// Utt is one finalized utterance. N is its line number in transcript.jsonl.
type Utt struct {
	N       int     `json:"n"`
	Speaker int     `json:"spk"`
	Text    string  `json:"text"`
	T0      float64 `json:"t0"`
	T1      float64 `json:"t1"`
}

// CallDoc is calls.doc (see ARCHITECTURE.md §6.2).
type CallDoc struct {
	EndedAt   int64             `json:"ended_at,omitempty"`
	Event     *Event            `json:"event,omitempty"`
	Speakers  map[string]string `json:"speakers,omitempty"`
	Topic     string            `json:"topic,omitempty"`
	Taps      []TapLog          `json:"taps,omitempty"`
	Bookmarks []float64         `json:"bookmarks,omitempty"`
	Summary   string            `json:"summary,omitempty"`
}

type TapLog struct {
	T      float64          `json:"t"`
	Key    string           `json:"key"`
	Intent string           `json:"intent,omitempty"`
	SMS    string           `json:"sms,omitempty"`
	Full   string           `json:"full,omitempty"`
	MS     map[string]int64 `json:"ms,omitempty"`
}

// Item is a prefetched piece of context from a connector.
type Item struct {
	Source  string    `json:"source"`
	ID      string    `json:"id"`
	Title   string    `json:"title"`
	Snippet string    `json:"snippet"`
	URL     string    `json:"url,omitempty"`
	When    string    `json:"when,omitempty"`
	Score   float64   `json:"-"`
	At      time.Time `json:"-"`
}

type Call struct {
	app     *App
	ID      string
	Started time.Time
	ctx     context.Context
	cancel  context.CancelFunc

	audio chan []byte // μ-law frames for Deepgram

	mu         sync.Mutex
	utts       []Utt
	interim    string
	doc        CallDoc
	processed  int // utts[:processed] already went through the live memory loop
	prefetch   map[string]*Item
	eventCands []Event
	windowEmb  []float32
	pinOK      bool
	pinBuf     string
	tapCancel  context.CancelFunc
	lastTap    time.Time

	transcriptF *os.File
	audioF      *os.File
	endOnce     sync.Once
	done        chan struct{}
}

func (a *App) startCall(sid string) *Call {
	ctx, cancel := context.WithCancel(context.Background())
	dir := filepath.Join(a.cfg.DataDir, "calls", sid)
	os.MkdirAll(dir, 0o755)
	tf, _ := os.OpenFile(filepath.Join(dir, "transcript.jsonl"), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644)
	af, _ := os.OpenFile(filepath.Join(dir, "audio.ulaw"), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644)
	c := &Call{
		app: a, ID: sid, Started: time.Now(), ctx: ctx, cancel: cancel,
		audio:       make(chan []byte, 256),
		prefetch:    map[string]*Item{},
		doc:         CallDoc{Speakers: map[string]string{}},
		pinOK:       a.cfg.CallPIN == "",
		transcriptF: tf, audioF: af,
		done: make(chan struct{}),
	}
	a.mu.Lock()
	a.calls[sid] = c
	a.mu.Unlock()
	a.store.SaveCall(c.ID, c.Started, c.doc)

	go c.runDeepgram()
	go c.warmup()
	go c.liveLoop()
	return c
}

func (c *Call) elapsed() float64 { return time.Since(c.Started).Seconds() }

// Audio receives one decoded μ-law frame from Twilio.
func (c *Call) Audio(frame []byte) {
	if c.audioF != nil {
		c.audioF.Write(frame)
	}
	select {
	case c.audio <- frame:
	default: // Deepgram is behind; dropping a 20 ms frame beats blocking the Twilio reader
	}
}

// AddFinal appends finalized utterances (from Deepgram or /dev/say).
func (c *Call) AddFinal(us []Utt) {
	c.mu.Lock()
	for i := range us {
		us[i].N = len(c.utts)
		c.utts = append(c.utts, us[i])
		if c.transcriptF != nil {
			b, _ := json.Marshal(us[i])
			c.transcriptF.Write(append(b, '\n'))
		}
	}
	c.interim = ""
	c.mu.Unlock()
	for _, u := range us {
		log.Printf("[%s] %s: %s", short(c.ID), c.speakerName(u.Speaker), u.Text)
		go c.fastSpot(u.Text)
	}
}

func (c *Call) SetInterim(s string) {
	c.mu.Lock()
	c.interim = s
	c.mu.Unlock()
}

// speakerName returns the best known name for a diarized speaker number.
func (c *Call) speakerName(spk int) string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.speakerNameLocked(spk)
}

func (c *Call) speakerNameLocked(spk int) string {
	if n, ok := c.doc.Speakers[fmt.Sprint(spk)]; ok && n != "" {
		return n
	}
	return fmt.Sprintf("Speaker %d", spk)
}

// transcriptSince renders utterances with t1 >= since seconds, plus any
// interim words, as "[n] Name: text" lines.
func (c *Call) transcriptSince(since float64, withInterim bool) string {
	c.mu.Lock()
	defer c.mu.Unlock()
	var b strings.Builder
	for _, u := range c.utts {
		if u.T1 >= since {
			fmt.Fprintf(&b, "[%d] %s: %s\n", u.N, c.speakerNameLocked(u.Speaker), u.Text)
		}
	}
	if withInterim && c.interim != "" {
		fmt.Fprintf(&b, "[…] (still speaking): %s\n", c.interim)
	}
	return b.String()
}

// topPrefetch returns the best k prefetched items, most relevant first.
func (c *Call) topPrefetch(k int) []Item {
	c.mu.Lock()
	items := make([]Item, 0, len(c.prefetch))
	now := time.Now()
	for _, it := range c.prefetch {
		x := *it
		x.Score = it.Score * (1 / (1 + now.Sub(it.At).Minutes()/5)) // decay over ~5 min
		items = append(items, x)
	}
	c.mu.Unlock()
	sort.Slice(items, func(i, j int) bool { return items[i].Score > items[j].Score })
	if len(items) > k {
		items = items[:k]
	}
	return items
}

func (c *Call) addPrefetch(items []Item, score float64) {
	if len(items) == 0 {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	for i, it := range items {
		key := it.Source + ":" + it.ID
		s := score / float64(1+i/2)
		if old, ok := c.prefetch[key]; ok {
			old.Score += s * 0.5
			old.At = time.Now()
			continue
		}
		x := it
		x.Score, x.At = s, time.Now()
		c.prefetch[key] = &x
	}
	// keep the cache small: drop the weakest beyond 40
	if len(c.prefetch) > 40 {
		type kv struct {
			k string
			s float64
		}
		all := make([]kv, 0, len(c.prefetch))
		for k, v := range c.prefetch {
			all = append(all, kv{k, v.Score})
		}
		sort.Slice(all, func(i, j int) bool { return all[i].s < all[j].s })
		for _, x := range all[:len(all)-40] {
			delete(c.prefetch, x.k)
		}
	}
}

func (c *Call) eventID() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.doc.Event != nil {
		return c.doc.Event.ID
	}
	return ""
}

// End runs once: final memory pass, summary text, persist.
func (c *Call) End() {
	c.endOnce.Do(func() {
		log.Printf("[%s] call ended after %.0fs", short(c.ID), c.elapsed())
		close(c.done)
		c.cancel()
		ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
		defer cancel()
		c.liveTick(ctx, true)
		c.summarize(ctx)
		c.mu.Lock()
		c.doc.EndedAt = time.Now().Unix()
		doc := c.doc
		c.mu.Unlock()
		c.app.store.SaveCall(c.ID, c.Started, doc)
		if c.transcriptF != nil {
			c.transcriptF.Close()
		}
		if c.audioF != nil {
			c.audioF.Close()
		}
		c.app.mu.Lock()
		delete(c.app.calls, c.ID)
		c.app.mu.Unlock()
	})
}

func short(id string) string {
	if len(id) > 8 {
		return id[len(id)-6:]
	}
	return id
}
