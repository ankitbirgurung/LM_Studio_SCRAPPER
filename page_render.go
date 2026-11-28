package main

import (
	"encoding/json"
	"fmt"
	htmlstd "html"
	"net/http"
	"strings"
	"time"

	"github.com/antchfx/htmlquery"
	"golang.org/x/net/html"
)

// PageRenderOptions controls the smart static/JS decision.
type PageRenderOptions struct {
	Mode      string // auto | true | false
	WaitFor   string // selector, XPath, or text substring
	SettleMS  int
	TimeoutMS int
	Profile   BrowserProfile
}

func DefaultPageRenderOptions() PageRenderOptions {
	return PageRenderOptions{
		Mode: "auto", SettleMS: 400, TimeoutMS: 8000, Profile: DefaultBrowserProfile(),
	}
}

func pageRenderOptionsFromArgs(args map[string]any) PageRenderOptions {
	o := DefaultPageRenderOptions()
	if v, ok := args["render_js"]; ok && v != nil {
		switch x := v.(type) {
		case bool:
			if x {
				o.Mode = "true"
			} else {
				o.Mode = "false"
			}
		case string:
			s := strings.ToLower(strings.TrimSpace(x))
			if s == "true" || s == "false" || s == "auto" {
				o.Mode = s
			}
		}
	}
	if v, ok := args["wait_for"].(string); ok {
		o.WaitFor = strings.TrimSpace(v)
	}
	if v, ok := args["settle_ms"]; ok {
		if n, ok := intValue(v); ok && n >= 0 {
			o.SettleMS = n
		}
	}
	if v, ok := args["timeout_ms"]; ok {
		if n, ok := intValue(v); ok && n > 0 {
			o.TimeoutMS = n
		}
	}
	return o
}

func intValue(v any) (int, bool) {
	switch x := v.(type) {
	case int:
		return x, true
	case float64:
		return int(x), true
	case string:
		var n int
		if _, err := fmt.Sscanf(x, "%d", &n); err == nil {
			return n, true
		}
	}
	return 0, false
}

func queryAllSafe(n *html.Node, xp string) []*html.Node {
	nodes, _ := htmlquery.QueryAll(n, xp)
	return nodes
}

// SiteProbe is a lightweight description of the static DOM.
type SiteProbe struct {
	Bytes           int
	Title           string
	Candidates      int
	Scripts         int
	InlineScripts   int
	ExternalScripts int
	Stylesheets     int
	ShellLike       bool
	TextLength      int
}

func probeSite(doc *html.Node, body []byte) SiteProbe {
	p := SiteProbe{Bytes: len(body)}
	if t := htmlquery.FindOne(doc, "//title"); t != nil {
		p.Title = strings.TrimSpace(nodeText(t))
	}
	p.Candidates = headlineCandidateCount(doc)
	p.TextLength = len(strings.TrimSpace(nodeText(doc)))
	for _, s := range queryAllSafe(doc, "//script") {
		p.Scripts++
		if nodeAttr(s, "src") != "" {
			p.ExternalScripts++
		} else if strings.TrimSpace(nodeText(s)) != "" {
			p.InlineScripts++
		}
	}
	p.Stylesheets = len(queryAllSafe(doc, "//link[@rel='stylesheet']"))
	p.ShellLike = p.Candidates < 5 && (p.Scripts > 0 || p.TextLength < 200 ||
		len(queryAllSafe(doc, "//*[@id='root' or @id='app' or @id='__next']")) > 0)
	return p
}

func extractUseJS(content string) (bool, string, bool) {
	for _, m := range reJSONObj.FindAllString(content, -1) {
		var o struct {
			UseJS  bool   `json:"use_js"`
			Reason string `json:"reason"`
		}
		if json.Unmarshal([]byte(m), &o) == nil {
			return o.UseJS, o.Reason, true
		}
	}
	return false, "", false
}

