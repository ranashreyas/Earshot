package main

import (
	"bufio"
	"os"
	"strings"
)

// Config is read once at startup from the environment (and .env if present).
type Config struct {
	Port      string
	PublicURL string // e.g. https://abc.ngrok.app — used for TwiML stream URL and webhook signature checks
	DataDir   string
	DevMode   bool // enables /dev endpoints and skips Twilio signature checks (simulator)

	TwilioSID          string
	TwilioToken        string
	TwilioFrom         string // sender: E.164 number, or "whatsapp:+1..." for the WhatsApp sandbox
	TwilioMessagingSvc string // optional Messaging Service SID (used instead of From when set)
	OwnerPhone         string // the only number allowed to call, and the only one we ever text
	NotifyChannel      string // sms | whatsapp | console
	CallPIN            string // optional DTMF PIN entered at call start

	DeepgramKey string

	Model       string // all Claude calls
	TapFast     bool   // fast mode on the tap call
	VoyageKey   string
	VoyageModel string

	GoogleClientID     string
	GoogleClientSecret string

	AtlassianSite  string // yoursite.atlassian.net
	AtlassianEmail string
	AtlassianToken string

	SecretsKey string // 64 hex chars; encrypts secrets.json (OAuth tokens)
	SigningKey string // signs per-call WebSocket tokens and answer links
}

func loadConfig() Config {
	loadDotEnv(".env")
	c := Config{
		Port:               env("PORT", "8080"),
		PublicURL:          strings.TrimRight(env("PUBLIC_URL", "http://localhost:8080"), "/"),
		DataDir:            env("DATA_DIR", "./data"),
		DevMode:            env("DEV_MODE", "") == "1",
		TwilioSID:          env("TWILIO_ACCOUNT_SID", ""),
		TwilioToken:        env("TWILIO_AUTH_TOKEN", ""),
		TwilioFrom:         env("TWILIO_FROM", ""),
		TwilioMessagingSvc: env("TWILIO_MESSAGING_SERVICE_SID", ""),
		OwnerPhone:         env("OWNER_PHONE", ""),
		NotifyChannel:      env("NOTIFY_CHANNEL", "console"),
		CallPIN:            env("CALL_PIN", ""),
		DeepgramKey:        env("DEEPGRAM_API_KEY", ""),
		Model:              env("CLAUDE_MODEL", "claude-opus-5-5"),
		TapFast:            env("TAP_FAST", "") == "1",
		VoyageKey:          env("VOYAGE_API_KEY", ""),
		VoyageModel:        env("VOYAGE_MODEL", "voyage-3.5-lite"),
		GoogleClientID:     env("GOOGLE_CLIENT_ID", ""),
		GoogleClientSecret: env("GOOGLE_CLIENT_SECRET", ""),
		AtlassianSite:      strings.TrimSuffix(strings.TrimPrefix(env("ATLASSIAN_SITE", ""), "https://"), "/"),
		AtlassianEmail:     env("ATLASSIAN_EMAIL", ""),
		AtlassianToken:     env("ATLASSIAN_API_TOKEN", ""),
		SecretsKey:         env("SECRETS_KEY", ""),
		SigningKey:         env("SIGNING_KEY", ""),
	}
	if c.SigningKey == "" {
		c.SigningKey = c.TwilioToken + "earshot"
	}
	return c
}

func env(k, def string) string {
	if v := os.Getenv(k); v != "" {
		return v
	}
	return def
}

// loadDotEnv sets KEY=VALUE lines from path without overriding real env vars.
func loadDotEnv(path string) {
	f, err := os.Open(path)
	if err != nil {
		return
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		k, v, ok := strings.Cut(line, "=")
		if !ok {
			continue
		}
		k, v = strings.TrimSpace(k), strings.Trim(strings.TrimSpace(v), `"'`)
		if _, set := os.LookupEnv(k); !set {
			os.Setenv(k, v)
		}
	}
}
