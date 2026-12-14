// Earshot: call your own number, the agent listens silently, tap a key to get a
// text with what you need right now. See ARCHITECTURE.md.
package main

import (
	"context"
	"log"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"sync"
	"syscall"
	"time"
)

type App struct {
	cfg     Config
	store   *Store
	llm     *LLM
	notify  Notifier
	conns   *Connectors
	secrets *Secrets

	mu    sync.Mutex
	calls map[string]*Call // by CallSid
}

func main() {
	log.SetFlags(log.Ltime | log.Lmicroseconds)
	cfg := loadConfig()
	if err := os.MkdirAll(filepath.Join(cfg.DataDir, "calls"), 0o755); err != nil {
		log.Fatal(err)
	}

	store, err := OpenStore(filepath.Join(cfg.DataDir, "earshot.db"), cfg)
	if err != nil {
		log.Fatal("store: ", err)
	}
	secrets, err := OpenSecrets(filepath.Join(cfg.DataDir, "secrets.json"), cfg.SecretsKey)
	if err != nil {
		log.Fatal("secrets: ", err)
	}

	app := &App{
		cfg:     cfg,
		store:   store,
		llm:     NewLLM(cfg),
		notify:  NewNotifier(cfg),
		secrets: secrets,
		calls:   map[string]*Call{},
	}
	app.conns = NewConnectors(cfg, secrets)
	app.logStartup()

	mux := http.NewServeMux()
	mux.HandleFunc("POST /voice", app.handleVoice)
	mux.HandleFunc("GET /media", app.handleMedia)
	mux.HandleFunc("GET /a/{token}", app.handleAnswer)
	mux.HandleFunc("GET /connect/google", app.handleGoogleConnect)
	mux.HandleFunc("GET /oauth/google/callback", app.handleGoogleCallback)
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) { w.Write([]byte("ok")) })
	if cfg.DevMode {
		mux.HandleFunc("POST /dev/say", app.handleDevSay)
		mux.HandleFunc("GET /dev/memories", app.handleDevMemories)
	}

	srv := &http.Server{Addr: ":" + cfg.Port, Handler: mux, ReadHeaderTimeout: 10 * time.Second}
	go func() {
		log.Printf("listening on :%s (public %s)", cfg.Port, cfg.PublicURL)
		if err := srv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			log.Fatal(err)
		}
	}()

	stop := make(chan os.Signal, 1)
	signal.Notify(stop, os.Interrupt, syscall.SIGTERM)
	<-stop
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	srv.Shutdown(ctx)
	app.mu.Lock()
	calls := make([]*Call, 0, len(app.calls))
	for _, c := range app.calls {
		calls = append(calls, c)
	}
	app.mu.Unlock()
	for _, c := range calls {
		c.End()
	}
	store.Close()
}

func (a *App) logStartup() {
	c := a.cfg
	status := func(ok bool) string {
		if ok {
			return "on"
		}
		return "off"
	}
	log.Printf("model=%s tap_fast=%v notify=%s dev=%v", c.Model, c.TapFast, c.NotifyChannel, c.DevMode)
	log.Printf("deepgram=%s voyage=%s google=%s atlassian=%s memories=%d",
		status(c.DeepgramKey != ""), status(c.VoyageKey != ""),
		status(a.conns.google != nil && a.conns.google.Ready()), status(a.conns.atlassian != nil),
		a.store.Count())
	if c.OwnerPhone == "" {
		log.Printf("WARNING: OWNER_PHONE is empty; every caller will be rejected outside DEV_MODE")
	}
}
