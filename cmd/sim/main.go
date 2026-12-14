// sim pretends to be Twilio: it places a "call" against a local Earshot
// server (POST /voice, then the Media Streams WebSocket), and lets you drive
// it from a script or stdin.
//
// Script / stdin lines:
//
//	1: some words        speaker 1 says "some words" (injected via /dev/say; needs DEV_MODE=1)
//	tap 1                press keypad digit 1 (sent as a Media Streams dtmf event)
//	sleep 5              wait 5 seconds
//	audio path.ulaw      stream raw 8 kHz μ-law audio in real time (goes to Deepgram)
//	hangup               end the call
//	# comment
//
// Usage: go run ./cmd/sim [-server http://localhost:8080] [-script demo.txt]
package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/coder/websocket"
)

func main() {
	server := flag.String("server", "http://localhost:8080", "Earshot base URL")
	script := flag.String("script", "", "script file (default: read stdin)")
	from := flag.String("from", "+15555550100", "caller number")
	pace := flag.Float64("pace", 1, "multiply sleep durations by this")
	flag.Parse()
	log.SetFlags(log.Ltime | log.Lmicroseconds)

	callSid := fmt.Sprintf("CAsim%d", time.Now().UnixNano())
	resp, err := http.PostForm(*server+"/voice", url.Values{"CallSid": {callSid}, "From": {*from}, "To": {"+15555550199"}})
	if err != nil {
		log.Fatal(err)
	}
	twiml, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	m := regexp.MustCompile(`<Stream url="([^"]+)"><Parameter name="callToken" value="([^"]+)"`).FindStringSubmatch(string(twiml))
	if m == nil {
		log.Fatalf("unexpected TwiML: %s", twiml)
	}
	wsURL, token := m[1], m[2]
	log.Printf("TwiML ok, stream %s", wsURL)

	ctx := context.Background()
	conn, _, err := websocket.Dial(ctx, wsURL, nil)
	if err != nil {
		log.Fatal(err)
	}
	defer conn.CloseNow()
	streamSid := "MZsim"
	send := func(v any) {
		b, _ := json.Marshal(v)
		if err := conn.Write(ctx, websocket.MessageText, b); err != nil {
			log.Fatalf("ws write: %v", err)
		}
	}
	send(map[string]any{"event": "connected", "protocol": "Call", "version": "1.0.0"})
	send(map[string]any{"event": "start", "sequenceNumber": "1", "streamSid": streamSid, "start": map[string]any{
		"accountSid": "ACsim", "callSid": callSid, "streamSid": streamSid, "tracks": []string{"inbound"},
		"customParameters": map[string]string{"callToken": token},
		"mediaFormat":      map[string]any{"encoding": "audio/x-mulaw", "sampleRate": 8000, "channels": 1},
	}})
	log.Printf("call %s started", callSid)

	// keep a trickle of silent audio flowing like a real call
	stopSilence := make(chan struct{})
	audioBusy := make(chan bool, 1)
	audioBusy <- false
	go func() {
		silence := base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{0xFF}, 160))
		t := time.NewTicker(20 * time.Millisecond)
		defer t.Stop()
		for {
			select {
			case <-stopSilence:
				return
			case <-t.C:
				busy := <-audioBusy
				audioBusy <- busy
				if !busy {
					send(map[string]any{"event": "media", "streamSid": streamSid, "media": map[string]any{"track": "inbound", "payload": silence}})
				}
			}
		}
	}()

	var in io.Reader = os.Stdin
	if *script != "" {
		f, err := os.Open(*script)
		if err != nil {
			log.Fatal(err)
		}
		defer f.Close()
		in = f
	} else {
		fmt.Println(`type "0: hello" to speak as speaker 0, "tap 1" to press 1, "hangup" to end`)
	}
	reSay := regexp.MustCompile(`^(\d+)\s*:\s*(.+)$`)
	sc := bufio.NewScanner(in)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		switch {
		case line == "" || strings.HasPrefix(line, "#"):
		case line == "hangup":
			goto done
		case strings.HasPrefix(line, "tap "):
			d := strings.TrimSpace(strings.TrimPrefix(line, "tap "))
			log.Printf(">>> tap %s", d)
			send(map[string]any{"event": "dtmf", "streamSid": streamSid, "dtmf": map[string]any{"track": "inbound_track", "digit": d}})
		case strings.HasPrefix(line, "sleep "):
			s, _ := strconv.ParseFloat(strings.TrimSpace(strings.TrimPrefix(line, "sleep ")), 64)
			time.Sleep(time.Duration(s * *pace * float64(time.Second)))
		case strings.HasPrefix(line, "audio "):
			b, err := os.ReadFile(strings.TrimSpace(strings.TrimPrefix(line, "audio ")))
			if err != nil {
				log.Printf("audio: %v", err)
				continue
			}
			<-audioBusy
			audioBusy <- true
			for i := 0; i < len(b); i += 160 {
				end := min(i+160, len(b))
				send(map[string]any{"event": "media", "streamSid": streamSid, "media": map[string]any{"track": "inbound", "payload": base64.StdEncoding.EncodeToString(b[i:end])}})
				time.Sleep(20 * time.Millisecond)
			}
			<-audioBusy
			audioBusy <- false
		default:
			m := reSay.FindStringSubmatch(line)
			if m == nil {
				log.Printf("?? %q", line)
				continue
			}
			spk, _ := strconv.Atoi(m[1])
			body, _ := json.Marshal(map[string]any{"call": callSid, "speaker": spk, "text": m[2]})
			r, err := http.Post(*server+"/dev/say", "application/json", bytes.NewReader(body))
			if err != nil {
				log.Printf("say: %v", err)
				continue
			}
			if r.StatusCode >= 300 {
				b, _ := io.ReadAll(r.Body)
				log.Printf("say: %d %s (is DEV_MODE=1 set on the server?)", r.StatusCode, b)
			}
			r.Body.Close()
		}
	}
done:
	close(stopSilence)
	time.Sleep(100 * time.Millisecond)
	send(map[string]any{"event": "stop", "streamSid": streamSid, "stop": map[string]any{"callSid": callSid}})
	conn.Close(websocket.StatusNormalClosure, "hangup")
	log.Printf("hung up")
}
