package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"encoding/xml"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/antchfx/htmlquery"
	"golang.org/x/net/html"
)

const (
	lmEndpoint    = "http://127.0.0.1:1234/v1/chat/completions"
	lmCompletions = "http://127.0.0.1:1234/v1/completions"
	userAgent     = "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/120.0 Safari/537.36"
)

// ---------- JSON-RPC / MCP plumbing ----------

type rpcRequest struct {
	ID     json.RawMessage `json:"id,omitempty"`
	Method string          `json:"method"`
	Params json.RawMessage `json:"params,omitempty"`
}

type rpcError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

type rpcResponse struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id"`
	Result  any             `json:"result,omitempty"`
	Error   *rpcError       `json:"error,omitempty"`
}

type toolDef struct {
	Name        string          `json:"name"`
	Description string          `json:"description"`
	InputSchema json.RawMessage `json:"inputSchema"`
}

type toolResult struct {
	Content []struct {
		Type string `json:"type"`
		Text string `json:"text"`
	} `json:"content"`
	IsError bool `json:"isError,omitempty"`
}

func textResult(text string, isError bool) toolResult {
	var tr toolResult
	tr.Content = []struct {
		Type string `json:"type"`
		Text string `json:"text"`
	}{{Type: "text", Text: text}}
	tr.IsError = isError
	return tr
}

// ---------- Google News RSS search (no AI needed) ----------

type rssItem struct {
	Title       string `xml:"title"`
	Link        string `xml:"link"`
	Guid        string `xml:"guid"`
	Description string `xml:"description"`
	PubDate     string `xml:"pubDate"`
}

type rssFeed struct {
	Channel struct {
		Title string    `xml:"title"`
		Items []rssItem `xml:"item"`
	} `xml:"channel"`
}

func rssItemLink(it rssItem) string {
	if l := strings.TrimSpace(it.Link); l != "" {
		return l
	}
	return strings.TrimSpace(it.Guid)
}

func googleRSSSearch(query string, max int) (string, error) {
	query = strings.TrimSpace(query)
	endpoint := "https://news.google.com/rss/search?q=" + url.QueryEscape(query) +
		"&hl=en-US&gl=US&ceid=US:en"
	client := &http.Client{Timeout: 20 * time.Second}

	const maxAttempts = 3
	var lastErr error
	for attempt := 0; attempt < maxAttempts; attempt++ {
		if attempt > 0 {
			// linear backoff: 2s, 4s (Google rate-limits rapid repeats with 429)
			time.Sleep(time.Duration(attempt*2) * time.Second)
		}
		req, err := http.NewRequest("GET", endpoint, nil)
		if err != nil {
			lastErr = fmt.Errorf("build request: %w", err)
			continue
		}
		req.Header.Set("User-Agent", userAgent)
		resp, err := client.Do(req)
		if err != nil {
			lastErr = fmt.Errorf("request failed (network/DNS): %w", err)
			continue
		}
		if resp.StatusCode == 429 || resp.StatusCode >= 500 {
			io.Copy(io.Discard, resp.Body)
			resp.Body.Close()
			lastErr = fmt.Errorf("feed returned HTTP %d (rate-limited or server error)", resp.StatusCode)
			continue
		}
		if resp.StatusCode != 200 {
			io.Copy(io.Discard, resp.Body)
			resp.Body.Close()
			return "", fmt.Errorf("feed returned HTTP %d for query %q", resp.StatusCode, query)
		}
		var feed rssFeed
		err = decodeXML(resp, &feed)
		resp.Body.Close()
		if err != nil {
			lastErr = err
			continue
		}
		items := feed.Channel.Items
		total := len(items)
		if max > 0 && len(items) > max {
			items = items[:max]
		}
		var sb strings.Builder
		sb.WriteString(fmt.Sprintf("Query: %s\n", query))
		sb.WriteString(fmt.Sprintf("Source: Google News RSS (%s)\n", feed.Channel.Title))
		sb.WriteString(fmt.Sprintf("Total matches: %d\n", total))
		if len(items) < total {
			sb.WriteString(fmt.Sprintf("Showing: %d\n", len(items)))
		}
		n := 0
		for _, it := range items {
			title := strings.TrimSpace(it.Title)
			link := rssItemLink(it)
			if title == "" || link == "" {
				continue
			}
			n++
			sb.WriteString(fmt.Sprintf("\n%d. %s\n   %s\n", n, title, link))
		}
		return sb.String(), nil
	}
	if lastErr == nil {
		lastErr = fmt.Errorf("unknown feed error")
	}
	return "", fmt.Errorf("RSS search for %q failed after %d attempts: %w", query, maxAttempts, lastErr)
}

// bingRealLink unwraps Bing's apiclick.aspx redirect to the real article URL.
func bingRealLink(raw string) string {
	raw = strings.TrimSpace(raw)
	u, err := url.Parse(raw)
	if err != nil {
		return raw
	}
	if !strings.Contains(strings.ToLower(u.Host), "bing.com") ||
		!strings.Contains(strings.ToLower(u.Path), "apiclick") {
		return raw
	}
	actual := u.Query().Get("url")
	if actual == "" {
		return raw
	}
	if decoded, err := url.QueryUnescape(actual); err == nil {
		return decoded
	}
	return actual
}

func searchBingNews(query string, max int) (string, error) {
	query = strings.TrimSpace(query)
	endpoint := "https://www.bing.com/news/search?q=" + url.QueryEscape(query) +
		"&format=rss&setlang=en-US&cc=US"
	client := &http.Client{Timeout: 20 * time.Second}
	const maxAttempts = 3
	var lastErr error
	for attempt := 0; attempt < maxAttempts; attempt++ {
		if attempt > 0 {
			time.Sleep(time.Duration(attempt*2) * time.Second)
		}
		req, err := http.NewRequest("GET", endpoint, nil)
		if err != nil {
			lastErr = fmt.Errorf("build request: %w", err)
			continue
		}
		req.Header.Set("User-Agent", userAgent)
		resp, err := client.Do(req)
		if err != nil {
			lastErr = fmt.Errorf("request failed (network/DNS): %w", err)
			continue
		}
		if resp.StatusCode == 429 || resp.StatusCode >= 500 {
			io.Copy(io.Discard, resp.Body)
			resp.Body.Close()
			lastErr = fmt.Errorf("feed returned HTTP %d (rate-limited or server error)", resp.StatusCode)
			continue
		}
		if resp.StatusCode != 200 {
			io.Copy(io.Discard, resp.Body)
			resp.Body.Close()
			return "", fmt.Errorf("feed returned HTTP %d for query %q", resp.StatusCode, query)
		}
		var feed rssFeed
		err = decodeXML(resp, &feed)
		resp.Body.Close()
		if err != nil {
			lastErr = err
			continue
		}
		items := feed.Channel.Items
		total := len(items)
		if max > 0 && len(items) > max {
			items = items[:max]
		}
		var sb strings.Builder
		sb.WriteString(fmt.Sprintf("Query: %s\n", query))
		sb.WriteString("Source: Bing News RSS\n")
		sb.WriteString(fmt.Sprintf("Total matches: %d\n", total))
		if len(items) < total {
			sb.WriteString(fmt.Sprintf("Showing: %d\n", len(items)))
		}
		n := 0
		for _, it := range items {
			title := strings.TrimSpace(it.Title)
			link := bingRealLink(rssItemLink(it))
			if title == "" || link == "" {
				continue
			}
			n++
			sb.WriteString(fmt.Sprintf("\n%d. %s\n   %s\n", n, title, link))
		}
		return sb.String(), nil
	}
	if lastErr == nil {
		lastErr = fmt.Errorf("unknown feed error")
	}
	return "", fmt.Errorf("Bing news search for %q failed after %d attempts: %w", query, maxAttempts, lastErr)
}

// ---------- multi-feed trend analysis ----------

type feedSource struct {
	Name string
	URL  string
}

// defaultFeeds is a catalog of public RSS/Atom feeds the user supplied.
var defaultFeeds = []feedSource{
	{Name: "TechCrunch", URL: "https://techcrunch.com/feed/"},
	{Name: "BBC Home", URL: "https://feeds.bbci.co.uk/news/rss.xml"},
	{Name: "Reuters", URL: "https://news.google.com/rss/search?q=when:24h+site:reuters.com&ceid=US:en&hl=en-US&gl=US"},
	{Name: "xkcd", URL: "https://xkcd.com/rss.xml"},
	{Name: "The Verge", URL: "https://www.theverge.com/rss/index.xml"},
	{Name: "Wired", URL: "https://www.wired.com/feed/rss"},
	{Name: "BBC World", URL: "https://feeds.bbci.co.uk/news/world/rss.xml"},
	{Name: "Hacker News", URL: "https://news.ycombinator.com/rss"},
	{Name: "Lifehacker", URL: "https://lifehacker.com/rss"},
	{Name: "NYT Home", URL: "https://rss.nytimes.com/services/xml/rss/nyt/HomePage.xml"},
}

type feedItem struct {
	Title string
	Link  string
}

type feedResult struct {
	Name  string
	Total int
	Items []feedItem
	Err   string
}

// parseFeedBody accepts both RSS (<item>) and Atom (<entry>) feeds.
func parseFeedBody(body []byte) ([]feedItem, error) {
	var rssErr error
	var rss rssFeed
	if err := xml.Unmarshal(body, &rss); err != nil {
		rssErr = err
	} else if len(rss.Channel.Items) > 0 {
		items := make([]feedItem, 0, len(rss.Channel.Items))
		for _, it := range rss.Channel.Items {
			link := rssItemLink(it)
			if link == "" {
				link = strings.TrimSpace(it.Guid) // handles feeds with an empty <atom:link> before <link>
			}
			items = append(items, feedItem{Title: reSpace.ReplaceAllString(strings.TrimSpace(it.Title), " "), Link: link})
		}
		return items, nil
	}
	var atom struct {
		Entries []struct {
			Title string `xml:"title"`
			Links []struct {
				Href string `xml:"href,attr"`
			} `xml:"link"`
		} `xml:"entry"`
	}
	if err := xml.Unmarshal(body, &atom); err == nil && len(atom.Entries) > 0 {
		items := make([]feedItem, 0, len(atom.Entries))
		for _, e := range atom.Entries {
			link := ""
			for _, l := range e.Links {
				if l.Href != "" {
					link = l.Href
					break
				}
			}
			items = append(items, feedItem{Title: reSpace.ReplaceAllString(strings.TrimSpace(e.Title), " "), Link: link})
		}
		return items, nil
	}
	if rssErr != nil {
		return nil, fmt.Errorf("RSS parse failed: %v", rssErr)
	}
	return nil, fmt.Errorf("no RSS <item> or Atom <entry> elements found")
}

