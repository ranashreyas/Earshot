package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"golang.org/x/oauth2"
	"golang.org/x/oauth2/google"
)

// Google covers Gmail, Calendar, Drive and Docs (Docs content via Drive export)
// using the read-only REST APIs directly. Behind the same Connectors
// interface an MCP client can replace it later (ARCHITECTURE.md §8).
type Google struct {
	oauth   *oauth2.Config
	secrets *Secrets
	mu      sync.Mutex
	client  *http.Client
}

const googleTokenKey = "google_token"

func NewGoogle(cfg Config, s *Secrets) *Google {
	redirect := env("GOOGLE_REDIRECT_URL", "http://localhost:"+cfg.Port+"/oauth/google/callback")
	g := &Google{secrets: s, oauth: &oauth2.Config{
		ClientID: cfg.GoogleClientID, ClientSecret: cfg.GoogleClientSecret, RedirectURL: redirect,
		Endpoint: google.Endpoint,
		Scopes: []string{
			"https://www.googleapis.com/auth/gmail.readonly",
			"https://www.googleapis.com/auth/calendar.readonly",
			"https://www.googleapis.com/auth/drive.readonly",
		},
	}}
	var tok oauth2.Token
	if s.Get(googleTokenKey, &tok) && tok.RefreshToken != "" {
		g.setToken(&tok)
	}
	return g
}

func (g *Google) Ready() bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.client != nil
}

func (g *Google) setToken(tok *oauth2.Token) {
	ts := oauth2.ReuseTokenSource(tok, &persistingSource{g: g, src: g.oauth.TokenSource(context.Background(), tok), last: tok.AccessToken})
	c := oauth2.NewClient(context.Background(), ts)
	c.Timeout = 6 * time.Second
	g.mu.Lock()
	g.client = c
	g.mu.Unlock()
}

// persistingSource saves refreshed tokens.
type persistingSource struct {
	g    *Google
	src  oauth2.TokenSource
	last string
}

func (p *persistingSource) Token() (*oauth2.Token, error) {
	t, err := p.src.Token()
	if err == nil && t.AccessToken != p.last {
		p.last = t.AccessToken
		p.g.secrets.Set(googleTokenKey, t)
	}
	return t, err
}

func (a *App) handleGoogleConnect(w http.ResponseWriter, r *http.Request) {
	g := a.conns.google
	if g == nil {
		http.Error(w, "set GOOGLE_CLIENT_ID and GOOGLE_CLIENT_SECRET first", 400)
		return
	}
	state := a.sign("google-oauth")
	http.Redirect(w, r, g.oauth.AuthCodeURL(state, oauth2.AccessTypeOffline, oauth2.SetAuthURLParam("prompt", "consent")), http.StatusFound)
}

func (a *App) handleGoogleCallback(w http.ResponseWriter, r *http.Request) {
	g := a.conns.google
	if g == nil || !a.verify("google-oauth", r.URL.Query().Get("state")) {
		http.Error(w, "bad state", 400)
		return
	}
	tok, err := g.oauth.Exchange(r.Context(), r.URL.Query().Get("code"))
	if err != nil {
		http.Error(w, err.Error(), 400)
		return
	}
	a.secrets.Set(googleTokenKey, tok)
	g.setToken(tok)
	log.Printf("google: connected")
	io.WriteString(w, "Google connected. You can close this tab.")
}

func (g *Google) get(ctx context.Context, u string, out any) error {
	g.mu.Lock()
	c := g.client
	g.mu.Unlock()
	if c == nil {
		return fmt.Errorf("google not connected")
	}
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	resp, err := c.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 300 {
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 300))
		return fmt.Errorf("google %d: %s", resp.StatusCode, b)
	}
	if s, ok := out.(*string); ok {
		b, err := io.ReadAll(io.LimitReader(resp.Body, 4000))
		*s = string(b)
		return err
	}
	return json.NewDecoder(resp.Body).Decode(out)
}

// SearchMail runs a Gmail search and fetches subject/from/date + snippet.
func (g *Google) SearchMail(ctx context.Context, q string, n int) ([]Item, error) {
	var list struct {
		Messages []struct{ ID, ThreadID string } `json:"messages"`
	}
	if err := g.get(ctx, "https://gmail.googleapis.com/gmail/v1/users/me/messages?"+url.Values{
		"q": {q}, "maxResults": {fmt.Sprint(n)}}.Encode(), &list); err != nil {
		return nil, err
	}
	items := make([]Item, len(list.Messages))
	var wg sync.WaitGroup
	for i, m := range list.Messages {
		wg.Add(1)
		go func() {
			defer wg.Done()
			var msg struct {
				Snippet string `json:"snippet"`
				Payload struct {
					Headers []struct{ Name, Value string } `json:"headers"`
				} `json:"payload"`
			}
			if g.get(ctx, "https://gmail.googleapis.com/gmail/v1/users/me/messages/"+m.ID+
				"?format=metadata&metadataHeaders=Subject&metadataHeaders=From&metadataHeaders=Date", &msg) != nil {
				return
			}
			h := map[string]string{}
			for _, x := range msg.Payload.Headers {
				h[x.Name] = x.Value
			}
			items[i] = Item{Source: "gmail", ID: m.ID, Title: h["Subject"] + " — " + h["From"], When: h["Date"],
				Snippet: msg.Snippet, URL: "https://mail.google.com/mail/u/0/#all/" + m.ThreadID}
		}()
	}
	wg.Wait()
	return compact(items), nil
}

