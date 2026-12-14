package main

import (
	"context"
	"crypto/hmac"
	"crypto/sha1"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"html"
	"io"
	"log"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"time"
)

// handleVoice answers Twilio's inbound-call webhook with TwiML that opens a
// bidirectional Media Stream (the only kind that delivers DTMF events).
func (a *App) handleVoice(w http.ResponseWriter, r *http.Request) {
	if err := r.ParseForm(); err != nil {
		http.Error(w, "bad form", http.StatusBadRequest)
		return
	}
	if !a.cfg.DevMode && !validTwilioSignature(a.cfg.TwilioToken, a.cfg.PublicURL+r.URL.RequestURI(), r.PostForm, r.Header.Get("X-Twilio-Signature")) {
		log.Printf("voice: bad signature")
		http.Error(w, "forbidden", http.StatusForbidden)
		return
	}
	from, sid := r.PostForm.Get("From"), r.PostForm.Get("CallSid")
	w.Header().Set("Content-Type", "text/xml")
	if !a.cfg.DevMode && from != a.cfg.OwnerPhone {
		log.Printf("voice: rejecting caller %s", from)
		io.WriteString(w, `<?xml version="1.0" encoding="UTF-8"?><Response><Reject/></Response>`)
		return
	}
	wsURL := strings.Replace(strings.Replace(a.cfg.PublicURL, "https://", "wss://", 1), "http://", "ws://", 1) + "/media"
	log.Printf("voice: call %s from %s -> stream", sid, from)
	fmt.Fprintf(w, `<?xml version="1.0" encoding="UTF-8"?><Response><Connect><Stream url="%s"><Parameter name="callToken" value="%s"/></Stream></Connect></Response>`,
		html.EscapeString(wsURL), a.sign("ws:"+sid))
}

// validTwilioSignature implements Twilio's X-Twilio-Signature check:
// base64(HMAC-SHA1(authToken, url + sorted(key+value)...)).
func validTwilioSignature(token, fullURL string, form url.Values, sig string) bool {
	if token == "" || sig == "" {
		return false
	}
	keys := make([]string, 0, len(form))
	for k := range form {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	var b strings.Builder
	b.WriteString(fullURL)
	for _, k := range keys {
		for _, v := range form[k] {
			b.WriteString(k)
			b.WriteString(v)
		}
	}
	m := hmac.New(sha1.New, []byte(token))
	m.Write([]byte(b.String()))
	want := base64.StdEncoding.EncodeToString(m.Sum(nil))
	return subtle.ConstantTimeCompare([]byte(want), []byte(sig)) == 1
}

func (a *App) sign(s string) string {
	m := hmac.New(sha256.New, []byte(a.cfg.SigningKey))
	m.Write([]byte(s))
	return hex.EncodeToString(m.Sum(nil))[:32]
}

func (a *App) verify(s, tok string) bool {
	return subtle.ConstantTimeCompare([]byte(a.sign(s)), []byte(tok)) == 1
}

// ---- outbound messages ----

type Notifier interface {
	Send(ctx context.Context, body string) error
}

func NewNotifier(c Config) Notifier {
	switch c.NotifyChannel {
	case "sms", "whatsapp":
		if c.TwilioSID == "" || c.TwilioToken == "" || c.OwnerPhone == "" || (c.TwilioFrom == "" && c.TwilioMessagingSvc == "") {
			log.Printf("notify: Twilio messaging not fully configured; falling back to console")
			return consoleNotifier{}
		}
		return &twilioNotifier{cfg: c, http: &http.Client{Timeout: 10 * time.Second}}
	}
	return consoleNotifier{}
}

type consoleNotifier struct{}

func (consoleNotifier) Send(_ context.Context, body string) error {
	log.Printf("\n┌─ TEXT ─────────────────────────\n%s\n└────────────────────────────────", body)
	return nil
}

type twilioNotifier struct {
	cfg  Config
	http *http.Client
}

func (n *twilioNotifier) Send(ctx context.Context, body string) error {
	to := n.cfg.OwnerPhone
	from := n.cfg.TwilioFrom
	if n.cfg.NotifyChannel == "whatsapp" {
		to = "whatsapp:" + strings.TrimPrefix(to, "whatsapp:")
		if from != "" && !strings.HasPrefix(from, "whatsapp:") {
			from = "whatsapp:" + from
		}
	}
	form := url.Values{"To": {to}, "Body": {body}}
	if n.cfg.TwilioMessagingSvc != "" && n.cfg.NotifyChannel == "sms" {
		form.Set("MessagingServiceSid", n.cfg.TwilioMessagingSvc)
	} else {
		form.Set("From", from)
	}
	endpoint := fmt.Sprintf("https://api.twilio.com/2010-04-01/Accounts/%s/Messages.json", n.cfg.TwilioSID)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, strings.NewReader(form.Encode()))
	if err != nil {
		return err
	}
	req.SetBasicAuth(n.cfg.TwilioSID, n.cfg.TwilioToken)
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	resp, err := n.http.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 300 {
		var e struct {
			Message string `json:"message"`
			Code    int    `json:"code"`
		}
		json.NewDecoder(resp.Body).Decode(&e)
		return fmt.Errorf("twilio messages %d: %s (code %d)", resp.StatusCode, e.Message, e.Code)
	}
	return nil
}