func fetchFeedSource(src feedSource, perFeed int) feedResult {
	res := feedResult{Name: src.Name}
	client := &http.Client{Timeout: 20 * time.Second}
	req, err := http.NewRequest("GET", src.URL, nil)
	if err != nil {
		res.Err = err.Error()
		return res
	}
	req.Header.Set("User-Agent", userAgent)
	req.Header.Set("Accept", "application/rss+xml, application/atom+xml, text/xml, */*")
	resp, err := client.Do(req)
	if err != nil {
		res.Err = err.Error()
		return res
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		res.Err = fmt.Sprintf("HTTP %d", resp.StatusCode)
		return res
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, 8*1024*1024))
	if err != nil {
		res.Err = fmt.Sprintf("read failed: %v", err)
		return res
	}
	items, err := parseFeedBody(body)
	logf("feed %s: %d bytes, parsed %d items, err=%v", src.Name, len(body), len(items), err)
	if err != nil {
		res.Err = err.Error()
		return res
	}
	seen := map[string]bool{}
	deduped := make([]feedItem, 0, len(items))
	for _, it := range items {
		if it.Title == "" || it.Link == "" {
			continue
		}
		if seen[it.Link] {
			continue
		}
		seen[it.Link] = true
		deduped = append(deduped, it)
	}
	res.Total = len(deduped)
	if perFeed > 0 && len(deduped) > perFeed {
		deduped = deduped[:perFeed]
	}
	res.Items = deduped
	return res
}

func resolveFeeds(args map[string]any) []feedSource {
	v, ok := args["feeds"]
	if !ok || v == nil {
		v, ok = args["feed_urls"]
	}
	if v == nil {
		return defaultFeeds
	}
	var parts []string
	switch x := v.(type) {
	case string:
		parts = strings.Split(x, ",")
	case []any:
		for _, e := range x {
			if s, ok := e.(string); ok {
				parts = append(parts, s)
			}
		}
	}
	var out []feedSource
	for _, raw := range parts {
		p := strings.TrimSpace(raw)
		if p == "" {
			continue
		}
		matched := false
		for _, d := range defaultFeeds {
			if strings.EqualFold(p, d.Name) || strings.Contains(strings.ToLower(d.URL), strings.ToLower(p)) {
				out = append(out, d)
				matched = true
				break
			}
		}
		if !matched && strings.HasPrefix(strings.ToLower(p), "http") {
			name := p
			if parsed, err := url.Parse(p); err == nil {
				name = parsed.Host
			}
			out = append(out, feedSource{Name: name, URL: p})
		}
	}
	if len(out) == 0 {
		return defaultFeeds
	}
	return out
}

var reWord = regexp.MustCompile(`[A-Za-z][A-Za-z0-9'-]{2,}`)
var stopWords = map[string]bool{
	"the": true, "and": true, "for": true, "with": true, "that": true, "this": true,
	"from": true, "have": true, "has": true, "was": true, "are": true, "its": true,
	"you": true, "your": true, "our": true, "will": true, "into": true, "about": true,
	"after": true, "over": true, "new": true, "more": true, "not": true, "but": true,
	"can": true, "how": true, "why": true, "what": true, "who": true, "all": true,
}

type termCount struct {
	Term string
	N    int
}

func commonTerms(results []feedResult, top int) []termCount {
	counts := map[string]int{}
	for _, r := range results {
		for _, it := range r.Items {
			for _, w := range reWord.FindAllString(strings.ToLower(it.Title), -1) {
				if !stopWords[w] {
					counts[w]++
				}
			}
		}
	}
	out := make([]termCount, 0, len(counts))
	for t, n := range counts {
		out = append(out, termCount{Term: t, N: n})
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].N != out[j].N {
			return out[i].N > out[j].N
		}
		return out[i].Term < out[j].Term
	})
	if top > 0 && len(out) > top {
		out = out[:top]
	}
	return out
}

// feedTrends fetches several feeds in parallel and returns grouped headlines
// plus common-term counts so the chat model can summarise the trend.
func feedTrends(sources []feedSource, perFeed, topTerms int) string {
	results := make([]feedResult, len(sources))
	var wg sync.WaitGroup
	for i, src := range sources {
		wg.Add(1)
		go func(i int, src feedSource) {
			defer wg.Done()
			results[i] = fetchFeedSource(src, perFeed)
		}(i, src)
	}
	wg.Wait()

	var sb strings.Builder
	sb.WriteString(fmt.Sprintf("Feed trends across %d feeds\n", len(sources)))
	total := 0
	for _, r := range results {
		if r.Err == "" {
			total += r.Total
		}
	}
	sb.WriteString(fmt.Sprintf("Headlines available: %d\n", total))
	for _, r := range results {
		sb.WriteString(fmt.Sprintf("\n## %s", r.Name))
		if r.Err != "" {
			sb.WriteString(fmt.Sprintf(" - unavailable: %s\n", r.Err))
			continue
		}
		sb.WriteString(fmt.Sprintf(" (total %d, showing %d)\n", r.Total, len(r.Items)))
		for i, it := range r.Items {
			sb.WriteString(fmt.Sprintf("%d. %s\n   %s\n", i+1, it.Title, it.Link))
		}
	}
	terms := commonTerms(results, topTerms)
	if len(terms) > 0 {
		sb.WriteString("\n## Common terms in these headlines\n")
		parts := make([]string, 0, len(terms))
		for _, t := range terms {
			parts = append(parts, fmt.Sprintf("%s (%d)", t.Term, t.N))
		}
		sb.WriteString(strings.Join(parts, ", ") + "\n")
	}
	return sb.String()
}

// ---------- AI-driven site scraper (design key from inkling) ----------

var (
	reScript      = regexp.MustCompile(`(?is)<script[^>]*>.*?</script>`)
	reStyle       = regexp.MustCompile(`(?is)<style[^>]*>.*?</style>`)
	reComment     = regexp.MustCompile(`(?s)<!--.*?-->`)
	reSpace       = regexp.MustCompile(`\s+`)
	reJSON        = regexp.MustCompile(`\{[^{}]*"xpath"[^{}]*\}`)
	reJSONObj     = regexp.MustCompile(`\{[^{}]*\}`)
	reXPathKey    = regexp.MustCompile(`"xpath"\s*:\s*"([^"]+)"`)
	reXPathsKey   = regexp.MustCompile(`"xpaths"\s*:\s*\[([^\]]*)\]`)
	reArticleLink = regexp.MustCompile(`(?is)<a\s[^>]*href=["']([^"']+)["'][^>]*>(.*?)</a>`)
	reNonWord     = regexp.MustCompile(`[^\pL\pN]+`)
)

// jsonSchemaFormat asks LM Studio for strict structured output. This is a
// widely supported OpenAI-compatible JSON Schema format, so the reply is a
// single machine-readable object rather than prose.
func jsonSchemaFormat(name string, schema map[string]any) map[string]any {
	return map[string]any{
		"type": "json_schema",
		"json_schema": map[string]any{
			"name":   name,
			"strict": true,
			"schema": schema,
		},
	}
}

var articlePatternSchema = map[string]any{
	"type": "object",
	"properties": map[string]any{
		"xpaths": map[string]any{
			"type":        "array",
			"items":       map[string]any{"type": "string"},
			"description": "Relative XPath patterns that together select every article headline link; patterns are unioned.",
		},
	},
	"required":             []string{"xpaths"},
	"additionalProperties": false,
}

var contentPatternSchema = map[string]any{
	"type": "object",
	"properties": map[string]any{
		"include": map[string]any{
			"type":        "array",
			"items":       map[string]any{"type": "string"},
			"description": "Relative XPath patterns selecting the main content container; patterns are unioned by the tool.",
		},
		"exclude": map[string]any{
			"type":        "array",
			"items":       map[string]any{"type": "string"},
			"description": "Relative XPath patterns for non-content sections; patterns are unioned by the tool. Empty array allowed.",
		},
	},
	"required":             []string{"include", "exclude"},
	"additionalProperties": false,
}

type designKey struct {
	XPaths  []string
	XPath   string // first pattern, for logs/compatibility
	RawFrom string // what the model replied (for diagnostics)
}

func fetchRenderedPage(rawURL string, args map[string]any) (string, string, error) {
	body, finalURL, probe, err := RenderPage(rawURL, pageRenderOptionsFromArgs(args))
	if err != nil {
		return "", "", err
	}
	logf("page probe: candidates=%d scripts=%d shell=%v", probe.Candidates, probe.Scripts, probe.ShellLike)
	return body, finalURL, nil
}

func fetchPage(rawURL string) (body string, finalURL string, err error) {
	client := &http.Client{Timeout: 15 * time.Second}
	req, err := http.NewRequest("GET", rawURL, nil)
	if err != nil {
		return "", "", err
	}
	req.Header.Set("User-Agent", userAgent)
	req.Header.Set("Accept", "text/html,application/xhtml+xml")
	resp, err := client.Do(req)
	if err != nil {
		return "", "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		return "", resp.Request.URL.String(), fmt.Errorf("%s returned HTTP %d", resp.Request.URL.Host, resp.StatusCode)
	}
	b, err := io.ReadAll(io.LimitReader(resp.Body, 4*1024*1024))
	if err != nil {
		return "", resp.Request.URL.String(), fmt.Errorf("read page body: %w", err)
	}
	if len(bytes.TrimSpace(b)) == 0 {
		return "", resp.Request.URL.String(), fmt.Errorf("%s returned an empty page", resp.Request.URL.Host)
	}
	return string(b), resp.Request.URL.String(), nil
}

// cleanSnippet strips scripts/styles/comments, then centers the returned
// window on the first headline markup (<h1>..<h4>) so inkling always sees a
// real article item instead of the page head/nav.
func cleanSnippet(page string, max int) string {
	s := reScript.ReplaceAllString(page, " ")
	s = reStyle.ReplaceAllString(s, " ")
	s = reComment.ReplaceAllString(s, " ")
	start := 0
	best := -1
	for _, tag := range []string{"<h1", "<h2", "<h3", "<h4"} {
		if i := strings.Index(s, tag); i >= 0 && (best < 0 || i < best) {
			best = i
		}
	}
	if best > 500 {
		start = best - 500
	}
	if start > 0 {
		s = s[start:]
	}
	s = reSpace.ReplaceAllString(s, " ")
	return cutString(s, max)
}

// articleSnippet centers the design prompt on a real article-like link rather
// than the first heading (which is often a site header/navigation on portals).
func articleSnippet(page string, max int) string {
	s := reScript.ReplaceAllString(page, " ")
	s = reStyle.ReplaceAllString(s, " ")
	s = reComment.ReplaceAllString(s, " ")
	idx := -1
	for _, m := range reArticleLink.FindAllStringSubmatchIndex(s, -1) {
		if len(m) < 6 {
			continue
		}
		txt := strings.TrimSpace(reSpace.ReplaceAllString(mustStripTags(s[m[4]:m[5]]), " "))
		if utf8.RuneCountInString(txt) < 12 {
			continue
		}
		idx = m[0]
		break
	}
	if idx < 0 {
		return cleanSnippet(page, max)
	}
	if idx > 500 {
		s = s[idx-500:]
	}
	s = reSpace.ReplaceAllString(s, " ")
	return cutString(s, max)
}

func mustStripTags(s string) string {
	doc, err := htmlquery.Parse(strings.NewReader("<div>" + s + "</div>"))
	if err != nil {
		return s
	}
	return htmlquery.InnerText(doc)
}

