package main

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"log"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/coder/websocket"
)

// Twilio Media Streams message (only the fields we use).
type twMsg struct {
	Event string `json:"event"`
	Start struct {
		CallSid          string            `json:"callSid"`
		StreamSid        string            `json:"streamSid"`
		CustomParameters map[string]string `json:"customParameters"`
	} `json:"start"`
	Media struct {
		Payload string `json:"payload"`
	} `json:"media"`
	DTMF struct {
		Digit string `json:"digit"`
	} `json:"dtmf"`
}

// handleMedia is the Media Streams WebSocket. We only ever read: the agent
// never sends audio back, so the caller hears silence.
func (a *App) handleMedia(w http.ResponseWriter, r *http.Request) {
	conn, err := websocket.Accept(w, r, &websocket.AcceptOptions{InsecureSkipVerify: true})
	if err != nil {
		log.Printf("media: accept: %v", err)
		return
	}
	conn.SetReadLimit(1 << 20)
	defer conn.CloseNow()

	var call *Call
	defer func() {
		if call != nil {
			go call.End()
		}
	}()
	ctx := r.Context()
	for {
		_, data, err := conn.Read(ctx)
		if err != nil {
			if call != nil {
				log.Printf("[%s] media stream closed: %v", short(call.ID), websocket.CloseStatus(err))
			}
			return
		}
		var m twMsg
		if json.Unmarshal(data, &m) != nil {
			continue
		}
		switch m.Event {
		case "start":
			sid := m.Start.CallSid
			if !a.verify("ws:"+sid, m.Start.CustomParameters["callToken"]) {
				log.Printf("media: bad call token for %s", sid)
				conn.Close(websocket.StatusPolicyViolation, "bad token")
				return
			}
			call = a.startCall(sid)
		case "media":
			if call == nil {
				continue
			}
			if b, err := base64.StdEncoding.DecodeString(m.Media.Payload); err == nil {
				call.Audio(b)
			}
		case "dtmf":
			if call != nil {
				call.Digit(m.DTMF.Digit)
			}
		case "stop":
			return
		}
	}
}

// runDeepgram streams the call's μ-law audio to Deepgram and turns results
// into interim text and finalized, speaker-labeled utterances.
func (c *Call) runDeepgram() {
	key := c.app.cfg.DeepgramKey
	if key == "" {
		log.Printf("[%s] DEEPGRAM_API_KEY not set: transcription off (use /dev/say)", short(c.ID))
		for {
			select {
			case <-c.audio:
			case <-c.ctx.Done():
				return
			}
		}
	}
	q := url.Values{
		"model": {"nova-3"}, "encoding": {"mulaw"}, "sample_rate": {"8000"}, "channels": {"1"},
		"interim_results": {"true"}, "diarize": {"true"}, "smart_format": {"true"}, "punctuate": {"true"},
		"endpointing": {"300"}, "utterance_end_ms": {"1000"},
	}
	dctx, cancel := context.WithTimeout(c.ctx, 10*time.Second)
	conn, _, err := websocket.Dial(dctx, "wss://api.deepgram.com/v1/listen?"+q.Encode(), &websocket.DialOptions{
		HTTPHeader: http.Header{"Authorization": {"Token " + key}},
	})
	cancel()
	if err != nil {
		log.Printf("[%s] deepgram dial: %v", short(c.ID), err)
		return
	}
	conn.SetReadLimit(1 << 20)
	defer conn.CloseNow()

	// writer: batch Twilio's 20 ms frames into ~100 ms chunks
	go func() {
		buf := make([]byte, 0, 1600)
		tick := time.NewTicker(100 * time.Millisecond)
		defer tick.Stop()
		for {
			select {
			case f := <-c.audio:
				buf = append(buf, f...)
			case <-tick.C:
				if len(buf) > 0 {
					if err := conn.Write(c.ctx, websocket.MessageBinary, buf); err != nil {
						return
					}
					buf = buf[:0]
				} else {
					conn.Write(c.ctx, websocket.MessageText, []byte(`{"type":"KeepAlive"}`))
				}
			case <-c.ctx.Done():
				wctx, cl := context.WithTimeout(context.Background(), 2*time.Second)
				conn.Write(wctx, websocket.MessageText, []byte(`{"type":"CloseStream"}`))
				cl()
				return
			}
		}
	}()

	for {
		_, data, err := conn.Read(c.ctx)
		if err != nil {
			return
		}
		var res struct {
			Type    string `json:"type"`
			IsFinal bool   `json:"is_final"`
			Channel struct {
				Alternatives []struct {
					Transcript string `json:"transcript"`
					Words      []struct {
						Word    string  `json:"word"`
						Punct   string  `json:"punctuated_word"`
						Start   float64 `json:"start"`
						End     float64 `json:"end"`
						Speaker int     `json:"speaker"`
					} `json:"words"`
				} `json:"alternatives"`
			} `json:"channel"`
		}
		if json.Unmarshal(data, &res) != nil || res.Type != "Results" || len(res.Channel.Alternatives) == 0 {
			continue
		}
		alt := res.Channel.Alternatives[0]
		if strings.TrimSpace(alt.Transcript) == "" {
			continue
		}
		if !res.IsFinal {
			c.SetInterim(alt.Transcript)
			continue
		}
		// split a final result into one utterance per speaker run
		var out []Utt
		for _, w := range alt.Words {
			word := w.Punct
			if word == "" {
				word = w.Word
			}
			if n := len(out); n > 0 && out[n-1].Speaker == w.Speaker {
				out[n-1].Text += " " + word
				out[n-1].T1 = w.End
				continue
			}
			out = append(out, Utt{Speaker: w.Speaker, Text: word, T0: w.Start, T1: w.End})
		}
		if len(out) > 0 {
			c.AddFinal(out)
		}
	}
}

// handleDevSay injects a finalized utterance into a live call (DEV_MODE only),
// so the pipeline can be exercised without audio or Deepgram.
func (a *App) handleDevSay(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Call    string `json:"call"`
		Speaker int    `json:"speaker"`
		Text    string `json:"text"`
	}
	if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
		http.Error(w, err.Error(), 400)
		return
	}
	a.mu.Lock()
	c := a.calls[in.Call]
	if c == nil && len(a.calls) == 1 && in.Call == "" {
		for _, x := range a.calls {
			c = x
		}
	}
	a.mu.Unlock()
	if c == nil {
		http.Error(w, "no such call", 404)
		return
	}
	t := c.elapsed()
	c.AddFinal([]Utt{{Speaker: in.Speaker, Text: in.Text, T0: t, T1: t}})
	w.WriteHeader(204)
}
