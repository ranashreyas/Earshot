package main

import (
	"database/sql"
	"encoding/binary"
	"encoding/json"
	"log"
	"math"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode"

	_ "modernc.org/sqlite"
)

// MemDoc is memories.doc (see ARCHITECTURE.md §6.2).
type MemDoc struct {
	Kind      string     `json:"kind"`
	Conf      float64    `json:"conf"`
	Entities  []string   `json:"entities,omitempty"`
	Aliases   []string   `json:"aliases,omitempty"`
	CallID    string     `json:"call_id,omitempty"`
	EventID   string     `json:"event_id,omitempty"`
	Src       [][2]any   `json:"src,omitempty"` // [call_id, line_no]
	ValidFrom int64      `json:"valid_from"`
	ValidTo   *int64     `json:"valid_to"`
	Pinned    bool       `json:"pinned,omitempty"`
	History   []MemEvent `json:"history,omitempty"`
}

type MemEvent struct {
	Op     string `json:"op"`
	At     int64  `json:"at"`
	CallID string `json:"call_id,omitempty"`
	Before string `json:"before,omitempty"`
}

type Memory struct {
	ID   int64
	Text string
	Emb  []float32
	Doc  MemDoc

	tf  map[string]int // term frequencies for keyword scoring
	len int
}

func (m *Memory) live() bool { return m.Doc.ValidTo == nil }

// Store keeps every memory in RAM; SQLite is write-through persistence only.
type Store struct {
	db  *sql.DB
	cfg Config

	mu    sync.RWMutex
	mems  map[int64]*Memory
	df    map[string]int     // document frequency over live memories
	byEnt map[string][]int64 // lowercased entity name/alias -> memory ids
	total int                // sum of live memory lengths
}

const schema = `
CREATE TABLE IF NOT EXISTS calls (
  id         TEXT PRIMARY KEY,
  started_at INTEGER NOT NULL,
  doc        TEXT NOT NULL
);
CREATE TABLE IF NOT EXISTS memories (
  id   INTEGER PRIMARY KEY,
  text TEXT NOT NULL,
  emb  BLOB,
  doc  TEXT NOT NULL
);`

func OpenStore(path string, cfg Config) (*Store, error) {
	db, err := sql.Open("sqlite", "file:"+path+"?_pragma=journal_mode(WAL)&_pragma=synchronous(NORMAL)&_pragma=busy_timeout(5000)")
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1) // single writer; reads come from RAM
	if _, err := db.Exec(schema); err != nil {
		return nil, err
	}
	s := &Store{db: db, cfg: cfg, mems: map[int64]*Memory{}}
	rows, err := db.Query(`SELECT id, text, emb, doc FROM memories`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var m Memory
		var emb []byte
		var doc string
		if err := rows.Scan(&m.ID, &m.Text, &emb, &doc); err != nil {
			return nil, err
		}
		json.Unmarshal([]byte(doc), &m.Doc)
		m.Emb = decodeEmb(emb)
		s.mems[m.ID] = &m
	}
	s.reindex()
	return s, rows.Err()
}

func (s *Store) Close() { s.db.Close() }

func (s *Store) Count() int {
	s.mu.RLock()
	defer s.mu.RUnlock()
	n := 0
	for _, m := range s.mems {
		if m.live() {
			n++
		}
	}
	return n
}

// reindex rebuilds keyword and entity indexes. Caller holds no lock or the write lock.
func (s *Store) reindex() {
	s.df, s.byEnt, s.total = map[string]int{}, map[string][]int64{}, 0
	for _, m := range s.mems {
		m.tf = termFreq(m.Text + " " + strings.Join(m.Doc.Entities, " "))
		m.len = 0
		for _, n := range m.tf {
			m.len += n
		}
		if !m.live() {
			continue
		}
		s.total += m.len
		for t := range m.tf {
			s.df[t]++
		}
		for _, e := range append(append([]string{}, m.Doc.Entities...), m.Doc.Aliases...) {
			k := strings.ToLower(strings.TrimSpace(e))
			if k != "" {
				s.byEnt[k] = append(s.byEnt[k], m.ID)
			}
		}
		if isEntityKind(m.Doc.Kind) {
			// an entity memory is also reachable by its own name (text up to " — ")
			name, _, _ := strings.Cut(m.Text, " — ")
			k := strings.ToLower(strings.TrimSpace(name))
			s.byEnt[k] = append(s.byEnt[k], m.ID)
		}
	}
}

func isEntityKind(k string) bool {
	return k == "person" || k == "project" || k == "org" || k == "ticket"
}

type Scored struct {
	*Memory
	Score float64
}