// decideNeedsJS asks the loaded model only when the static probe is ambiguous.
// If no model is available it falls back to a conservative heuristic.
func decideNeedsJS(p SiteProbe, snippet string) (bool, string) {
	model, err := pickLoadedModel()
	if err != nil {
		return p.ShellLike || (p.Candidates == 0 && p.Scripts > 0), "model unavailable; heuristic decision"
	}
	prompt := "Task: decide whether this webpage needs JavaScript execution before extracting its content.\n" +
		fmt.Sprintf("Static DOM stats: bytes=%d, candidateHeadlineLinks=%d, scripts=%d (inline=%d external=%d), stylesheets=%d, textChars=%d, shellLike=%v, title=%q\n",
			p.Bytes, p.Candidates, p.Scripts, p.InlineScripts, p.ExternalScripts, p.Stylesheets, p.TextLength, p.ShellLike, p.Title) +
		"\nHTML snippet:\n" + snippet +
		"\nReply with ONLY one line of JSON: {\"use_js\":true,\"reason\":\"short reason\"}.\n" +
		"Use use_js=true if the visible content is missing from this HTML and scripts/API calls populate it. " +
		"Use use_js=false if the HTML already contains the real article/list content.\nAnswer:"

	body, _ := json.Marshal(map[string]any{
		"model": model, "prompt": prompt, "max_tokens": 300, "temperature": 0, "stream": true,
	})
	client := &http.Client{Timeout: 30 * time.Second}
	content, _, err := streamUntil(client, lmCompletions, body, func(s string) bool {
		_, _, ok := extractUseJS(s)
		return ok
	})
	if err != nil {
		return p.ShellLike || (p.Candidates == 0 && p.Scripts > 0), "decision call failed: " + err.Error()
	}
	use, reason, ok := extractUseJS(content)
	if !ok {
		return p.ShellLike, "decision reply unusable"
	}
	return use, reason
}

func renderReady(d *DOMRuntime, waitFor string, baseline int) bool {
	if waitFor == "" {
		return false
	}
	w := strings.TrimSpace(waitFor)
	if strings.HasPrefix(w, "//") {
		nodes, err := htmlquery.QueryAll(d.doc, w)
		return err == nil && len(nodes) > 0
	}
	xp := cssToXPath(w)
	if strings.HasPrefix(xp, "//") {
		nodes, err := htmlquery.QueryAll(d.doc, xp)
		if err == nil && len(nodes) > 0 {
			return true
		}
	}
	return strings.Contains(nodeText(d.doc), w)
}

// jsonArticlePage uses a CMS-declared JSON representation of the article when
// the static HTML has no prose body. The link is discovered from the page itself
// (<link rel="alternate" type="application/json">), so this is a generic CMS
// convention, not a site-specific selector or hardcoded endpoint.
func jsonArticlePage(doc *html.Node, session *BrowserSession, referer string) (string, bool) {
	for _, l := range queryAllSafe(doc, "//link") {
		typ := strings.ToLower(strings.TrimSpace(nodeAttr(l, "type")))
		rel := strings.ToLower(strings.TrimSpace(nodeAttr(l, "rel")))
		href := strings.TrimSpace(nodeAttr(l, "href"))
		if !strings.Contains(typ, "json") || !strings.Contains(rel, "alternate") || href == "" {
			continue
		}
		data, status, _, err := session.get(session.resolve(href), referer)
		if err != nil || status != http.StatusOK {
			continue
		}
		var obj struct {
			Title struct {
				Rendered string `json:"rendered"`
			} `json:"title"`
			Content struct {
				Rendered string `json:"rendered"`
			} `json:"content"`
		}
		if json.Unmarshal(data, &obj) != nil {
			continue
		}
		content := strings.TrimSpace(obj.Content.Rendered)
		cdoc, perr := htmlquery.Parse(strings.NewReader(content))
		if perr != nil || cdoc == nil || len([]rune(strings.TrimSpace(visibleNodeText(cdoc)))) < 400 {
			continue
		}
		title := ""
		if tdoc, terr := htmlquery.Parse(strings.NewReader(obj.Title.Rendered)); terr == nil {
			title = strings.TrimSpace(visibleNodeText(tdoc))
		}
		page := "<!DOCTYPE html><html><body><article><h1>" + htmlstd.EscapeString(title) +
			"</h1>" + content + "</article></body></html>"
		logf("recovered article body from page-declared JSON representation (%d chars)", len([]rune(content)))
		return page, true
	}
	return "", false
}

// needsJSForMissingProse detects article pages whose static HTML has a real
// headline but no substantial prose container - the body is injected at runtime.
// It uses only generic DOM signals, never site names or selectors.
func needsJSForMissingProse(doc *html.Node) bool {
	if len(queryAllSafe(doc, "//script")) == 0 {
		return false
	}
	hasHeading := false
	for _, h := range queryAllSafe(doc, "//h1") {
		if len([]rune(strings.TrimSpace(visibleNodeText(h)))) >= 8 {
			hasHeading = true
			break
		}
	}
	if !hasHeading {
		return false
	}
	best, st := bestContentNode(doc)
	return best == nil || st.chars < 400
}

