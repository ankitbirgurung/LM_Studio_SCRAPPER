package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/antchfx/htmlquery"
	"golang.org/x/net/html"
)

const (
	lmEndpoint     = "http://127.0.0.1:1234/v1/chat/completions"
	lmCompletions  = "http://127.0.0.1:1234/v1/completions"
	userAgent      = "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/120.0 Safari/537.36"
)

// Time budgets. LM Studio's MCP client times tool calls out at ~30s, so a
// tool call must stay under that: one design round (measured ~17s) plus a
// fast page fetch, and never a second design round when we're already late.
const (
	designRoundBudget = 15 * time.Second // only start another model round if we're under this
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
	Description string `xml:"description"`
	PubDate     string `xml:"pubDate"`
}

type rssFeed struct {
	Channel struct {
		Title string    `xml:"title"`
		Items []rssItem `xml:"item"`
	} `xml:"channel"`
}

func googleRSSSearch(query string) (string, error) {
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
		var sb strings.Builder
		sb.WriteString(fmt.Sprintf("Query: %s\n", query))
		sb.WriteString(fmt.Sprintf("Source: Google News RSS (%s)\n", feed.Channel.Title))
		sb.WriteString(fmt.Sprintf("Total matches: %d\n", len(feed.Channel.Items)))
		for i, it := range feed.Channel.Items {
			title := strings.TrimSpace(it.Title)
			link := strings.TrimSpace(it.Link)
			if title == "" || link == "" {
				continue
			}
			sb.WriteString(fmt.Sprintf("\n%d. %s\n   %s\n", i+1, title, link))
		}
		return sb.String(), nil
	}
	if lastErr == nil {
		lastErr = fmt.Errorf("unknown feed error")
	}
	return "", fmt.Errorf("RSS search for %q failed after %d attempts: %w", query, maxAttempts, lastErr)
}

// ---------- AI-driven site scraper (design key from inkling) ----------

var (
	reScript  = regexp.MustCompile(`(?is)<script[^>]*>.*?</script>`)
	reStyle   = regexp.MustCompile(`(?is)<style[^>]*>.*?</style>`)
	reComment = regexp.MustCompile(`(?s)<!--.*?-->`)
	reSpace   = regexp.MustCompile(`\s+`)
	reJSON     = regexp.MustCompile(`\{[^{}]*"xpath"[^{}]*\}`)
	reJSONObj  = regexp.MustCompile(`\{[^{}]*\}`)
	reXPathKey = regexp.MustCompile(`"xpath"\s*:\s*"([^"]+)"`)
)