// SearchDrive full-text searches Drive; Google Docs get a text excerpt.
func (g *Google) SearchDrive(ctx context.Context, q string, n int) ([]Item, error) {
	var list struct {
		Files []struct {
			ID, Name, MimeType, WebViewLink, ModifiedTime string
		} `json:"files"`
	}
	dq := fmt.Sprintf("fullText contains '%s' and trashed = false", strings.ReplaceAll(q, "'", `\'`))
	if err := g.get(ctx, "https://www.googleapis.com/drive/v3/files?"+url.Values{
		"q": {dq}, "pageSize": {fmt.Sprint(n)}, "fields": {"files(id,name,mimeType,webViewLink,modifiedTime)"}}.Encode(), &list); err != nil {
		return nil, err
	}
	items := make([]Item, len(list.Files))
	var wg sync.WaitGroup
	for i, f := range list.Files {
		items[i] = Item{Source: "drive", ID: f.ID, Title: f.Name, URL: f.WebViewLink, When: f.ModifiedTime}
		if i < 2 && f.MimeType == "application/vnd.google-apps.document" {
			wg.Add(1)
			go func() {
				defer wg.Done()
				var text string
				if g.get(ctx, "https://www.googleapis.com/drive/v3/files/"+f.ID+"/export?mimeType=text/plain", &text) == nil {
					items[i].Snippet = strings.Join(strings.Fields(text), " ")
				}
			}()
		}
	}
	wg.Wait()
	return items, nil
}

type gEvent struct {
	ID, Summary, Description, HtmlLink string
	Start, End                         struct{ DateTime, Date string }
	Attendees                          []struct{ Email, DisplayName string }
}

func (e gEvent) toEvent() Event {
	ev := Event{ID: e.ID, Title: e.Summary, Description: e.Description, URL: e.HtmlLink}
	ev.Start, _ = time.Parse(time.RFC3339, e.Start.DateTime)
	ev.End, _ = time.Parse(time.RFC3339, e.End.DateTime)
	for _, a := range e.Attendees {
		name := a.DisplayName
		if name == "" {
			name = strings.Split(a.Email, "@")[0]
		}
		ev.Attendees = append(ev.Attendees, fmt.Sprintf("%s <%s>", name, a.Email))
	}
	return ev
}

// EventsAround lists timed events overlapping [t-w, t+w].
func (g *Google) EventsAround(ctx context.Context, t time.Time, w time.Duration) ([]Event, error) {
	var out struct{ Items []gEvent }
	if err := g.get(ctx, "https://www.googleapis.com/calendar/v3/calendars/primary/events?"+url.Values{
		"timeMin": {t.Add(-w).Format(time.RFC3339)}, "timeMax": {t.Add(w).Format(time.RFC3339)},
		"singleEvents": {"true"}, "orderBy": {"startTime"}, "maxResults": {"10"}}.Encode(), &out); err != nil {
		return nil, err
	}
	var evs []Event
	for _, e := range out.Items {
		if e.Start.DateTime != "" { // skip all-day events
			evs = append(evs, e.toEvent())
		}
	}
	return evs, nil
}

func (g *Google) SearchCalendar(ctx context.Context, q string, n int) ([]Item, error) {
	var out struct{ Items []gEvent }
	now := time.Now()
	if err := g.get(ctx, "https://www.googleapis.com/calendar/v3/calendars/primary/events?"+url.Values{
		"q": {q}, "timeMin": {now.AddDate(0, -3, 0).Format(time.RFC3339)}, "timeMax": {now.AddDate(0, 3, 0).Format(time.RFC3339)},
		"singleEvents": {"true"}, "orderBy": {"startTime"}, "maxResults": {fmt.Sprint(n)}}.Encode(), &out); err != nil {
		return nil, err
	}
	var items []Item
	for _, e := range out.Items {
		ev := e.toEvent()
		items = append(items, Item{Source: "calendar", ID: ev.ID, Title: ev.Title, URL: ev.URL,
			When: e.Start.DateTime + e.Start.Date, Snippet: truncate(strings.Join(ev.Attendees, ", ")+". "+ev.Description, 400)})
	}
	return items, nil
}

func compact(items []Item) []Item {
	out := items[:0]
	for _, it := range items {
		if it.ID != "" {
			out = append(out, it)
		}
	}
	return out
}