// RenderPage performs the smart fetch: static probe -> optional AI decision ->
// optional Goja rendering. Static pages are returned byte-for-byte unchanged.
func RenderPage(rawURL string, opts PageRenderOptions) (body string, finalURL string, probe SiteProbe, err error) {
	session, err := newBrowserSession(opts.Profile)
	if err != nil {
		return "", "", probe, err
	}
	data, status, finalURL, err := session.get(rawURL, "")
	if err != nil {
		return "", "", probe, err
	}
	if status != http.StatusOK {
		return "", finalURL, probe, fmt.Errorf("%s returned HTTP %d", rawURL, status)
	}
	if len(strings.TrimSpace(string(data))) == 0 {
		return "", finalURL, probe, fmt.Errorf("%s returned an empty page", rawURL)
	}
	doc, err := htmlquery.Parse(strings.NewReader(string(data)))
	if err != nil {
		return "", finalURL, probe, fmt.Errorf("HTML parse failed: %w", err)
	}
	probe = probeSite(doc, data)

	missingProse := opts.Mode != "false" && needsJSForMissingProse(doc)
	if missingProse {
		if page, ok := jsonArticlePage(doc, session, finalURL); ok {
			return page, finalURL, probe, nil
		}
	}
	useJS := false
	switch opts.Mode {
	case "true":
		useJS = len(queryAllSafe(doc, "//script")) > 0
	case "false":
		useJS = false
	default:
		if missingProse {
			useJS = true
		} else if probe.Candidates >= 5 && !probe.ShellLike {
			useJS = false
		} else {
			useJS, _ = decideNeedsJS(probe, contentSnippet(string(data), 2500))
		}
	}
	if !useJS {
		return string(data), finalURL, probe, nil
	}

	session.setBase(finalURL)
	d, err := newDOMRuntime(doc, session, opts.Profile)
	if err != nil {
		return "", finalURL, probe, fmt.Errorf("JS runtime setup failed: %w", err)
	}
	if err := d.installBrowserAPIs(); err != nil {
		return "", finalURL, probe, fmt.Errorf("JS browser APIs failed: %w", err)
	}

	d.vm.SetMaxCallStackSize(1000)
	jsBudget := time.AfterFunc(opts.Profile.MaxJS, func() {
		d.vm.Interrupt(fmt.Errorf("JavaScript execution budget exceeded"))
	})
	defer jsBudget.Stop()

	// Fetch stylesheets to keep the session/cookie flow realistic. No CSS
	// layout engine is applied.
	for _, l := range queryAllSafe(doc, "//link") {
		rel := strings.ToLower(nodeAttr(l, "rel"))
		href := nodeAttr(l, "href")
		if strings.Contains(rel, "stylesheet") && href != "" {
			_, _, _, _ = session.resource(session.resolve(href), finalURL)
		}
	}

	// Execute scripts in document order. Goja has no module loader; module
	// scripts are skipped and reported as a limitation.
	var scriptErrs []string
	scripts := queryAllSafe(doc, "//script")
	if len(scripts) > opts.Profile.MaxScripts {
		scriptErrs = append(scriptErrs, fmt.Sprintf("script limit %d exceeded", opts.Profile.MaxScripts))
		scripts = scripts[:opts.Profile.MaxScripts]
	}
	scriptBytes := int64(0)
	for _, s := range scripts {
		typ := strings.ToLower(strings.TrimSpace(nodeAttr(s, "type")))
		if typ != "" && typ != "text/javascript" && typ != "application/javascript" {
			scriptErrs = append(scriptErrs, "unsupported script type: "+typ)
			continue
		}
		code := nodeText(s)
		if src := nodeAttr(s, "src"); src != "" {
			b, st, _, e := session.resource(session.resolve(src), finalURL)
			if e != nil || st != http.StatusOK {
				scriptErrs = append(scriptErrs, fmt.Sprintf("script %s: HTTP %d / %v", src, st, e))
				continue
			}
			code = string(b)
		}
		if strings.TrimSpace(code) == "" {
			continue
		}
		if int64(len(code)) > opts.Profile.MaxScriptBytes || scriptBytes+int64(len(code)) > opts.Profile.MaxScriptBytes {
			scriptErrs = append(scriptErrs, "script byte budget exceeded")
			continue
		}
		scriptBytes += int64(len(code))
		if _, e := d.vm.RunString(code); e != nil {
			scriptErrs = append(scriptErrs, e.Error())
		}
	}

	d.readyState = "interactive"
	d.fireDocument("DOMContentLoaded")
	settle := time.Duration(opts.SettleMS) * time.Millisecond
	timeout := time.Duration(opts.TimeoutMS) * time.Millisecond
	d.pumpTimers(func() bool { return renderReady(d, opts.WaitFor, probe.Candidates) }, settle, timeout)
	d.readyState = "complete"
	d.fireDocument("load")
	d.fireNode(nil, "load")
	if len(scriptErrs) > 0 {
		logf("js render warnings: %s", strings.Join(scriptErrs, " | "))
	}

	if d.dirty {
		return d.serialize(), finalURL, probe, nil
	}
	return string(data), finalURL, probe, nil
}