type designKey struct {
	XPath   string
	RawFrom string // what inkling replied (for diagnostics)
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
func designKeyWithInkling(pageURL, snippet, previousXPath, failureHint string) (designKey, error) {
	model, err := pickLoadedModel()
	if err != nil {
		return designKey{}, err
	}

	// Instructions come AFTER the HTML and end with an answer cue, because raw
	// completions continue text rather than following a chat conversation.
	prompt := "Task: design an XPath that selects one news article headline link per article on this site: " + pageURL + "\n" +
		"Below is raw HTML from the homepage. Find the repeating markup that wraps each article headline: an <a href> that leads to the story and whose visible text is the headline. " +
		"The <a> may wrap a heading (<a><h3>title</h3></a>) or sit inside one (<h3><a>title</a></h3>). Do not assume a nesting - read the HTML and choose the form that actually appears.\n" +
		"\nHTML:\n" + snippet + "\n"
	if previousXPath != "" {
		prompt += fmt.Sprintf("\n%s The previous attempt %q failed. Choose a DIFFERENT structure that matches the HTML above.\n", failureHint, previousXPath)
	}
	prompt += "\nReply with ONLY one single line of JSON, no other text:\n{\"xpath\":\"XPath here\"}\n" +
		"Use a RELATIVE XPath that starts with // - never an absolute /html/... path. Use only tag names and attributes visibly present in the HTML; do not invent class names or ids.\nAnswer:"

	complBody, err := json.Marshal(map[string]any{
		"model": model, "prompt": prompt, "max_tokens": 600, "temperature": 0, "stream": true,
	})
	if err != nil {
		return designKey{}, fmt.Errorf("build design request: %w", err)
	}
	chatBody, err := json.Marshal(map[string]any{
		"model": model, "max_tokens": 2000, "temperature": 0, "stream": true,
		"messages": []map[string]string{{"role": "user", "content": prompt}},
	})
	if err != nil {
		return designKey{}, fmt.Errorf("build design request: %w", err)
	}

	endpoint, body, useCompletions := lmCompletions, complBody, true
	const maxAttempts = 2
	client := &http.Client{Timeout: 45 * time.Second}
	var lastErr error
	for attempt := 0; attempt < maxAttempts; attempt++ {
		if attempt > 0 {
			time.Sleep(300 * time.Millisecond)
		}
		start := time.Now()
		xp, content, finish, err := streamDesign(client, endpoint, body)
		var em *endpointMissingError
		if errors.As(err, &em) && useCompletions {
			logf("completions endpoint unavailable (%s) - falling back to chat completions", em)
			useCompletions, endpoint, body = false, lmEndpoint, chatBody
			attempt-- // retry on the same attempt slot
			continue
		}
		if err != nil {
			lastErr = err
			continue
		}
		logf("design round: model=%s via %s in %s, answer=%d chars, finish=%s",
			model, filepath.Base(endpoint), time.Since(start).Round(time.Millisecond), len(content), finish)
		return designKey{XPath: xp, RawFrom: content}, nil
	}
	return designKey{}, fmt.Errorf("design key failed after %d attempts: %w", maxAttempts, lastErr)
}

// streamDesign POSTs to an LM Studio endpoint with stream:true and reads SSE
// deltas (chat: choices[].delta.content, completions: choices[].text),
// returning as soon as the xpath JSON is parseable — cancelling the context
// stops the server generating anything after the answer.
func streamDesign(client *http.Client, endpoint string, body []byte) (xpath, content, finish string, err error) {
	content, finish, err = streamUntil(client, endpoint, body, func(s string) bool { return extractXPath(s) != "" })
	if err != nil {
		return "", "", "", err
	}
	return extractXPath(content), content, finish, nil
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
				Text string `json:"text"` // /v1/completions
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
		return content, finish, nil
	}
	return "", "", fmt.Errorf("stream ended without a usable answer (finish=%q, %d content chars)", finish, len(content))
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

func scrapeSite(rawURL string) (string, error) {
	t0 := time.Now()
	u := strings.TrimSpace(rawURL)
	if u == "" {
		return "", fmt.Errorf("no url given")
	}
	if !strings.HasPrefix(u, "http://") && !strings.HasPrefix(u, "https://") {
		u = "https://" + u
	}

	// No page cache: every scrape fetches the site fresh.
	page, finalURL, err := fetchPage(u)
	if err != nil {
		return "", fmt.Errorf("could not fetch %s: %v", u, err)
	}

	base := finalURL
	if parsed, e := url.Parse(finalURL); e == nil {
		base = parsed.Scheme + "://" + parsed.Host
	}
	snippet := cleanSnippet(page, 3000)

	doc, err := htmlquery.Parse(strings.NewReader(page))
	if err != nil {
		return "", fmt.Errorf("HTML parse failed: %v", err)
	}
	candidate := headlineCandidateCount(doc)
	logf("headline candidates on page: %d", candidate)

	type hit struct{ title, url string }
	extractHits := func(nodes []*html.Node) []hit {
		seen := map[string]bool{}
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
			text := reSpace.ReplaceAllString(htmlquery.InnerText(a), " ")
			text = strings.TrimSpace(text)
			if href == "" || text == "" {
				continue
			}
			abs := absolute(base, href)
			if seen[abs] {
				continue
			}
			seen[abs] = true
			hits = append(hits, hit{title: text, url: abs})
		}
		return hits
	}

	const minArticles = 5
	var xp string
	var nodes []*html.Node
	var hits []hit
	var qerr error

	// Design rounds: the model's key varies between runs, so a key that
	// matches nothing OR suspiciously few articles triggers one more round
	// with feedback — but never past the time budget (the host times
	// tool calls out at ~30s, and one round alone takes ~17s).
	// No design key is kept after this call: every scrape starts fresh.
	prevXp, prevHint := "", ""
	for round := 0; round < 2; round++ {
		if round > 0 && time.Since(t0) > designRoundBudget {
			logf("skipping design round %d: %s elapsed already", round+1, time.Since(t0).Round(time.Millisecond))
			break
		}
		key, derr := designKeyWithInkling(finalURL, snippet, prevXp, prevHint)
		if derr != nil {
			if round == 0 {
				return "", derr
			}
			break // keep the previous round's results
		}
		x := strings.TrimSpace(key.XPath)
		if x == "" {
			if round == 0 {
				return "", fmt.Errorf("model returned an empty extraction key")
			}
			break
		}
		if !strings.HasPrefix(x, "/") {
			x = cssToXPath(x)
			if strings.TrimSpace(x) == "" {
				if round == 0 {
					return "", fmt.Errorf("model returned a selector that could not be converted to XPath: %q", key.XPath)
				}
				break
			}
		}
		if strings.HasPrefix(x, "/html") || (strings.HasPrefix(x, "/") && !strings.HasPrefix(x, "//")) {
			if round == 0 {
				prevHint = "The previous xpath was an absolute path and matched nothing. Use a RELATIVE XPath starting with //, based only on tags/attributes present in the HTML."
				prevXp = x
				continue
			}
			break
		}
		xp = x
		nodes, qerr = tryCandidates(doc, xp)
		hits = extractHits(nodes)
		if len(hits) >= minArticles && !lowCoverage(len(hits), candidate) {
			break
		}
		if round == 0 {
			switch {
			case qerr != nil:
				prevHint = fmt.Sprintf("The previous xpath was invalid XPath: %v. Choose a valid one.", qerr)
			case len(hits) == 0:
				prevHint = "The previous xpath matched zero elements."
			case lowCoverage(len(hits), candidate):
				prevHint = fmt.Sprintf("The previous xpath matched only %d of about %d headline links on this page. The link may wrap the heading (<a><h3>title</h3></a>) OR be inside it (<h3><a>title</a></h3>); inspect the HTML and choose the structure that covers all articles.", len(hits), candidate)
			default:
				prevHint = fmt.Sprintf("The previous xpath matched only %d article links - far too few for a news page. Broaden it to cover every repeating article block; news pages usually mix heading levels h1/h2/h3/h4.", len(hits))
			}
			prevXp = xp
		}
	}

	if len(nodes) == 0 {
		if qerr != nil {
			return "", fmt.Errorf("selector %q is invalid XPath: %v", xp, qerr)
		}
		return "", fmt.Errorf("selector %q matched 0 elements after retry", xp)
	}
	if len(hits) == 0 {
		return "", fmt.Errorf("selector %q matched %d elements, but none had a usable headline link (text + href) - the page may be JS-rendered or login-walled", xp, len(nodes))
	}

	var sb strings.Builder
	sb.WriteString(fmt.Sprintf("Site: %s\n", finalURL))
	sb.WriteString(fmt.Sprintf("Extraction key (xpath): %s\n", xp))
	sb.WriteString(fmt.Sprintf("Total articles: %d\n", len(hits)))
	for i, h := range hits {
		sb.WriteString(fmt.Sprintf("\n%d. %s\n   %s\n", i+1, h.title, h.url))
	}
	logf("scrape_site done: %d articles in %s", len(hits), time.Since(t0).Round(time.Millisecond))
	return sb.String(), nil
}