// Search ranks live memories: 0.45 cosine + 0.35 keyword + 0.20 entity overlap.
// Memories without an embedding yet are scored on keyword and entity only.
func (s *Store) Search(query string, entities []string, qEmb []float32, k int) []Scored {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if len(s.mems) == 0 {
		return nil
	}
	qt := termFreq(query)
	nLive := 0
	for _, m := range s.mems {
		if m.live() {
			nLive++
		}
	}
	avg := float64(s.total) / math.Max(1, float64(nLive))
	entHit := map[int64]float64{}
	for _, e := range entities {
		for _, id := range s.byEnt[strings.ToLower(strings.TrimSpace(e))] {
			entHit[id]++
		}
	}
	var maxKW float64
	kw := map[int64]float64{}
	for id, m := range s.mems {
		if !m.live() {
			continue
		}
		var sc float64
		for t := range qt {
			tf := float64(m.tf[t])
			if tf == 0 {
				continue
			}
			idf := math.Log(1 + (float64(nLive)-float64(s.df[t])+0.5)/(float64(s.df[t])+0.5))
			sc += idf * tf * 2.2 / (tf + 1.2*(0.25+0.75*float64(m.len)/math.Max(1, avg)))
		}
		if sc > 0 {
			kw[id] = sc
			maxKW = math.Max(maxKW, sc)
		}
	}
	var out []Scored
	for id, m := range s.mems {
		if !m.live() {
			continue
		}
		var kws, ents, cos float64
		if maxKW > 0 {
			kws = kw[id] / maxKW
		}
		if len(entities) > 0 {
			ents = math.Min(1, entHit[id]/2)
		}
		score := 0.35*kws + 0.20*ents
		if qEmb != nil && m.Emb != nil {
			cos = cosine(qEmb, m.Emb)
			score += 0.45 * math.Max(0, cos)
		} else {
			score /= 0.55 // renormalize when there's no vector signal
		}
		if m.Doc.Pinned {
			score *= 1.1
		}
		if score > 0.05 {
			out = append(out, Scored{m, score})
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Score > out[j].Score })
	if len(out) > k {
		out = out[:k]
	}
	return out
}

func (s *Store) Get(id int64) *Memory {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.mems[id]
}

// MemOp is one reconciled change to apply.
type MemOp struct {
	Op       string // ADD | UPDATE | DELETE
	ID       int64  // target for UPDATE/DELETE
	Text     string
	Kind     string
	Conf     float64
	Entities []string
	Src      [][2]any
	Pinned   bool
}