// pickLoadedModel returns the model to use for design probes: the
// INKLING_MCP_MODEL env var if set, otherwise the first LLM the user has
// loaded. It never loads or selects anything on its own.
func pickLoadedModel() (string, error) {
	loaded, err := loadedLLMs()
	if err != nil {
		logf("model preflight unavailable (continuing): %v", err)
		return strings.TrimSpace(os.Getenv("INKLING_MCP_MODEL")), nil
	}
	want := strings.TrimSpace(os.Getenv("INKLING_MCP_MODEL"))
	if want != "" {
		for _, id := range loaded {
			if id == want {
				return want, nil
			}
		}
		return "", fmt.Errorf("model %q (from INKLING_MCP_MODEL) is not loaded (loaded: %s). Load it yourself first - this server never auto-loads models",
			want, joinOrNone(loaded))
	}
	if len(loaded) == 0 {
		return "", fmt.Errorf("no model is loaded in LM Studio. Load one yourself first - this server never auto-loads models")
	}
	return loaded[0], nil
}

func joinOrNone(ids []string) string {
	if len(ids) == 0 {
		return "none"
	}
	return strings.Join(ids, ", ")
}

// endpointMissingError marks an LM Studio endpoint that this server build
// does not expose (e.g. /v1/completions removed) so we can fall back.
type endpointMissingError struct{ status int }

func (e *endpointMissingError) Error() string {
	return fmt.Sprintf("endpoint unavailable (HTTP %d)", e.status)
}

// designKeyWithInkling asks the loaded model for an extraction key.
//
// Primary path is the legacy /v1/completions endpoint: it bypasses the chat
// template's thinking block, so answers arrive in ~1-3s instead of ~28s
// (measured: 45 tokens vs 1100+). The reply is streamed and the connection
// cancelled the moment the JSON is complete. Chat completions is the fallback
// for servers that no longer expose /v1/completions.
func designKeyWithInkling(pageURL, snippet string) (designKey, error) {
	model, err := pickLoadedModel()
	if err != nil {
		return designKey{}, err
	}

	// Instructions come AFTER the HTML and end with an answer cue, because raw
	// completions continue text rather than following a chat conversation.
	prompt := "OUTPUT ONLY JSON. NO EXPLANATION.\n" +
		"Design XPath patterns that TOGETHER select every news article headline link (patterns are unioned). " +
		"Reply exactly: {\"xpaths\":[\"//pattern\"]}\n\n" +
		"HTML AND EXAMPLES:\n" + snippet + "\n" +
		"RULES: relative // XPath only; real article links only (not nav/section/header/footer); match the examples; use attributes from one element only. " +
		"Prefer tag names, ids and short stable attributes; do NOT use long exact @class values. " +
		"Use only simple, syntactically valid XPath predicates; close every bracket and parenthesis; avoid boolean text() expressions.\n" +
		"Answer:"

	complBody, err := json.Marshal(map[string]any{
		"model": model, "prompt": prompt, "max_tokens": 700, "temperature": 0, "stream": true,
		"response_format": jsonSchemaFormat("article_patterns", articlePatternSchema),
	})
	if err != nil {
		return designKey{}, fmt.Errorf("build design request: %w", err)
	}
	client := &http.Client{Timeout: 45 * time.Second}
	start := time.Now()
	xps, content, finish, err := streamDesign(client, lmCompletions, complBody)
	if err != nil {
		return designKey{}, fmt.Errorf("content design failed: %w", err)
	}
	logf("design: model=%s in %s, answer=%d chars, finish=%s", model, time.Since(start).Round(time.Millisecond), len(content), finish)
	return designKey{XPaths: xps, XPath: xps[0], RawFrom: content}, nil
}

// streamDesign POSTs to an LM Studio endpoint with stream:true and reads SSE
// deltas (chat: choices[].delta.content, completions: choices[].text),
// returning as soon as the xpath JSON is parseable — cancelling the context
// stops the server generating anything after the answer.
func streamDesign(client *http.Client, endpoint string, body []byte) (xpaths []string, content, finish string, err error) {
	content, finish, err = streamUntil(client, endpoint, body, func(s string) bool { return len(extractXPaths(s)) > 0 })
	if err != nil {
		return nil, "", "", err
	}
	xps := extractXPaths(content)
	if len(xps) == 0 {
		return nil, "", "", fmt.Errorf("stream ended without a usable XPath answer (finish=%q)", finish)
	}
	return xps, content, finish, nil
}