// headlineCandidateCount counts plausible headline links on the page regardless
// of markup: anchors with meaningful text and a real href. Used purely as a
// generic coverage signal to detect a too-narrow designer key.
func headlineCandidateCount(doc *html.Node) int {
	anchors, err := htmlquery.QueryAll(doc, "//a[@href]")
	if err != nil {
		return 0
	}
	n := 0
	for _, a := range anchors {
		href := strings.TrimSpace(htmlquery.SelectAttr(a, "href"))
		lh := strings.ToLower(href)
		if href == "" || strings.HasPrefix(href, "#") || strings.HasPrefix(lh, "javascript:") || strings.HasPrefix(lh, "mailto:") {
			continue
		}
		text := strings.TrimSpace(reSpace.ReplaceAllString(htmlquery.InnerText(a), " "))
		if utf8.RuneCountInString(text) < 18 {
			continue
		}
		n++
	}
	return n
}

// lowCoverage reports whether a key matched suspiciously few links compared
// with the number of plausible headline links available on the page.
func lowCoverage(hits, candidate int) bool {
	return candidate >= 12 && hits*3 < candidate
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
			Type           string `json:"type"`
			Key            string `json:"key"`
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
	Include string
	Exclude string
}

// extractContentDesign parses {"include":"...","exclude":"..."} from a model reply.
func extractContentDesign(content string) (string, string, bool) {
	for _, m := range reJSONObj.FindAllString(content, -1) {
		var o struct {
			Include string `json:"include"`
			Exclude string `json:"exclude"`
		}
		if json.Unmarshal([]byte(m), &o) == nil && strings.TrimSpace(o.Include) != "" {
			return strings.TrimSpace(o.Include), strings.TrimSpace(o.Exclude), true
		}
	}
	return "", "", false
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

func designContentKey(pageURL, snippet, prevInclude, prevExclude, hint string) (contentDesign, error) {
	model, err := pickLoadedModel()
	if err != nil {
		return contentDesign{}, err
	}

	prompt := "Task: design XPaths that extract the MAIN CONTENT of this webpage as clean Markdown: " + pageURL + "\n" +
		"Below is raw HTML from the page. Identify the SINGLE element that holds the page's own real content (the article/post/page body: headline, date, body text, images, lists, quotes). " +
		"Reply with ONLY one line of JSON: {\"include\":\"//XPath\",\"exclude\":\"//XPath\"}. " +
		"include must select ONE container with the whole real content; prefer //article, //main, or the specific div that holds the story. " +
		"Do NOT select //body or //html, and do not include site navigation. " +
		"exclude must select elements inside the page that are NOT part of the real content (navigation, menus, related stories, comments, ads, share buttons, footers, sidebars). Use \"\" if none. " +
		"Both XPaths must start with // and use only tags/attributes visibly present in the HTML; do not invent class names or ids.\n" +
		"\nHTML:\n" + snippet + "\n"
	if prevInclude != "" {
		prompt += fmt.Sprintf("\n%s The previous attempt used include %q and exclude %q and failed. Choose a different, tighter container.\n", hint, prevInclude, prevExclude)
	}
	prompt += "\nAnswer:"

	complBody, err := json.Marshal(map[string]any{
		"model": model, "prompt": prompt, "max_tokens": 700, "temperature": 0, "stream": true,
	})
	if err != nil {
		return contentDesign{}, fmt.Errorf("build design request: %w", err)
	}
	chatBody, err := json.Marshal(map[string]any{
		"model": model, "max_tokens": 2000, "temperature": 0, "stream": true,
		"messages": []map[string]string{{"role": "user", "content": prompt}},
	})
	if err != nil {
		return contentDesign{}, fmt.Errorf("build design request: %w", err)
	}

	endpoint, body, useCompletions := lmCompletions, complBody, true
	const maxAttempts = 2
	client := &http.Client{Timeout: 45 * time.Second}
	var lastErr error
	for attempt := 0; attempt < maxAttempts; attempt++ {
		if attempt > 0 {
			time.Sleep(300 * time.Millisecond)
		}
		start := time.Now()
		content, finish, serr := streamUntil(client, endpoint, body, func(s string) bool {
			_, _, ok := extractContentDesign(s)
			return ok
		})
		var em *endpointMissingError
		if errors.As(serr, &em) && useCompletions {
			logf("completions endpoint unavailable (%s) - falling back to chat completions", em)
			useCompletions, endpoint, body = false, lmEndpoint, chatBody
			attempt--
			continue
		}
		if serr != nil {
			lastErr = serr
			continue
		}
		inc, exc, ok := extractContentDesign(content)
		if !ok {
			lastErr = fmt.Errorf("model did not return a usable include/exclude (finish=%s)", finish)
			continue
		}
		logf("content design: model=%s in %s, include=%s exclude=%s", model, time.Since(start).Round(time.Millisecond), inc, exc)
		return contentDesign{Include: inc, Exclude: exc}, nil
	}
	return contentDesign{}, fmt.Errorf("content design failed after %d attempts: %w", maxAttempts, lastErr)
}

// pageToMarkdown fetches a page, asks the loaded model for a content container
// (and exclusions), and renders just that content as Markdown. No cache.
func pageToMarkdown(rawURL string) (string, error) {
	u := strings.TrimSpace(rawURL)
	if u == "" {
		return "", fmt.Errorf("no url given")
	}
	if !strings.HasPrefix(u, "http://") && !strings.HasPrefix(u, "https://") {
		u = "https://" + u
	}
	page, finalURL, err := fetchPage(u)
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

	prevInclude, prevExclude, hint := "", "", ""
	lockedInclude := "" // set when fluff is found: keep the good container, redesign only the exclude
	for round := 0; round < 2; round++ {
		d, derr := designContentKey(finalURL, snippet, prevInclude, prevExclude, hint)
		if derr != nil {
			if round == 0 {
				return "", derr
			}
			break
		}
		include := strings.TrimSpace(d.Include)
		if !strings.HasPrefix(include, "/") {
			include = cssToXPath(include)
		}
		if lockedInclude != "" {
			include = lockedInclude
		}
		if include == "" || !strings.HasPrefix(include, "//") ||
			strings.HasPrefix(include, "//body") || strings.HasPrefix(include, "//html") {
			hint = "The previous include was not a specific content container (must start with // and not be //body or //html)."
			prevInclude, prevExclude = include, d.Exclude
			continue
		}
		exclude := strings.TrimSpace(d.Exclude)
		if exclude != "" {
			if !strings.HasPrefix(exclude, "/") {
				exclude = cssToXPath(exclude)
			}
			if !strings.HasPrefix(exclude, "//") {
				exclude = ""
			}
		}
		nodes, qerr := htmlquery.QueryAll(doc, include)
		if qerr != nil || len(nodes) == 0 {
			hint = fmt.Sprintf("The previous include matched no elements (xpath error: %v).", qerr)
			prevInclude, prevExclude = include, exclude
			continue
		}
		root := nodes[0]
		bestLen := -1
		for _, n := range nodes {
			if l := len(strings.TrimSpace(htmlquery.InnerText(n))); l > bestLen {
				bestLen, root = l, n
			}
		}
		skip := map[*html.Node]bool{}
		if exclude != "" {
			if xs, xerr := htmlquery.QueryAll(doc, exclude); xerr == nil {
				for _, x := range xs {
					skip[x] = true
				}
			}
		}
		md := normalizeMarkdown(renderMarkdown(root, skip, base))
		md, fluff := scrubMarkdown(md)
		if fluff != "" {
			if round == 0 {
				// Keep the original (richer) container and ask for a better exclude.
				lockedInclude = include
				hint = fmt.Sprintf("The rendered Markdown still contains a fluff section titled %q. Keep include %q and choose an exclude XPath that removes that whole section.", fluff, include)
				prevInclude, prevExclude = include, exclude
				continue
			}
			// final guarantee: drop only the link block, keep the article prose
			md = removeMarkdownSection(md, fluff)
			logf("removed fluff section %q from markdown", fluff)
		}
		if utf8.RuneCountInString(strings.TrimSpace(md)) < 120 {
			hint = "The previous include produced almost no readable text; choose the actual article body container."
			prevInclude, prevExclude = include, exclude
			continue
		}
		logf("page_to_markdown: %d chars from %s (include=%s exclude=%s)", utf8.RuneCountInString(md), finalURL, include, exclude)
		return md, nil
	}
	return "", fmt.Errorf("could not design a clean content extractor for %s", finalURL)
}

var mdSkipTags = map[string]bool{
	"script": true, "style": true, "noscript": true, "template": true,
	"svg": true, "iframe": true, "form": true, "button": true,
	"input": true, "select": true, "textarea": true, "nav": true,
	"aside": true, "footer": true,
}

var reBlankLines = regexp.MustCompile(`\n{3,}`)
var reURLOnly = regexp.MustCompile(`(?m)^\s*\[?https?://\S+?\]?\s*(?:\(https?://\S+\))?\s*$`)
var reIconListItem = regexp.MustCompile(`(?m)^\s*-\s*\[!\[.*?\]\(.*?\)\]\(.*?\)\s*$`)
var reImageLink = regexp.MustCompile(`\[!\[.*?\]\(.*?\)\]\([^)]*\)`)
var reTrailingDash = regexp.MustCompile(`(?m)\s+-\s*$`)
var reTagLine = regexp.MustCompile(`(?m)^\s*(\[#[^]]*\]\([^)]*\)\s*)+\s*$`)
var reFluffHeading = regexp.MustCompile(`(?im)^\s*(#{1,6})\s*(related articles?|related news|read more|recommended(?: stories| articles)?|comments?|share this|tags?|most read|popular posts?)\s*$`)
var reHeadingLevel = regexp.MustCompile(`^\s*(#{1,6})\s+(.+?)\s*$`)

// scrubMarkdown drops URL-only lines and reports a fluff section heading
// (related stories, comments, share buttons) if one is still present.
func scrubMarkdown(md string) (string, string) {
	md = reURLOnly.ReplaceAllString(md, "")
	md = reImageLink.ReplaceAllString(md, "")
	md = reIconListItem.ReplaceAllString(md, "")
	md = reTrailingDash.ReplaceAllString(md, "")
	md = reTagLine.ReplaceAllString(md, "")
	md = reBlankLines.ReplaceAllString(md, "\n\n")
	fluff := ""
	if m := reFluffHeading.FindStringSubmatch(md); len(m) > 2 {
		fluff = strings.TrimSpace(m[2])
	}
	return strings.TrimSpace(md) + "\n", fluff
}

// removeMarkdownSection deletes a fluff heading and the link/image block that
// follows it, stopping as soon as prose resumes so the article body is kept.
func removeMarkdownSection(md, title string) string {
	lines := strings.Split(md, "\n")
	start := -1
	for i, l := range lines {
		if m := reHeadingLevel.FindStringSubmatch(l); len(m) > 2 && strings.EqualFold(strings.TrimSpace(m[2]), title) {
			start = i
			break
		}
	}
	if start < 0 {
		return md
	}
	end := len(lines)
	for i := start + 1; i < len(lines); i++ {
		l := strings.TrimSpace(lines[i])
		if l == "" || strings.HasPrefix(l, "#") || strings.HasPrefix(l, "- ") ||
			strings.HasPrefix(l, "[") || strings.HasPrefix(l, "!") {
			continue
		}
		if utf8.RuneCountInString(l) > 80 {
			end = i
			break
		}
	}
	return strings.TrimSpace(strings.Join(append(lines[:start], lines[end:]...), "\n")) + "\n"
}

func isSkippedNode(n *html.Node, skip map[*html.Node]bool) bool {
	for p := n; p != nil; p = p.Parent {
		if skip[p] {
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
		if src == "" || strings.HasPrefix(strings.ToLower(src), "javascript:") {
			return ""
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
		href := absolute(base, htmlAttr(n, "href"))
		text := collapseText(children)
		if href == "" || strings.HasPrefix(strings.ToLower(href), "javascript:") {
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
		Name:        "google_rss_search",
		Description: "Search the Google News RSS/XML feed for a keyword and list every matching news title with its URL. Use this for any request to search an RSS or XML feed (e.g. 'in googleRSS search for X'). No AI involved; instant structured results.",
		InputSchema: json.RawMessage(`{"type":"object","properties":{"query":{"type":"string","description":"Search keywords, e.g. Nepal"}},"required":["query"]}`),
	},
	{
		Name:        "scrape_site",
		Description: "Visit any news website (URL or bare domain like nepalitimes.com) and list all news article titles with their URLs. The local model designs the extraction key from the page HTML on the fly, so no selectors are hardcoded and any site layout works. No cache is kept between calls or runs; each visit starts fresh.",
		InputSchema: json.RawMessage(`{"type":"object","properties":{"url":{"type":"string","description":"Full URL or bare domain, e.g. nepalitimes.com"}},"required":["url"]}`),
	},
	{
		Name:        "page_to_markdown",
		Description: "Fetch a webpage (URL or bare domain) and return ONLY its own main content as clean Markdown: the headline, date, body text, images, lists and quotes, in the order posted. The loaded model designs include/exclude XPaths on the fly, so nothing is hardcoded; navigation, related stories, comments, ads and sidebars are excluded. No cache is kept.",
		InputSchema: json.RawMessage(`{"type":"object","properties":{"url":{"type":"string","description":"Full URL or bare domain of the page/article to convert to Markdown"}},"required":["url"]}`),
	},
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
	switch req.Name {
	case "google_rss_search":
		q, _ := args["query"].(string)
		if strings.TrimSpace(q) == "" {
			if _, present := args["query"]; present {
				return textResult("argument 'query' must be a non-empty string", true)
			}
			return textResult("missing required argument: query", true)
		}
		out, err := googleRSSSearch(q)
		if err != nil {
			return textResult("google_rss_search failed: "+err.Error(), true)
		}
		return textResult(out, false)
	case "scrape_site":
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
		out, err := scrapeSite(raw)
		if err != nil {
			return textResult("scrape_site failed: "+err.Error(), true)
		}
		return textResult(out, false)
	case "page_to_markdown":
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
		out, err := pageToMarkdown(raw)
		if err != nil {
			return textResult("page_to_markdown failed: "+err.Error(), true)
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
