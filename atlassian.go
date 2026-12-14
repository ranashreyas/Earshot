package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"
)

// Atlassian covers Jira and Confluence Cloud with an API token (basic auth).
type Atlassian struct {
	base, email, token string
	http               *http.Client
}

func NewAtlassian(cfg Config) *Atlassian {
	return &Atlassian{base: "https://" + cfg.AtlassianSite, email: cfg.AtlassianEmail, token: cfg.AtlassianToken,
		http: &http.Client{Timeout: 6 * time.Second}}
}

func (a *Atlassian) get(ctx context.Context, path string, out any) error {
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, a.base+path, nil)
	req.SetBasicAuth(a.email, a.token)
	req.Header.Set("Accept", "application/json")
	resp, err := a.http.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 300 {
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 300))
		return fmt.Errorf("atlassian %d: %s", resp.StatusCode, b)
	}
	return json.NewDecoder(resp.Body).Decode(out)
}

type jiraIssue struct {
	Key    string `json:"key"`
	Fields struct {
		Summary     string                        `json:"summary"`
		Description json.RawMessage               `json:"description"`
		Updated     string                        `json:"updated"`
		DueDate     string                        `json:"duedate"`
		Status      struct{ Name string }         `json:"status"`
		Assignee    *struct{ DisplayName string } `json:"assignee"`
		Priority    *struct{ Name string }        `json:"priority"`
	} `json:"fields"`
}

func (a *Atlassian) issueItem(i jiraIssue) Item {
	f := i.Fields
	var parts []string
	parts = append(parts, "Status: "+f.Status.Name)
	if f.Assignee != nil {
		parts = append(parts, "Assignee: "+f.Assignee.DisplayName)
	}
	if f.Priority != nil {
		parts = append(parts, "Priority: "+f.Priority.Name)
	}
	if f.DueDate != "" {
		parts = append(parts, "Due: "+f.DueDate)
	}
	if d := adfText(f.Description); d != "" {
		parts = append(parts, d)
	}
	return Item{Source: "jira", ID: i.Key, Title: i.Key + " " + f.Summary, When: f.Updated,
		Snippet: truncate(strings.Join(parts, ". "), 500), URL: a.base + "/browse/" + i.Key}
}

const jiraFields = "summary,status,assignee,priority,duedate,updated,description"

func (a *Atlassian) GetIssue(ctx context.Context, key string) (Item, error) {
	var i jiraIssue
	if err := a.get(ctx, "/rest/api/3/issue/"+url.PathEscape(key)+"?fields="+jiraFields, &i); err != nil {
		return Item{}, err
	}
	return a.issueItem(i), nil
}

// SearchJira accepts raw JQL or plain words (turned into a text search).
func (a *Atlassian) SearchJira(ctx context.Context, q string, n int) ([]Item, error) {
	jql := q
	if !looksLikeJQL(q) {
		jql = fmt.Sprintf(`text ~ "%s" ORDER BY updated DESC`, strings.ReplaceAll(q, `"`, ``))
	}
	var out struct{ Issues []jiraIssue }
	if err := a.get(ctx, "/rest/api/3/search/jql?"+url.Values{
		"jql": {jql}, "maxResults": {fmt.Sprint(n)}, "fields": {jiraFields}}.Encode(), &out); err != nil {
		return nil, err
	}
	items := make([]Item, 0, len(out.Issues))
	for _, i := range out.Issues {
		items = append(items, a.issueItem(i))
	}
	return items, nil
}

var reJQL = regexp.MustCompile(`(?i)\b(project|assignee|status|text|summary|key|sprint|order by)\s*(=|~|!=|in\b|by\b)`)

func looksLikeJQL(q string) bool { return reJQL.MatchString(q) }

var reTags = regexp.MustCompile(`<[^>]+>`)

// SearchConfluence runs a CQL text search and returns excerpts.
func (a *Atlassian) SearchConfluence(ctx context.Context, q string, n int) ([]Item, error) {
	cql := q
	if !strings.Contains(q, "~") && !strings.Contains(q, "=") {
		cql = fmt.Sprintf(`type=page AND text ~ "%s" ORDER BY lastmodified DESC`, strings.ReplaceAll(q, `"`, ``))
	}
	var out struct {
		Results []struct {
			Title        string              `json:"title"`
			Excerpt      string              `json:"excerpt"`
			URL          string              `json:"url"`
			LastModified string              `json:"lastModified"`
			Content      struct{ ID string } `json:"content"`
		} `json:"results"`
	}
	if err := a.get(ctx, "/wiki/rest/api/search?"+url.Values{"cql": {cql}, "limit": {fmt.Sprint(n)}}.Encode(), &out); err != nil {
		return nil, err
	}
	var items []Item
	for _, r := range out.Results {
		ex := strings.Join(strings.Fields(reTags.ReplaceAllString(r.Excerpt, "")), " ")
		items = append(items, Item{Source: "confluence", ID: r.Content.ID, Title: reTags.ReplaceAllString(r.Title, ""),
			Snippet: ex, When: r.LastModified, URL: a.base + "/wiki" + r.URL})
	}
	return items, nil
}

// adfText flattens Atlassian Document Format to plain text.
func adfText(raw json.RawMessage) string {
	if len(raw) == 0 || string(raw) == "null" {
		return ""
	}
	var node struct {
		Type    string            `json:"type"`
		Text    string            `json:"text"`
		Content []json.RawMessage `json:"content"`
	}
	if json.Unmarshal(raw, &node) != nil {
		return ""
	}
	var b strings.Builder
	b.WriteString(node.Text)
	for _, c := range node.Content {
		if t := adfText(c); t != "" {
			if b.Len() > 0 {
				b.WriteString(" ")
			}
			b.WriteString(t)
		}
	}
	return b.String()
}