// streamUntil POSTs to an LM Studio endpoint with stream:true and reads SSE
// deltas (chat: choices[].delta.content, completions: choices[].text),
// returning as soon as ready() accepts the accumulated content. Cancelling the
// context stops the server generating anything after the answer.
func streamUntil(client *http.Client, endpoint string, body []byte, ready func(string) bool) (content, finish string, err error) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(body))
	if err != nil {
		return "", "", fmt.Errorf("build request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := client.Do(req)
	if err != nil {
		return "", "", fmt.Errorf("cannot reach LM Studio at %s (is the server running?): %w", lmEndpoint, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		raw, _ := io.ReadAll(io.LimitReader(resp.Body, 64*1024))
		if resp.StatusCode == 404 || resp.StatusCode == 405 {
			return "", "", &endpointMissingError{status: resp.StatusCode}
		}
		return "", "", fmt.Errorf("LM Studio HTTP %d: %s", resp.StatusCode, truncate(string(raw), 200))
	}

	var errObj *struct {
		Message string `json:"message"`
	}
	scanner := bufio.NewScanner(resp.Body)
	scanner.Buffer(make([]byte, 0, 64*1024), 1024*1024)
	for scanner.Scan() {
		line := scanner.Text()
		if !strings.HasPrefix(line, "data:") {
			continue
		}
		data := strings.TrimSpace(strings.TrimPrefix(line, "data:"))
		if data == "" {
			continue
		}
		if data == "[DONE]" {
			break
		}
		var chunk struct {
			Choices []struct {
				Text  string `json:"text"` // /v1/completions
				Delta struct {
					Content string `json:"content"` // /v1/chat/completions
				} `json:"delta"`
				FinishReason string `json:"finish_reason"`
			} `json:"choices"`
			Error *struct {
				Message string `json:"message"`
			} `json:"error"`
		}
		if json.Unmarshal([]byte(data), &chunk) != nil {
			continue // keep-alives / non-JSON events
		}
		if chunk.Error != nil {
			errObj = chunk.Error
			break
		}
		if len(chunk.Choices) == 0 {
			continue
		}
		if fr := chunk.Choices[0].FinishReason; fr != "" {
			finish = fr
		}
		d := chunk.Choices[0].Delta.Content
		if d == "" {
			d = chunk.Choices[0].Text
		}
		if d != "" {
			content += d
			if ready(content) {
				cancel() // answer is complete: cut off the rest of generation
				logf("stream: answer ready after %d chars, cancelled the remainder", len(content))
				return content, finish, nil
			}
		}
	}
	if errObj != nil {
		return "", "", fmt.Errorf("LM Studio error: %s", errObj.Message)
	}
	if serr := scanner.Err(); serr != nil && content == "" {
		return "", "", fmt.Errorf("stream read failed: %w", serr)
	}
	if ready(content) {
		logf("stream: final ready check passed after %d chars", len(content))
		return content, finish, nil
	}
	logf("stream answer not recognized (%d chars, finish=%s): %q", len(content), finish, content)
	return "", "", fmt.Errorf("stream ended without a usable answer (finish=%q, %d content chars)", finish, len(content))
}

// extractXPaths accepts the new multi-pattern reply and the old single-key reply.
func extractXPaths(content string) []string {
	// Structured output gives us a clean JSON object; parse it first.
	var strict struct {
		XPaths []string `json:"xpaths"`
		XPath  string   `json:"xpath"`
	}
	if err := json.Unmarshal([]byte(strings.TrimSpace(content)), &strict); err == nil {
		if len(strict.XPaths) > 0 {
			return cleanXPathList(strict.XPaths)
		}
		if strings.TrimSpace(strict.XPath) != "" {
			return []string{strings.TrimSpace(strict.XPath)}
		}
	}
	// Fallback scanner for older/repeating models that wrap JSON in prose.
	// fragile here because XPath predicates legitimately contain brackets.
	if i := strings.Index(content, `"xpaths"`); i >= 0 {
		start := strings.Index(content[i:], "[")
		if start >= 0 {
			start += i
			var arr []string
			var cur strings.Builder
			inString, escaped := false, false
			for j := start + 1; j < len(content); j++ {
				c := content[j]
				if inString {
					if escaped {
						cur.WriteByte(c)
						escaped = false
						continue
					}
					if c == '\\' {
						escaped = true
						continue
					}
					if c == '"' {
						arr = append(arr, cur.String())
						cur.Reset()
						inString = false
						continue
					}
					cur.WriteByte(c)
					continue
				}
				if c == '"' {
					inString = true
					cur.Reset()
					continue
				}
				if c == ']' {
					return cleanXPathList(arr)
				}
			}
		}
	}
	if xp := extractXPath(content); xp != "" {
		return []string{xp}
	}
	return nil
}

func normalizeForMatch(s string) string {
	return strings.TrimSpace(strings.ToLower(reNonWord.ReplaceAllString(s, " ")))
}

func cleanXPathList(in []string) []string {
	seen := map[string]bool{}
	var out []string
	for _, raw := range in {
		xp := strings.TrimSpace(raw)
		if xp == "" || seen[xp] {
			continue
		}
		seen[xp] = true
		out = append(out, xp)
		if len(out) >= 6 {
			break
		}
	}
	return out
}

func extractXPath(content string) string {
	if m := reXPathKey.FindStringSubmatch(content); m != nil {
		return strings.TrimSpace(m[1])
	}
	// JSON block without the key regex (multi-line) fallback
	if m := reJSON.FindString(content); m != "" {
		var obj struct {
			XPath string `json:"xpath"`
		}
		if err := json.Unmarshal([]byte(m), &obj); err == nil && obj.XPath != "" {
			return strings.TrimSpace(obj.XPath)
		}
	}
	return ""
}

// cssToXPath is a safety net: converts simple CSS selectors to XPath
// (//article//h2 a -> //article//h2//a, .class -> *[@class='class']).
func cssToXPath(sel string) string {
	sel = strings.TrimSpace(sel)
	if strings.HasPrefix(sel, "/") || strings.HasPrefix(sel, ".//") {
		return sel
	}
	if i := strings.Index(sel, ","); i > 0 {
		sel = sel[:i]
	}
	parts := strings.Fields(sel)
	if len(parts) == 0 {
		return ""
	}
	var sb strings.Builder
	for _, p := range parts {
		child := false
		if strings.HasPrefix(p, ">") {
			child = true
			p = p[1:]
		}
		if child && sb.Len() > 0 {
			sb.WriteString("/")
		} else {
			sb.WriteString("//")
		}
		sb.WriteString(cssStep(p))
	}
	return sb.String()
}

func cssStep(p string) string {
	// tag
	tag := "*"
	i := 0
	for i < len(p) && (isAlphaNum(p[i]) || p[i] == '-' || p[i] == '_') {
		i++
	}
	if i > 0 {
		tag = p[:i]
		if tag == "*" {
			tag = "*"
		}
	}
	p = p[i:]
	var conds []string
	for len(p) > 0 {
		switch p[0] {
		case '.':
			j := 1
			for j < len(p) && (isAlphaNum(p[j]) || p[j] == '-' || p[j] == '_') {
				j++
			}
			if j > 1 {
				conds = append(conds, fmt.Sprintf("contains(concat(' ', normalize-space(@class), ' '), ' %s ')", p[1:j]))
			}
			p = p[j:]
		case '#':
			j := 1
			for j < len(p) && (isAlphaNum(p[j]) || p[j] == '-' || p[j] == '_') {
				j++
			}
			if j > 1 {
				conds = append(conds, fmt.Sprintf("@id='%s'", p[1:j]))
			}
			p = p[j:]
		case '[':
			end := strings.IndexByte(p, ']')
			if end < 0 {
				p = ""
				break
			}
			inner := p[1:end]
			if eq := strings.Index(inner, "="); eq > 0 {
				val := strings.Trim(inner[eq+1:], `"'`)
				conds = append(conds, fmt.Sprintf("@%s='%s'", strings.TrimSpace(inner[:eq]), val))
			} else {
				conds = append(conds, "@"+strings.TrimSpace(inner))
			}
			p = p[end+1:]
		default:
			p = p[1:]
		}
	}
	if len(conds) == 0 {
		return tag
	}
	return tag + "[" + strings.Join(conds, " and ") + "]"
}

func isAlphaNum(b byte) bool {
	return (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z') || (b >= '0' && b <= '9')
}

// expandCandidates returns xp plus "mirrored" variants for the common mistake
// of guessing the wrong nesting direction, e.g. "//h3/a" -> "//a[ancestor::h3]".
func expandCandidates(xp string) []string {
	out := []string{xp}
	for _, branch := range strings.Split(xp, "|") {
		branch = strings.TrimSpace(branch)
		if !strings.HasPrefix(branch, "//") {
			continue
		}
		steps := strings.Split(branch, "/")
		// steps[0] is "" (leading //); need at least //tag/tag
		if len(steps) < 3 {
			continue
		}
		headTag := stepTag(steps[1])
		tail := steps[len(steps)-1]
		tailTag := stepTag(tail)
		if headTag == "" || tailTag != "a" || headTag == "a" {
			continue
		}
		mirror := fmt.Sprintf("//a[ancestor::%s]", headTag)
		out = append(out, mirror)
		_ = tail
	}
	return out
}

func stepTag(step string) string {
	i := 0
	for i < len(step) && isAlphaNum(step[i]) {
		i++
	}
	return step[:i]
}

func scrapeSite(rawURL string, contains string, max int, args map[string]any) (string, error) {
	t0 := time.Now()
	u := strings.TrimSpace(rawURL)
	if u == "" {
		return "", fmt.Errorf("no url given")
	}
	if !strings.HasPrefix(u, "http://") && !strings.HasPrefix(u, "https://") {
		u = "https://" + u
	}

	// No page cache: every scrape fetches the site fresh.
	page, finalURL, err := fetchRenderedPage(u, args)
	if err != nil {
		return "", fmt.Errorf("could not fetch %s: %w", u, err)
	}

	base := finalURL
	if parsed, e := url.Parse(finalURL); e == nil {
		base = parsed.Scheme + "://" + parsed.Host
	}

	doc, err := htmlquery.Parse(strings.NewReader(page))
	if err != nil {
		return "", fmt.Errorf("HTML parse failed: %v", err)
	}
	candidate := headlineCandidateCount(doc)
	examples := articleExamples(doc, 2)
	exampleMarkup := strings.Join(examples, "\n---\n")
	snippet := exampleMarkup
	if snippet == "" {
		snippet = articleSnippet(page, 1200)
	}
	logf("headline candidates on page: %d, examples=%d", candidate, len(examples))

	type hit struct{ title, url string }
	extractHits := func(nodes []*html.Node) []hit {
		seen := map[string]int{}
		var hits []hit
		for _, n := range nodes {
			a := n
			if !hasAttr(a, "href") {
				a = htmlquery.FindOne(n, ".//a[@href]")
			}
			if a == nil {
				// The key may have selected the headline INSIDE the link
				// (e.g. //a/h3): walk up a few levels to the enclosing <a>.
				p := n.Parent
				for depth := 0; p != nil && p.Type == html.ElementNode && depth < 3; depth++ {
					if hasAttr(p, "href") {
						a = p
						break
					}
					p = p.Parent
				}
			}
			if a == nil {
				continue
			}
			href := strings.TrimSpace(htmlquery.SelectAttr(a, "href"))
			text := visibleText(a)
			if href == "" || text == "" {
				continue
			}
			abs := absolute(base, href)
			if idx, ok := seen[abs]; ok {
				if utf8.RuneCountInString(text) > utf8.RuneCountInString(hits[idx].title) {
					hits[idx].title = text
				}
				continue
			}
			seen[abs] = len(hits)
			hits = append(hits, hit{title: text, url: abs})
		}
		return hits
	}

	// Merge results from multiple AI-designed patterns; dedupe by URL and keep
	// the longest (most complete) title seen for that URL.
	mergeHits := func(dst, src []hit) []hit {
		idx := map[string]int{}
		for i, h := range dst {
			idx[h.url] = i
		}
		for _, h := range src {
			if i, ok := idx[h.url]; ok {
				if utf8.RuneCountInString(h.title) > utf8.RuneCountInString(dst[i].title) {
					dst[i].title = h.title
				}
				continue
			}
			idx[h.url] = len(dst)
			dst = append(dst, h)
		}
		return dst
	}

	var xp string
	var nodes []*html.Node
	var hits []hit
	var qerr error

	// One structured design answer. If it cannot describe the page, fail clearly
	// instead of retrying or trying other tools.
	key, derr := designKeyWithInkling(finalURL, snippet)
	if derr != nil {
		return "", derr
	}
	patterns := key.XPaths
	if len(patterns) == 0 {
		return "", fmt.Errorf("model returned no extraction patterns")
	}
	var valid []string
	var firstErr error
	var lastNodes []*html.Node
	for _, raw := range patterns {
		x := strings.TrimSpace(raw)
		if !strings.HasPrefix(x, "/") {
			x = cssToXPath(x)
		}
		if x == "" || strings.HasPrefix(x, "/html") ||
			(strings.HasPrefix(x, "/") && !strings.HasPrefix(x, "//")) {
			continue
		}
		ns, perr := htmlquery.QueryAll(doc, x)
		if perr != nil {
			if firstErr == nil {
				firstErr = perr
			}
			continue
		}
		if len(ns) == 0 {
			continue
		}
		lastNodes = ns
		valid = append(valid, x)
		hits = mergeHits(hits, extractHits(ns))
	}
	if len(valid) == 0 {
		if firstErr != nil {
			return "", fmt.Errorf("all model patterns were invalid XPath: %w", firstErr)
		}
		return "", fmt.Errorf("all model patterns matched zero elements")
	}
	xp = strings.Join(valid, " | ")
	nodes, qerr = lastNodes, firstErr
	logf("design: %d valid patterns, union=%d articles", len(valid), len(hits))

	if len(nodes) == 0 {
		if qerr != nil {
			return "", fmt.Errorf("selector %q is invalid XPath: %v", xp, qerr)
		}
		return "", fmt.Errorf("selector %q matched 0 elements after retry", xp)
	}
	if len(hits) == 0 {
		return "", fmt.Errorf("selector %q matched %d elements, but none had a usable headline link (text + href) - the page may be JS-rendered or login-walled", xp, len(nodes))
	}

	totalArticles := len(hits)
	contains = strings.TrimSpace(contains)
	if contains != "" {
		needle := normalizeForMatch(contains)
		filtered := make([]hit, 0, len(hits))
		for _, h := range hits {
			if strings.Contains(normalizeForMatch(h.title), needle) || strings.Contains(normalizeForMatch(h.url), needle) {
				filtered = append(filtered, h)
			}
		}
		hits = filtered
		logf("contains=%q filtered %d -> %d articles", contains, totalArticles, len(hits))
	}
	if max > 0 && len(hits) > max {
		hits = hits[:max]
		logf("max_results=%d truncated to %d articles", max, len(hits))
	}

	var sb strings.Builder
	sb.WriteString(fmt.Sprintf("Site: %s\n", finalURL))
	sb.WriteString(fmt.Sprintf("Extraction key (xpath): %s\n", xp))
	sb.WriteString(fmt.Sprintf("Total articles: %d\n", totalArticles))
	if len(hits) < totalArticles {
		sb.WriteString(fmt.Sprintf("Showing: %d\n", len(hits)))
	}
	for i, h := range hits {
		sb.WriteString(fmt.Sprintf("\n%d. %s\n   %s\n", i+1, h.title, h.url))
	}
	logf("list_site_news done: %d articles in %s", len(hits), time.Since(t0).Round(time.Millisecond))
	return sb.String(), nil
}

// visibleText returns the human-readable headline of a link, preferring
// elements explicitly marked as a headline and stripping script/style noise.
func visibleText(n *html.Node) string {
	if h := htmlquery.FindOne(n, ".//*[@data-editable='headline']"); h != nil {
		if t := strings.TrimSpace(reSpace.ReplaceAllString(htmlquery.InnerText(h), " ")); t != "" {
			return t
		}
	}
	if h := htmlquery.FindOne(n, ".//*[contains(@class,'headline')]"); h != nil {
		if t := strings.TrimSpace(reSpace.ReplaceAllString(htmlquery.InnerText(h), " ")); t != "" {
			return t
		}
	}
	var b bytes.Buffer
	_ = html.Render(&b, n)
	s := reScript.ReplaceAllString(b.String(), " ")
	s = reStyle.ReplaceAllString(s, " ")
	s = reComment.ReplaceAllString(s, " ")
	d, err := htmlquery.Parse(strings.NewReader(s))
	if err != nil {
		return ""
	}
	return strings.TrimSpace(reSpace.ReplaceAllString(htmlquery.InnerText(d), " "))
}

// articleExamples returns outerHTML samples from the most repeated structural
// groups of links on the page. This is generic DOM evidence, not a selector list.
func articleExamples(doc *html.Node, limit int) []string {
	anchors, err := htmlquery.QueryAll(doc, "//a[@href]")
	if err != nil {
		return nil
	}
	type group struct {
		nodes []*html.Node
		chars int
	}
	groups := map[string]*group{}
	for _, a := range anchors {
		href := strings.TrimSpace(htmlquery.SelectAttr(a, "href"))
		lh := strings.ToLower(href)
		text := visibleText(a)
		if href == "" || lh == "#" || strings.HasPrefix(lh, "javascript:") ||
			strings.HasPrefix(lh, "mailto:") || utf8.RuneCountInString(text) < 12 ||
			inSemanticChrome(a) {
			continue
		}
		sig := linkSignature(a)
		if sig == "" {
			continue
		}
		g := groups[sig]
		if g == nil {
			g = &group{}
			groups[sig] = g
		}
		g.nodes = append(g.nodes, a)
		g.chars += utf8.RuneCountInString(text)
	}

	var ranked []*group
	for _, g := range groups {
		if len(g.nodes) >= 3 {
			ranked = append(ranked, g)
		}
	}
	sort.Slice(ranked, func(i, j int) bool {
		ai, aj := ranked[i].chars/len(ranked[i].nodes), ranked[j].chars/len(ranked[j].nodes)
		if ai != aj {
			return ai > aj
		}
		return len(ranked[i].nodes) > len(ranked[j].nodes)
	})

	var out []string
	for _, g := range ranked {
		if len(out) >= limit {
			break
		}
		a := g.nodes[0]
		var b bytes.Buffer
		card := a
		for p := a.Parent; p != nil; p = p.Parent {
			if p.Type == html.ElementNode && strings.EqualFold(p.Data, "article") {
				card = p
				break
			}
		}
		_ = html.Render(&b, card)
		out = append(out, cutString(b.String(), 600))
	}
	return out
}

func inSemanticChrome(n *html.Node) bool {
	for p := n; p != nil; p = p.Parent {
		if p.Type != html.ElementNode {
			continue
		}
		switch strings.ToLower(p.Data) {
		case "nav", "header", "footer", "aside":
			return true
		}
		if strings.EqualFold(nodeAttr(p, "role"), "navigation") {
			return true
		}
	}
	return false
}

// linkSignature builds a short structural signature from the link's ancestors
// (tags + literal class attributes). It contains no site-specific vocabulary.
func linkSignature(a *html.Node) string {
	p := a.Parent
	if p == nil {
		return ""
	}
	parts := []string{}
	for i := 0; p != nil && p.Type == html.ElementNode && i < 2; i++ {
		parts = append([]string{fmt.Sprintf("%s[%s]", strings.ToLower(p.Data), strings.TrimSpace(nodeAttr(p, "class")))}, parts...)
		p = p.Parent
	}
	return strings.Join(parts, "/")
}

func headlineCandidateCount(doc *html.Node) int {
	anchors, err := htmlquery.QueryAll(doc, "//a[@href]")
	if err != nil {
		return 0
	}
	n := 0
	for _, a := range anchors {
		href := strings.TrimSpace(htmlquery.SelectAttr(a, "href"))
		lh := strings.ToLower(href)
		if href == "" || lh == "#" || strings.HasPrefix(lh, "javascript:") || strings.HasPrefix(lh, "mailto:") {
			continue
		}
		if utf8.RuneCountInString(visibleText(a)) >= 12 {
			n++
		}
	}
	return n
}

// tryCandidates runs xp plus its mirrored variants and returns the first
// variant that matches at least one element.
func tryCandidates(doc *html.Node, xp string) ([]*html.Node, error) {
	var lastErr error
	for _, cand := range expandCandidates(xp) {
		nodes, err := htmlquery.QueryAll(doc, cand)
		if err != nil {
			lastErr = err
			continue
		}
		if len(nodes) > 0 {
			return nodes, nil
		}
	}
	return nil, lastErr
}

func hasAttr(n *html.Node, name string) bool {
	for _, a := range n.Attr {
		if a.Key == name {
			return true
		}
	}
	return false
}

func absolute(base, href string) string {
	href = strings.TrimSpace(href)
	if strings.HasPrefix(href, "http://") || strings.HasPrefix(href, "https://") {
		return href
	}
	u, err := url.Parse(base)
	if err != nil {
		return href
	}
	if strings.HasPrefix(href, "//") {
		return u.Scheme + ":" + href
	}
	if strings.HasPrefix(href, "/") {
		return u.Scheme + "://" + u.Host + href
	}
	return u.Scheme + "://" + u.Host + "/" + strings.TrimPrefix(href, "./")
}

// cutString truncates to at most n bytes without splitting a UTF-8 rune.
func cutString(s string, n int) string {
	if len(s) <= n {
		return s
	}
	for n > 0 && !utf8.RuneStart(s[n]) {
		n--
	}
	return s[:n] + "..."
}

func truncate(s string, n int) string {
	return cutString(s, n)
}

// logf writes a diagnostics line to stderr (MCP spec allows this; hosts
// forward it to their logs) — never to stdout, which is the JSON-RPC channel.
func logf(format string, args ...any) {
	fmt.Fprintf(os.Stderr, "%s [inkling-mcp] %s\n", time.Now().Format("15:04:05"), fmt.Sprintf(format, args...))
}

func mustJSON(v any) string {
	b, err := json.Marshal(v)
	if err != nil {
		return "<unserializable>"
	}
	return string(b)
}

// loadedLLMs asks LM Studio which LLMs are actually resident
// (GET /api/v1/models → models[].loaded_instances[].id, type "llm" only).
// It never loads anything.
func loadedLLMs() ([]string, error) {
	client := &http.Client{Timeout: 5 * time.Second}
	resp, err := client.Get("http://127.0.0.1:1234/api/v1/models")
	if err != nil {
		return nil, fmt.Errorf("cannot query LM Studio models: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		return nil, fmt.Errorf("GET /api/v1/models returned HTTP %d", resp.StatusCode)
	}
	var payload struct {
		Models []struct {
			Type            string `json:"type"`
			Key             string `json:"key"`
			LoadedInstances []struct {
				ID string `json:"id"`
			} `json:"loaded_instances"`
		} `json:"models"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 4*1024*1024)).Decode(&payload); err != nil {
		return nil, fmt.Errorf("parse models list: %w", err)
	}
	var ids []string
	for _, m := range payload.Models {
		if m.Type != "" && m.Type != "llm" {
			continue // skip embedding models
		}
		if len(m.LoadedInstances) == 0 {
			continue
		}
		id := m.Key
		if m.LoadedInstances[0].ID != "" {
			id = m.LoadedInstances[0].ID
		}
		ids = append(ids, id)
	}
	return ids, nil
}

func decodeXML(resp *http.Response, v any) error {
	body, err := io.ReadAll(io.LimitReader(resp.Body, 10*1024*1024))
	if err != nil {
		return fmt.Errorf("read feed body: %w", err)
	}
	trimmed := bytes.TrimSpace(body)
	if len(trimmed) == 0 {
		return fmt.Errorf("feed body was empty")
	}
	head := strings.ToLower(string(trimmed[:min(200, len(trimmed))]))
	if strings.Contains(head, "<!doctype html") || strings.Contains(head, "<html") {
		return fmt.Errorf("response was an HTML page, not an RSS feed (blocked or rate-limited)")
	}
	if err := xml.Unmarshal(trimmed, v); err != nil {
		return fmt.Errorf("parse feed XML: %w", err)
	}
	return nil
}

// ---------- caches ----------
//
// No caches are kept between tool calls. Every scrape and every RSS search
// starts fresh; the old design_cache.json from earlier builds is deleted at
// startup so stale per-site keys can never affect a new run.
func clearCaches() {
	if exe, err := os.Executable(); err == nil {
		_ = os.Remove(filepath.Join(filepath.Dir(exe), "design_cache.json"))
	}
	logf("no site cache is kept; every tool call starts fresh")
}

// ---------- HTML page -> Markdown ----------

type contentDesign struct {
	Includes []string
	Excludes []string
}

// extractContentDesign parses the structured include/exclude arrays. Legacy
// string replies are accepted only as single-element lists.
func extractContentDesign(content string) (contentDesign, bool) {
	trimmed := strings.TrimSpace(content)
	var arr struct {
		Include []string `json:"include"`
		Exclude []string `json:"exclude"`
	}
	if err := json.Unmarshal([]byte(trimmed), &arr); err == nil && len(arr.Include) > 0 {
		return contentDesign{Includes: arr.Include, Excludes: arr.Exclude}, true
	}
	var legacy struct {
		Include string `json:"include"`
		Exclude string `json:"exclude"`
	}
	if err := json.Unmarshal([]byte(trimmed), &legacy); err == nil && strings.TrimSpace(legacy.Include) != "" {
		return contentDesign{Includes: []string{legacy.Include}, Excludes: []string{legacy.Exclude}}, true
	}
	return contentDesign{}, false
}

// contentSnippet centers the prompt window on semantic content containers
// (<article>/<main>) when present, otherwise on a top-level heading. This is
// generic HTML semantics, not a site-specific selector.
func contentSnippet(page string, max int) string {
	s := reScript.ReplaceAllString(page, " ")
	s = reStyle.ReplaceAllString(s, " ")
	s = reComment.ReplaceAllString(s, " ")
	idx := -1
	for _, tag := range []string{"<article", "<main", "<h1", "<h2", "<h3"} {
		if i := strings.Index(s, tag); i >= 0 {
			idx = i
			break
		}
	}
	if idx > 200 {
		s = s[idx-200:]
	}
	s = reSpace.ReplaceAllString(s, " ")
	return cutString(s, max)
}

// visibleNodeText collects only human-visible text, skipping scripts/styles.
func visibleNodeText(n *html.Node) string {
	if n == nil {
		return ""
	}
	if n.Type == html.TextNode {
		return n.Data
	}
	if n.Type == html.ElementNode && mdSkipTags[strings.ToLower(n.Data)] {
		return ""
	}
	var sb strings.Builder
	for c := n.FirstChild; c != nil; c = c.NextSibling {
		sb.WriteString(visibleNodeText(c))
	}
	return sb.String()
}

type candidateStats struct {
	chars      int
	paragraphs int
	paraRatio  float64
	linkRatio  float64
}

func contentStats(n *html.Node) candidateStats {
	text := strings.TrimSpace(visibleNodeText(n))
	chars := utf8.RuneCountInString(text)
	paras, paraChars := 0, 0
	for _, p := range queryAllSafe(n, "//p") {
		t := strings.TrimSpace(visibleNodeText(p))
		l := utf8.RuneCountInString(t)
		if l >= 80 {
			paras++
			paraChars += l
		}
	}
	linkText := 0
	for _, a := range queryAllSafe(n, "//a[@href]") {
		linkText += utf8.RuneCountInString(strings.TrimSpace(visibleText(a)))
	}
	paraRatio, linkRatio := 0.0, 0.0
	if chars > 0 {
		paraRatio = float64(paraChars) / float64(chars)
		if paraRatio > 1 {
			paraRatio = 1
		}
		linkRatio = float64(linkText) / float64(chars)
		if linkRatio > 1 {
			linkRatio = 1
		}
	}
	return candidateStats{chars: chars, paragraphs: paras, paraRatio: paraRatio, linkRatio: linkRatio}
}

func contentScore(s candidateStats) int {
	score := s.paragraphs*300 + int(s.paraRatio*500)
	if s.chars > 0 {
		score += min(s.chars, 3000) / 20
	}
	score -= int(s.linkRatio * 1500) // link-heavy wrappers are navigation, not article prose
	return score
}

// bestContentNode finds the strongest article-body candidate using only generic
// DOM signals. The MCP uses it to reject a model container that is clearly a
// teaser/navigation block instead of returning silently clipped content.
func bestContentNode(doc *html.Node) (*html.Node, candidateStats) {
	nodes := queryAllSafe(doc, "//article|//main|//section|//div[@id]|//div[@class]|//*[@itemprop]")
	var best *html.Node
	var bestStats candidateStats
	bestScore := -1 << 30
	for _, n := range nodes {
		st := contentStats(n)
		score := contentScore(st)
		if score > bestScore {
			bestScore, best, bestStats = score, n, st
		}
	}
	return best, bestStats
}

// contentCandidates derives a small list of likely main-content containers from
// generic DOM evidence: visible prose, real paragraphs, and link density.
func contentCandidates(doc *html.Node, limit int) []string {
	nodes, _ := htmlquery.QueryAll(doc, "//article|//main|//section|//div[@id]|//div[@class]|//*[@itemprop]")
	type cand struct {
		xp    string
		stats candidateStats
	}
	var list []cand
	seen := map[string]bool{}
	add := func(xp string, stats candidateStats) {
		if xp == "" || seen[xp] {
			return
		}
		seen[xp] = true
		list = append(list, cand{xp: xp, stats: stats})
	}
	for _, n := range nodes {
		tag := strings.ToLower(n.Data)
		stats := contentStats(n)
		if id := strings.TrimSpace(nodeAttr(n, "id")); id != "" {
			add(fmt.Sprintf("//*[@id='%s']", id), stats)
		}
		if tag == "article" || tag == "main" || tag == "section" || nodeAttr(n, "itemprop") != "" {
			add("//"+tag, stats)
		}
		// Use the most descriptive class token for this element rather than
		// emitting every utility token from CSS frameworks.
		best := ""
		for _, cls := range strings.Fields(nodeAttr(n, "class")) {
			if len(cls) > len(best) {
				best = cls
			}
		}
		if best != "" {
			add(fmt.Sprintf("//*[contains(@class,'%s')]", strings.ReplaceAll(best, "'", "")), stats)
		}
	}
	sort.Slice(list, func(i, j int) bool {
		si, sj := contentScore(list[i].stats), contentScore(list[j].stats)
		if si != sj {
			return si > sj
		}
		return list[i].stats.chars > list[j].stats.chars
	})
	var out []string
	for i, c := range list {
		if i >= limit {
			break
		}
		out = append(out, fmt.Sprintf("%s (%d visible chars, %d paragraphs, prose %.0f%%, link density %.0f%%)",
			c.xp, c.stats.chars, c.stats.paragraphs, c.stats.paraRatio*100, c.stats.linkRatio*100))
	}
	return out
}

// contentChildEvidence lists direct children of the strongest candidate
// containers. It is generic DOM evidence so the model can avoid excluding
// real prose by guessing positional child numbers.
func contentChildEvidence(doc *html.Node, candidates []string, containers int, children int) string {
	var sb strings.Builder
	shown := 0
	for _, c := range candidates {
		if shown >= containers {
			break
		}
		xp := strings.TrimSpace(strings.SplitN(c, " (", 2)[0])
		if xp == "" {
			continue
		}
		nodes, err := htmlquery.QueryAll(doc, xp)
		if err != nil || len(nodes) == 0 {
			continue
		}
		root := nodes[0]
		for _, n := range nodes {
			if utf8.RuneCountInString(strings.TrimSpace(nodeText(n))) > utf8.RuneCountInString(strings.TrimSpace(nodeText(root))) {
				root = n
			}
		}
		sb.WriteString("CHILDREN of " + xp + ":\n")
		i := 0
		for ch := root.FirstChild; ch != nil; ch = ch.NextSibling {
			if ch.Type != html.ElementNode {
				continue
			}
			i++
			if i > children {
				break
			}
			text := strings.TrimSpace(nodeText(ch))
			attrs := ""
			if id := strings.TrimSpace(nodeAttr(ch, "id")); id != "" {
				attrs += " id=" + id
			}
			if cls := strings.TrimSpace(nodeAttr(ch, "class")); cls != "" {
				attrs += " class=" + truncate(cls, 60)
			}
			sb.WriteString(fmt.Sprintf("  div[%d] tag=%s%s chars=%d text=%q\n", i,
				ch.Data, attrs, utf8.RuneCountInString(text), truncate(text, 80)))
		}
		shown++
	}
	return sb.String()
}

func designContentKey(pageURL, snippet string, candidates []string, childEvidence string) (contentDesign, error) {
	model, err := pickLoadedModel()
	if err != nil {
		return contentDesign{}, err
	}

	prompt := "OUTPUT ONLY JSON. NO EXPLANATION.\n" +
		"Design XPath include/exclude for the MAIN CONTENT of this webpage as Markdown. " +
		"Reply exactly: {\"include\":[\"//XPath\"],\"exclude\":[]}. " +
		"include MUST be a non-empty ARRAY of relative XPaths starting with //; use multiple array elements instead of joining with |. " +
		"Choose from CANDIDATE CONTAINERS when possible (do not invent //article if it is not listed). exclude is an array and may be empty. " +
		"Exclude navigation, related stories, comments, ads and sidebars. " +
		"Prefer the narrowest container that contains the whole article body, not a layout/grid wrapper; a smaller candidate that excludes related stories is better than a larger column. " +
		"Prefer high prose % and low link density; avoid wrappers that mix many links/nav/footer with the article. " +
		"Exclude patterns must select descendants INSIDE an included container, never a container itself or its ancestors. " +
		"Use CHILD EVIDENCE: do not exclude a child that contains article prose (high text chars); exclude only small/clearly non-content children. " +
		"Return candidate XPaths exactly as written, with balanced brackets and parentheses. " +
		"Never invent positional XPaths such as //article[1]: that means an article that is the FIRST CHILD of its parent, often a teaser card, not the first article on the page. " +
		"Copy a listed candidate verbatim; never replace it with a shorter variant.\n" +
		"CANDIDATE CONTAINERS (pick include from these when possible):\n" + strings.Join(candidates, "\n") + "\n" +
		childEvidence + "\nHTML:\n" + snippet + "\nAnswer:"

	body, err := json.Marshal(map[string]any{
		"model": model, "prompt": prompt, "max_tokens": 700, "temperature": 0, "stream": true,
		"response_format": jsonSchemaFormat("content_patterns", contentPatternSchema),
	})
	if err != nil {
		return contentDesign{}, fmt.Errorf("build design request: %w", err)
	}
	client := &http.Client{Timeout: 45 * time.Second}
	start := time.Now()
	content, finish, err := streamUntil(client, lmCompletions, body, func(s string) bool {
		_, ok := extractContentDesign(s)
		return ok
	})
	if err != nil {
		return contentDesign{}, fmt.Errorf("content design failed: %w", err)
	}
	d, ok := extractContentDesign(content)
	if !ok {
		return contentDesign{}, fmt.Errorf("model returned no include/exclude JSON (finish=%s): %s", finish, truncate(content, 200))
	}
	if len(d.Includes) == 0 || strings.TrimSpace(d.Includes[0]) == "" ||
		!strings.HasPrefix(strings.TrimSpace(d.Includes[0]), "//") {
		return contentDesign{}, fmt.Errorf("model returned an unusable include XPath (finish=%s): %s", finish, truncate(content, 200))
	}
	logf("content design: model=%s in %s, include=%v exclude=%v", model, time.Since(start).Round(time.Millisecond), d.Includes, d.Excludes)
	return d, nil
}

// pageToMarkdown fetches a page, asks the loaded model for a content container
// (and exclusions), and renders just that content as Markdown. No cache.
func pageToMarkdown(rawURL string, args map[string]any) (string, error) {
	u := strings.TrimSpace(rawURL)
	if u == "" {
		return "", fmt.Errorf("no url given")
	}
	if !strings.HasPrefix(u, "http://") && !strings.HasPrefix(u, "https://") {
		u = "https://" + u
	}
	page, finalURL, err := fetchRenderedPage(u, args)
	if err != nil {
		return "", fmt.Errorf("could not fetch %s: %w", u, err)
	}
	base := finalURL
	if parsed, e := url.Parse(finalURL); e == nil {
		base = parsed.Scheme + "://" + parsed.Host
	}
	doc, err := htmlquery.Parse(strings.NewReader(page))
	if err != nil {
		return "", fmt.Errorf("HTML parse failed: %w", err)
	}
	snippet := contentSnippet(page, 3500)

	// One structured design answer. If it is unusable, report failure rather
	// than asking the model again or trying other tools.
	candidates := contentCandidates(doc, 18)
	childEvidence := contentChildEvidence(doc, candidates, 4, 8)
	d, derr := designContentKey(finalURL, snippet, candidates, childEvidence)
	if derr != nil {
		return "", derr
	}
	var allNodes []*html.Node
	var includeExprs []string
	for _, raw := range d.Includes {
		xp := strings.TrimSpace(raw)
		if !strings.HasPrefix(xp, "/") {
			xp = strings.TrimSpace(cssToXPath(xp))
		}
		if xp == "" || strings.HasPrefix(xp, "//body") || strings.HasPrefix(xp, "//html") {
			continue
		}
		ns, qerr := htmlquery.QueryAll(doc, xp)
		if qerr != nil {
			return "", fmt.Errorf("include XPath %q is invalid: %w", xp, qerr)
		}
		if len(ns) == 0 {
			continue
		}
		allNodes = append(allNodes, ns...)
		includeExprs = append(includeExprs, xp)
	}
	if len(allNodes) == 0 {
		return "", fmt.Errorf("model include XPaths matched no elements; the page layout is not supported")
	}
	// Render the most substantial included container. Extra includes from the
	// model are not blindly unioned: a wide layout wrapper or category widget
	// would dilute the article. The article heading is added generically below.
	root := allNodes[0]
	bestLen := -1
	for _, n := range allNodes {
		if l := utf8.RuneCountInString(strings.TrimSpace(visibleNodeText(n))); l > bestLen {
			bestLen, root = l, n
		}
	}
	// MCP quality gate: if a structurally better prose container exists, prefer
	// it over a model-picked teaser/header block. This is local validation of
	// the design - no model retry, no site-specific selector list.
	if best, bs := bestContentNode(doc); best != nil && bs.paragraphs >= 2 {
		if contentScore(bs) > contentScore(contentStats(root))+400 {
			logf("content design rejected low-prose container; using best generic candidate")
			root = best
		}
	}
	roots := sortRootsByDocumentOrder(doc, includeArticleHeading(doc, []*html.Node{root}))
	totalLen := 0
	for _, r := range roots {
		totalLen += utf8.RuneCountInString(strings.TrimSpace(nodeText(r)))
	}
	skippedText := 0
	skip := map[*html.Node]bool{}
	var excludeExprs []string
	for _, raw := range d.Excludes {
		xp := strings.TrimSpace(raw)
		if xp == "" {
			continue
		}
		if !strings.HasPrefix(xp, "/") {
			xp = strings.TrimSpace(cssToXPath(xp))
		}
		if !strings.HasPrefix(xp, "//") {
			continue
		}
		if xs, xerr := htmlquery.QueryAll(doc, xp); xerr == nil {
			used := false
			for _, x := range xs {
				if !isInsideAnyRoot(x, roots) {
					continue // exclude must be a strict descendant of an include
				}
				counted := false // avoid counting nested exclusions twice
				for p := x.Parent; p != nil; p = p.Parent {
					if skip[p] {
						counted = true
						break
					}
				}
				if !counted {
					skippedText += utf8.RuneCountInString(strings.TrimSpace(nodeText(x)))
				}
				skip[x] = true
				used = true
			}
			if used {
				excludeExprs = append(excludeExprs, xp)
			}
		}
	}
	if totalLen > 0 && skippedText*5 > totalLen {
		return "", fmt.Errorf("exclude patterns %v would remove %d of %d text chars from the included containers; treating this as a failed design instead of returning clipped content",
			excludeExprs, skippedText, totalLen)
	}
	md := normalizeMarkdown(renderMarkdownRoots(roots, skip, base))
	mdLen := utf8.RuneCountInString(strings.TrimSpace(md))
	if mdLen < 120 {
		return "", fmt.Errorf("include XPaths %v produced almost no readable text; the page cannot be converted cleanly", includeExprs)
	}
	logf("page_to_markdown: %d chars from %s (include=%v exclude=%v)", mdLen, finalURL, includeExprs, excludeExprs)
	return md, nil
}

var mdSkipTags = map[string]bool{
	"script": true, "style": true, "noscript": true, "template": true,
	"svg": true, "iframe": true, "form": true, "button": true,
	"input": true, "select": true, "textarea": true, "nav": true,
	"aside": true, "footer": true,
}

var reBlankLines = regexp.MustCompile(`\n{3,}`)

func isSkippedNode(n *html.Node, skip map[*html.Node]bool) bool {
	for p := n; p != nil; p = p.Parent {
		if skip[p] {
			return true
		}
	}
	return false
}

func isAncestorOf(a, n *html.Node) bool {
	if a == nil || n == nil {
		return false
	}
	for p := n.Parent; p != nil; p = p.Parent {
		if p == a {
			return true
		}
	}
	return false
}

func htmlAttr(n *html.Node, key string) string {
	for _, a := range n.Attr {
		if a.Key == key {
			return a.Val
		}
	}
	return ""
}

func collapseText(s string) string {
	return strings.TrimSpace(reSpace.ReplaceAllString(s, " "))
}

func rawNodeText(n *html.Node) string {
	if n == nil {
		return ""
	}
	if n.Type == html.TextNode {
		return n.Data
	}
	var sb strings.Builder
	for c := n.FirstChild; c != nil; c = c.NextSibling {
		sb.WriteString(rawNodeText(c))
	}
	return sb.String()
}

// nearRoot reports whether cand shares a nearby ancestor with any chosen root,
// i.e. the heading sits in the same article region rather than a sidebar.
func nearRoot(cand *html.Node, roots []*html.Node) bool {
	near := map[*html.Node]bool{}
	for _, r := range roots {
		d := 0
		for p := r.Parent; p != nil && d < 12; p, d = p.Parent, d+1 {
			near[p] = true
		}
	}
	for p := cand; p != nil; p = p.Parent {
		if near[p] {
			return true
		}
	}
	return false
}

// includeArticleHeading generically adds a small heading container when the
// model's chosen roots do not already contain the article's own h1/h2. It uses
// only DOM structure (heading text, container size/link density, proximity to
// the body root) - no site names or selectors.
func includeArticleHeading(doc *html.Node, roots []*html.Node) []*html.Node {
	if len(roots) == 0 {
		return roots
	}
	rootText := strings.ToLower(visibleNodeText(roots[0]))
	for _, r := range roots[1:] {
		rootText += " " + strings.ToLower(visibleNodeText(r))
	}
	heads := queryAllSafe(doc, "//h1")
	if len(heads) == 0 {
		heads = queryAllSafe(doc, "//h2")
	}
	for _, h := range heads {
		txt := strings.TrimSpace(visibleNodeText(h))
		l := utf8.RuneCountInString(txt)
		if l < 8 || l > 300 {
			continue
		}
		norm := strings.ToLower(reSpace.ReplaceAllString(txt, " "))
		if strings.Contains(rootText, norm) {
			continue // heading already covered by an include
		}
		var cand *html.Node
		for p := h.Parent; p != nil; p = p.Parent {
			tag := strings.ToLower(p.Data)
			if tag == "nav" || tag == "aside" || tag == "footer" {
				break
			}
			st := contentStats(p)
			if st.chars > 2500 || st.paragraphs > 1 || st.linkRatio > 0.25 {
				continue
			}
			if st.chars == 0 || float64(l)/float64(st.chars) < 0.5 {
				continue // container must be mostly the heading, not a site header
			}
			cand = p
			break
		}
		if cand == nil || isInsideAnyRoot(cand, roots) || !nearRoot(cand, roots) {
			continue
		}
		return append(roots, cand)
	}
	return roots
}

// isInsideAnyRoot reports whether n is a strict descendant of one of roots.
func isInsideAnyRoot(n *html.Node, roots []*html.Node) bool {
	if n == nil {
		return false
	}
	for _, r := range roots {
		if r != n && isAncestorOf(r, n) {
			return true
		}
	}
	return false
}

// sortRootsByDocumentOrder puts the heading container before the body even
// when it was discovered after the body container.
func sortRootsByDocumentOrder(doc *html.Node, roots []*html.Node) []*html.Node {
	idx := map[*html.Node]int{}
	i := 0
	var walk func(*html.Node)
	walk = func(n *html.Node) {
		idx[n] = i
		i++
		for c := n.FirstChild; c != nil; c = c.NextSibling {
			walk(c)
		}
	}
	walk(doc)
	sorted := append([]*html.Node(nil), roots...)
	sort.SliceStable(sorted, func(a, b int) bool { return idx[sorted[a]] < idx[sorted[b]] })
	return sorted
}

// renderMarkdownRoots renders each included node once, in order, so a separate
// headline container and body container are both kept.
func renderMarkdownRoots(roots []*html.Node, skip map[*html.Node]bool, base string) string {
	parts := make([]string, 0, len(roots))
	for _, r := range roots {
		parts = append(parts, renderMarkdown(r, skip, base))
	}
	return strings.Join(parts, "\n\n")
}

func renderMarkdown(root *html.Node, skip map[*html.Node]bool, base string) string {
	return renderNode(root, skip, base, 0)
}

func renderChildren(n *html.Node, skip map[*html.Node]bool, base string, depth int) string {
	var sb strings.Builder
	for c := n.FirstChild; c != nil; c = c.NextSibling {
		sb.WriteString(renderNode(c, skip, base, depth+1))
	}
	return sb.String()
}

func renderNode(n *html.Node, skip map[*html.Node]bool, base string, depth int) string {
	if n == nil || depth > 50 || isSkippedNode(n, skip) {
		return ""
	}
	if n.Type == html.TextNode {
		s := reSpace.ReplaceAllString(n.Data, " ")
		if s != "" && !strings.HasSuffix(s, " ") && !strings.HasSuffix(s, "\n") {
			s += " " // keep adjacent inline text from gluing words together
		}
		return s
	}
	if n.Type != html.ElementNode {
		return ""
	}
	tag := strings.ToLower(n.Data)
	if mdSkipTags[tag] {
		return ""
	}
	if tag == "br" {
		return "\n"
	}
	if tag == "img" {
		src := absolute(base, htmlAttr(n, "src"))
		if src == "" || strings.HasPrefix(strings.ToLower(src), "javascript:") ||
			strings.HasPrefix(strings.ToLower(src), "data:") {
			return "" // data URIs are usually tracking pixels/placeholders
		}
		return "![" + collapseText(htmlAttr(n, "alt")) + "](" + src + ")"
	}
	if tag == "pre" {
		t := strings.Trim(rawNodeText(n), "\n")
		if strings.TrimSpace(t) == "" {
			return ""
		}
		return "```\n" + t + "\n```\n\n"
	}

	children := renderChildren(n, skip, base, depth+1)
	switch tag {
	case "h1", "h2", "h3", "h4", "h5", "h6":
		t := collapseText(children)
		if t == "" {
			return ""
		}
		level := int(tag[1] - '0')
		return strings.Repeat("#", level) + " " + t + "\n\n"
	case "p":
		t := collapseText(children)
		if t == "" {
			return ""
		}
		return t + "\n\n"
	case "div", "section", "article", "main", "figure", "figcaption", "center":
		t := strings.TrimSpace(children)
		if t == "" {
			return ""
		}
		if strings.Contains(t, "\n") {
			return t + "\n"
		}
		return t + "\n\n"
	case "blockquote":
		t := strings.TrimSpace(children)
		if t == "" {
			return ""
		}
		lines := strings.Split(t, "\n")
		for i, l := range lines {
			lines[i] = "> " + strings.TrimSpace(l)
		}
		return strings.Join(lines, "\n") + "\n\n"
	case "ul", "ol":
		return renderMarkdownList(n, tag == "ol", skip, base, depth+1)
	case "a":
		rawHref := strings.TrimSpace(htmlAttr(n, "href"))
		if strings.HasPrefix(strings.ToLower(rawHref), "javascript:") {
			return collapseText(children)
		}
		href := absolute(base, rawHref)
		text := collapseText(children)
		if href == "" {
			return text
		}
		if text == "" {
			text = href
		}
		return "[" + text + "](" + href + ")"
	case "strong", "b":
		t := collapseText(children)
		if t == "" {
			return ""
		}
		return "**" + t + "**"
	case "em", "i":
		t := collapseText(children)
		if t == "" {
			return ""
		}
		return "*" + t + "*"
	case "code":
		t := collapseText(children)
		if t == "" {
			return ""
		}
		return "`" + t + "`"
	case "table":
		return renderMarkdownTable(n, skip, base, depth+1)
	default:
		return children
	}
}

func renderMarkdownList(n *html.Node, ordered bool, skip map[*html.Node]bool, base string, depth int) string {
	var sb strings.Builder
	i := 0
	for c := n.FirstChild; c != nil; c = c.NextSibling {
		if c.Type != html.ElementNode || strings.ToLower(c.Data) != "li" || isSkippedNode(c, skip) {
			continue
		}
		i++
		text := collapseText(renderChildren(c, skip, base, depth+1))
		if text == "" {
			continue
		}
		prefix := "- "
		if ordered {
			prefix = fmt.Sprintf("%d. ", i)
		}
		sb.WriteString(prefix + text + "\n")
	}
	if sb.Len() == 0 {
		return ""
	}
	return sb.String() + "\n"
}

func renderMarkdownTable(n *html.Node, skip map[*html.Node]bool, base string, depth int) string {
	var rows [][]string
	for c := n.FirstChild; c != nil; c = c.NextSibling {
		if c.Type != html.ElementNode || strings.ToLower(c.Data) != "tr" || isSkippedNode(c, skip) {
			continue
		}
		var cells []string
		for x := c.FirstChild; x != nil; x = x.NextSibling {
			if x.Type != html.ElementNode || isSkippedNode(x, skip) {
				continue
			}
			tag := strings.ToLower(x.Data)
			if tag == "th" || tag == "td" {
				cells = append(cells, collapseText(renderChildren(x, skip, base, depth+1)))
			}
		}
		if len(cells) > 0 {
			rows = append(rows, cells)
		}
	}
	if len(rows) == 0 {
		return ""
	}
	var sb strings.Builder
	for i, row := range rows {
		sb.WriteString("| " + strings.Join(row, " | ") + " |\n")
		if i == 0 {
			sb.WriteString("| " + strings.Repeat("--- | ", len(row)) + "\n")
		}
	}
	return sb.String() + "\n"
}

func normalizeMarkdown(s string) string {
	s = strings.ReplaceAll(s, "\r\n", "\n")
	s = reBlankLines.ReplaceAllString(s, "\n\n")
	lines := strings.Split(s, "\n")
	for i, l := range lines {
		lines[i] = strings.TrimRight(l, " \t")
	}
	return strings.TrimSpace(strings.Join(lines, "\n")) + "\n"
}

// ---------- tools ----------

var tools = []toolDef{
	{
		Name:        "search_bing_news",
		Description: "Search Bing News via its RSS feed for a keyword and return matching headlines with real article URLs (Bing redirects are decoded). No AI needed, so it is instant. Use this when the user asks to search Bing News or wants a second news source.",
		InputSchema: json.RawMessage(`{"type":"object","properties":{"query":{"type":"string","description":"Search keywords, e.g. Nepal"},"max_results":{"type":"integer","description":"Optional. Maximum headlines to return. Omit for all."}},"required":["query"]}`),
	},
	{
		Name:        "feed_trends",
		Description: "Fetch several public RSS/Atom feeds in parallel and return their latest headlines grouped by source, plus common-term counts across all titles. Use when the user asks for trends or latest news across multiple sites without one keyword (TechCrunch, BBC, Reuters, The Verge, Wired, Hacker News, NYT, etc.).",
		InputSchema: json.RawMessage(`{"type":"object","properties":{"feeds":{"type":"array","items":{"type":"string"},"description":"Optional. Feed names or URLs; omit to use the default catalog of 10 feeds."},"per_feed":{"type":"integer","description":"Optional. Maximum headlines per feed (default 8)."},"top_terms":{"type":"integer","description":"Optional. Number of common terms to count (default 15)."}}}`),
	},
	{
		Name:        "search_google_news",
		Description: "Search Google News for a keyword and return matching headlines with URLs. No AI needed, so it is instant. Use this when the user asks to search news/RSS (e.g. 'search news for Nepal').",
		InputSchema: json.RawMessage(`{"type":"object","properties":{"query":{"type":"string","description":"Search keywords, e.g. Nepal"},"max_results":{"type":"integer","description":"Optional. Maximum headlines to return (1-100). Default: 100."}},"required":["query"]}`),
	},
	{
		Name:        "list_site_news",
		Description: "Visit a news website (URL or bare domain) and list its article titles with URLs. The loaded model designs the extraction key from the HTML on the fly - no hardcoded selectors and no cache. Use this when the user asks to visit a site and list news.",
		InputSchema: json.RawMessage(`{"type":"object","properties":{"url":{"type":"string","description":"Full URL or bare domain, e.g. thehimalayantimes.com"},"contains":{"type":"string","description":"Optional keyword; keep only titles/URLs containing it (case-insensitive). Omit for all headlines."},"max_results":{"type":"integer","description":"Optional. Maximum headlines to return. Omit for all."},"render_js":{"type":"string","enum":["auto","true","false"],"description":"Optional. auto (default) probes the static DOM first and only uses Goja if needed; true forces JS; false stays static."},"wait_for":{"type":"string","description":"Optional selector/XPath/text to wait for after JS runs."},"settle_ms":{"type":"integer","description":"Optional. Quiet period after the last timer/network task (default 400)."}},"required":["url"]}`),
	},
	{
		Name:        "read_page",
		Description: "Open a URL or article and return ONLY its own main content as clean Markdown: headline, date, body text, images, lists and quotes in posting order. Navigation, related stories, comments, ads and sidebars are removed. The loaded model designs include/exclude XPaths on the fly. Use this when the user asks to open/read a page or article.",
		InputSchema: json.RawMessage(`{"type":"object","properties":{"url":{"type":"string","description":"Full URL or bare domain of the page/article to read"},"render_js":{"type":"string","enum":["auto","true","false"],"description":"Optional. auto (default) probes first; true forces Goja JS; false stays static."},"wait_for":{"type":"string","description":"Optional selector/XPath/text to wait for after JS runs."},"settle_ms":{"type":"integer","description":"Optional. Quiet period after the last timer/network task (default 400)."}},"required":["url"]}`),
	},
}

// toolAliases keeps older prompts working while the advertised names stay short
// and action-oriented. Aliases are not listed, so they cost no context.
var toolAliases = map[string]string{
	"bing_news_search":  "search_bing_news",
	"search_bing":       "search_bing_news",
	"bing_search":       "search_bing_news",
	"trending_topics":   "feed_trends",
	"analyze_feeds":     "feed_trends",
	"rss_trends":        "feed_trends",
	"multi_feed_news":   "feed_trends",
	"google_rss_search": "search_google_news",
	"search_news":       "search_google_news",
	"search_rss":        "search_google_news",
	"scrape_site":       "list_site_news",
	"list_news":         "list_site_news",
	"page_to_markdown":  "read_page",
	"read_article":      "read_page",
}

func canonicalToolName(name string) string {
	if canonical, ok := toolAliases[strings.ToLower(strings.TrimSpace(name))]; ok {
		return canonical
	}
	return strings.TrimSpace(name)
}

func argInt(args map[string]any, key string, fallback int) int {
	v, ok := args[key]
	if !ok || v == nil {
		return fallback
	}
	var n int
	switch x := v.(type) {
	case float64:
		n = int(x)
	case int:
		n = x
	case string:
		if _, err := fmt.Sscanf(x, "%d", &n); err != nil {
			return fallback
		}
	default:
		return fallback
	}
	if n < 1 {
		return fallback
	}
	return n
}

func handleToolsCall(params json.RawMessage) toolResult {
	var req struct {
		Name      string         `json:"name"`
		Arguments map[string]any `json:"arguments"`
	}
	if err := json.Unmarshal(params, &req); err != nil {
		return textResult("bad tools/call params: "+err.Error(), true)
	}
	args := req.Arguments
	if args == nil {
		args = map[string]any{}
	}
	logf("tools/call %s %s", req.Name, truncate(mustJSON(args), 300))
	name := canonicalToolName(req.Name)
	if name != strings.TrimSpace(req.Name) {
		logf("tool alias: %s -> %s", req.Name, name)
	}
	switch name {
	case "search_bing_news":
		q, _ := args["query"].(string)
		if strings.TrimSpace(q) == "" {
			if _, present := args["query"]; present {
				return textResult("argument 'query' must be a non-empty string", true)
			}
			return textResult("missing required argument: query", true)
		}
		out, err := searchBingNews(q, argInt(args, "max_results", 0))
		if err != nil {
			return textResult("search_bing_news failed: "+err.Error(), true)
		}
		return textResult(out, false)
	case "feed_trends":
		out := feedTrends(resolveFeeds(args), argInt(args, "per_feed", 8), argInt(args, "top_terms", 15))
		return textResult(out, false)
	case "search_google_news":
		q, _ := args["query"].(string)
		if strings.TrimSpace(q) == "" {
			if _, present := args["query"]; present {
				return textResult("argument 'query' must be a non-empty string", true)
			}
			return textResult("missing required argument: query", true)
		}
		out, err := googleRSSSearch(q, argInt(args, "max_results", 100))
		if err != nil {
			return textResult("search_google_news failed: "+err.Error(), true)
		}
		return textResult(out, false)
	case "list_site_news":
		raw, _ := args["url"].(string)
		if strings.TrimSpace(raw) == "" {
			raw, _ = args["site"].(string)
		}
		if strings.TrimSpace(raw) == "" {
			if _, present := args["url"]; present {
				return textResult("argument 'url' must be a non-empty string", true)
			}
			return textResult("missing required argument: url", true)
		}
		contains, _ := args["contains"].(string)
		out, err := scrapeSite(raw, contains, argInt(args, "max_results", 0), args)
		if err != nil {
			return textResult("list_site_news failed: "+err.Error(), true)
		}
		return textResult(out, false)
	case "read_page":
		raw, _ := args["url"].(string)
		if strings.TrimSpace(raw) == "" {
			raw, _ = args["site"].(string)
		}
		if strings.TrimSpace(raw) == "" {
			if _, present := args["url"]; present {
				return textResult("argument 'url' must be a non-empty string", true)
			}
			return textResult("missing required argument: url", true)
		}
		out, err := pageToMarkdown(raw, args)
		if err != nil {
			return textResult("read_page failed: "+err.Error(), true)
		}
		return textResult(out, false)
	default:
		return textResult("unknown tool: "+req.Name, true)
	}
}

func handle(req rpcRequest) (any, *rpcError) {
	switch req.Method {
	case "initialize":
		var init struct {
			ProtocolVersion string `json:"protocolVersion"`
		}
		if len(req.Params) > 0 {
			if err := json.Unmarshal(req.Params, &init); err != nil {
				return nil, &rpcError{Code: -32600, Message: "invalid initialize params: " + err.Error()}
			}
		}
		pv := init.ProtocolVersion
		if pv == "" {
			pv = "2024-11-05"
		}
		return map[string]any{
			"protocolVersion": pv,
			"capabilities":    map[string]any{"tools": map[string]any{}},
			"serverInfo":      map[string]any{"name": "inkling-scraper", "version": "1.0.0"},
		}, nil
	case "notifications/initialized", "notifications/cancelled":
		return struct{}{}, nil
	case "ping":
		return struct{}{}, nil
	case "tools/list":
		return map[string]any{"tools": tools}, nil
	case "tools/call":
		return handleToolsCall(req.Params), nil
	default:
		return nil, &rpcError{Code: -32601, Message: "method not found: " + req.Method}
	}
}

// safeHandle converts a panic inside a handler into a JSON-RPC internal
// error so one bad request can never take down the whole MCP server.
func safeHandle(req rpcRequest) (res any, rerr *rpcError) {
	defer func() {
		if r := recover(); r != nil {
			res = nil
			rerr = &rpcError{Code: -32603, Message: fmt.Sprintf("internal error: %v", r)}
			logf("panic handling %s: %v", req.Method, r)
		}
	}()
	return handle(req)
}

func main() {
	logf("ready (pid %d) - stdio JSON-RPC; no model calls at init", os.Getpid())
	clearCaches()
	scanner := bufio.NewScanner(os.Stdin)
	scanner.Buffer(make([]byte, 0, 1024*1024), 1024*1024)
	enc := json.NewEncoder(os.Stdout)
	for scanner.Scan() {
		line := bytes.TrimSpace(scanner.Bytes())
		if len(line) == 0 {
			continue
		}
		var req rpcRequest
		if err := json.Unmarshal(line, &req); err != nil {
			// The id is unknown on a parse failure, so we can only log it.
			fmt.Fprintf(os.Stderr, "bad json-rpc line: %v\n", err)
			continue
		}
		isNotification := len(req.ID) == 0
		logf("<- %s (id=%s)", req.Method, string(req.ID))
		result, rpcErr := safeHandle(req)
		if rpcErr != nil {
			logf("-> %s error %d: %s", req.Method, rpcErr.Code, rpcErr.Message)
		}
		if isNotification {
			continue
		}
		resp := rpcResponse{JSONRPC: "2.0", ID: req.ID, Result: result, Error: rpcErr}
		if resp.Result == nil && resp.Error == nil {
			resp.Result = struct{}{}
		}
		if err := enc.Encode(resp); err != nil {
			fmt.Fprintf(os.Stderr, "write response: %v\n", err)
			os.Exit(1)
		}
	}
	if err := scanner.Err(); err != nil {
		fmt.Fprintf(os.Stderr, "stdin read error: %v\n", err)
		os.Exit(1)
	}
}