// Apply writes ops in one transaction, then updates RAM. Returns touched memories.
func (s *Store) Apply(ops []MemOp, callID, eventID string) ([]*Memory, error) {
	if len(ops) == 0 {
		return nil, nil
	}
	now := time.Now().Unix()
	s.mu.Lock()
	defer s.mu.Unlock()
	tx, err := s.db.Begin()
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	var touched []*Memory
	var staged []*Memory
	for _, op := range ops {
		switch op.Op {
		case "ADD":
			m := &Memory{Text: op.Text, Doc: MemDoc{
				Kind: op.Kind, Conf: op.Conf, Entities: op.Entities, CallID: callID, EventID: eventID,
				Src: op.Src, ValidFrom: now, Pinned: op.Pinned,
				History: []MemEvent{{Op: "ADD", At: now, CallID: callID}},
			}}
			doc, _ := json.Marshal(m.Doc)
			res, err := tx.Exec(`INSERT INTO memories(text, emb, doc) VALUES(?, NULL, ?)`, m.Text, string(doc))
			if err != nil {
				return nil, err
			}
			m.ID, _ = res.LastInsertId()
			staged = append(staged, m)
		case "UPDATE", "DELETE":
			old := s.mems[op.ID]
			if old == nil || !old.live() {
				continue
			}
			m := *old
			m.Doc.History = append(append([]MemEvent{}, old.Doc.History...), MemEvent{Op: op.Op, At: now, CallID: callID, Before: old.Text})
			if op.Op == "DELETE" {
				m.Doc.ValidTo = &now
			} else {
				m.Text = op.Text
				if op.Kind != "" {
					m.Doc.Kind = op.Kind
				}
				if op.Conf > 0 {
					m.Doc.Conf = op.Conf
				}
				m.Doc.Entities = mergeStrings(old.Doc.Entities, op.Entities)
				m.Doc.Src = append(append([][2]any{}, old.Doc.Src...), op.Src...)
				m.Emb = nil // re-embed
				if m.Doc.EventID == "" {
					m.Doc.EventID = eventID
				}
			}
			doc, _ := json.Marshal(m.Doc)
			if _, err := tx.Exec(`UPDATE memories SET text = ?, emb = ?, doc = ? WHERE id = ?`, m.Text, encodeEmb(m.Emb), string(doc), m.ID); err != nil {
				return nil, err
			}
			staged = append(staged, &m)
		}
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	for _, m := range staged {
		s.mems[m.ID] = m
		touched = append(touched, m)
	}
	s.reindex()
	return touched, nil
}

// SetEmbedding stores an embedding computed asynchronously.
func (s *Store) SetEmbedding(id int64, emb []float32) {
	s.mu.Lock()
	m := s.mems[id]
	if m != nil {
		m.Emb = emb
	}
	s.mu.Unlock()
	if m != nil {
		if _, err := s.db.Exec(`UPDATE memories SET emb = ? WHERE id = ?`, encodeEmb(emb), id); err != nil {
			log.Printf("store: save embedding %d: %v", id, err)
		}
	}
}

// LinkEvent stamps an event id onto this call's memories that lack one.
func (s *Store) LinkEvent(callID, eventID string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, m := range s.mems {
		if m.Doc.CallID == callID && m.Doc.EventID == "" {
			m.Doc.EventID = eventID
			doc, _ := json.Marshal(m.Doc)
			s.db.Exec(`UPDATE memories SET doc = ? WHERE id = ?`, string(doc), m.ID)
		}
	}
}

func (s *Store) SaveCall(id string, started time.Time, doc CallDoc) {
	b, _ := json.Marshal(doc)
	if _, err := s.db.Exec(`INSERT INTO calls(id, started_at, doc) VALUES(?, ?, ?)
		ON CONFLICT(id) DO UPDATE SET doc = excluded.doc`, id, started.Unix(), string(b)); err != nil {
		log.Printf("store: save call %s: %v", id, err)
	}
}

func (s *Store) LoadCall(id string) (CallDoc, bool) {
	var doc string
	if err := s.db.QueryRow(`SELECT doc FROM calls WHERE id = ?`, id).Scan(&doc); err != nil {
		return CallDoc{}, false
	}
	var d CallDoc
	json.Unmarshal([]byte(doc), &d)
	return d, true
}

// All returns live memories (for debugging).
func (s *Store) All() []*Memory {
	s.mu.RLock()
	defer s.mu.RUnlock()
	var out []*Memory
	for _, m := range s.mems {
		if m.live() {
			out = append(out, m)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out
}

// ---- helpers ----

var stop = map[string]bool{"the": true, "a": true, "an": true, "and": true, "or": true, "of": true, "to": true,
	"in": true, "on": true, "for": true, "is": true, "it": true, "that": true, "this": true, "with": true,
	"we": true, "i": true, "you": true, "be": true, "are": true, "was": true, "at": true, "by": true, "so": true,
	"um": true, "uh": true, "like": true, "just": true, "yeah": true, "okay": true, "my": true, "me": true}

func termFreq(s string) map[string]int {
	tf := map[string]int{}
	for _, w := range strings.FieldsFunc(strings.ToLower(s), func(r rune) bool {
		return !unicode.IsLetter(r) && !unicode.IsDigit(r) && r != '-'
	}) {
		w = strings.Trim(w, "-")
		if len(w) < 2 || stop[w] {
			continue
		}
		tf[w]++
	}
	return tf
}

func cosine(a, b []float32) float64 {
	if len(a) != len(b) {
		return 0
	}
	var dot, na, nb float64
	for i := range a {
		dot += float64(a[i]) * float64(b[i])
		na += float64(a[i]) * float64(a[i])
		nb += float64(b[i]) * float64(b[i])
	}
	if na == 0 || nb == 0 {
		return 0
	}
	return dot / math.Sqrt(na*nb)
}

func encodeEmb(v []float32) []byte {
	if v == nil {
		return nil
	}
	b := make([]byte, 4*len(v))
	for i, f := range v {
		binary.LittleEndian.PutUint32(b[4*i:], math.Float32bits(f))
	}
	return b
}

func decodeEmb(b []byte) []float32 {
	if len(b) == 0 || len(b)%4 != 0 {
		return nil
	}
	v := make([]float32, len(b)/4)
	for i := range v {
		v[i] = math.Float32frombits(binary.LittleEndian.Uint32(b[4*i:]))
	}
	return v
}

func mergeStrings(a, b []string) []string {
	seen := map[string]bool{}
	var out []string
	for _, s := range append(append([]string{}, a...), b...) {
		k := strings.ToLower(s)
		if s != "" && !seen[k] {
			seen[k] = true
			out = append(out, s)
		}
	}
	return out
}
