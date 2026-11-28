package main

import (
	"bytes"
	"fmt"
	"strings"
	"time"

	"github.com/antchfx/htmlquery"
	"github.com/dop251/goja"
	"golang.org/x/net/html"
)

// DOMRuntime exposes the existing x/net/html DOM to Goja. It never replaces
// htmlquery: scripts only mutate the same *html.Node tree that the existing
// XPath extraction pipeline later parses.
type DOMRuntime struct {
	vm           *goja.Runtime
	doc          *html.Node
	session      *BrowserSession
	profile      BrowserProfile
	nodes        map[int]*html.Node
	objs         map[int]*goja.Object
	ids          map[*html.Node]int
	nextID       int
	dirty        bool
	listeners    map[string][]goja.Callable
	console      []string
	readyState   string
	timers       map[int]*jsTimer
	timerID      int
	pending      int
	browserStart time.Time
}

func newDOMRuntime(doc *html.Node, session *BrowserSession, profile BrowserProfile) (*DOMRuntime, error) {
	vm := goja.New()
	d := &DOMRuntime{
		vm: vm, doc: doc, session: session, profile: profile,
		nodes: map[int]*html.Node{}, objs: map[int]*goja.Object{}, ids: map[*html.Node]int{},
		nextID: 1, listeners: map[string][]goja.Callable{},
		timers:       map[int]*jsTimer{},
		readyState:   "loading",
		browserStart: time.Now(),
	}
	if err := d.install(); err != nil {
		return nil, err
	}
	return d, nil
}

func (d *DOMRuntime) install() error {
	for name, fn := range map[string]func(goja.FunctionCall) goja.Value{
		"__domGetProp":      d.nativeGetProp,
		"__domSetProp":      d.nativeSetProp,
		"__domChildren":     d.nativeChildren,
		"__domAppendChild":  d.nativeAppendChild,
		"__domRemoveChild":  d.nativeRemoveChild,
		"__domInsertBefore": d.nativeInsertBefore,
		"__domRemove":       d.nativeRemove,
		"__domSetAttr":      d.nativeSetAttr,
		"__domGetAttr":      d.nativeGetAttr,
		"__domRemoveAttr":   d.nativeRemoveAttr,
		"__domAddListener":  d.nativeAddListener,
		"__domFire":         d.nativeFire,
		"__domClassList":    d.nativeClassList,
		"__domStyleGet":     d.nativeStyleGet,
		"__domStyleSet":     d.nativeStyleSet,
		"__docGet":          d.nativeDocGet,
		"__docSet":          d.nativeDocSet,
		"__domQuery":        d.nativeQuery,
		"__domById":         d.nativeByID,
		"__domByClass":      d.nativeByClass,
		"__domByTag":        d.nativeByTag,
		"__domCreate":       d.nativeCreate,
		"__domCreateText":   d.nativeCreateText,
		"__domRender":       d.nativeRender,
		"__domLog":          d.nativeLog,
	} {
		if err := d.vm.Set(name, fn); err != nil {
			return err
		}
	}

	// Accessor definitions are done in JS so we don't depend on unexported
	// goja descriptor APIs. Each node object carries a numeric __nodeId.
	_, err := d.vm.RunString(`
function __inklingDefineNode(o) {
  Object.defineProperty(o, 'innerHTML', {
    get: function(){ return __domGetProp(this, 'innerHTML'); },
    set: function(v){ __domSetProp(this, 'innerHTML', v); }
  });
  Object.defineProperty(o, 'outerHTML', { get: function(){ return __domGetProp(this, 'outerHTML'); }});
  Object.defineProperty(o, 'textContent', {
    get: function(){ return __domGetProp(this, 'textContent'); },
    set: function(v){ __domSetProp(this, 'textContent', v); }
  });
  Object.defineProperty(o, 'id', {
    get: function(){ return __domGetProp(this, 'id'); },
    set: function(v){ __domSetProp(this, 'id', v); }
  });
  Object.defineProperty(o, 'className', {
    get: function(){ return __domGetProp(this, 'className'); },
    set: function(v){ __domSetProp(this, 'className', v); }
  });
  Object.defineProperty(o, 'value', {
    get: function(){ return __domGetProp(this, 'value'); },
    set: function(v){ __domSetProp(this, 'value', v); }
  });
  Object.defineProperty(o, 'href', { get: function(){ return __domGetProp(this, 'href'); }});
  Object.defineProperty(o, 'src', { get: function(){ return __domGetProp(this, 'src'); }});
  Object.defineProperty(o, 'tagName', { get: function(){ return __domGetProp(this, 'tagName'); }});
  Object.defineProperty(o, 'nodeType', { get: function(){ return __domGetProp(this, 'nodeType'); }});
  Object.defineProperty(o, 'children', { get: function(){ return __domChildren(this); }});
  Object.defineProperty(o, 'childNodes', { get: function(){ return __domChildren(this); }});
  Object.defineProperty(o, 'classList', { get: function(){ return __domClassList(this); }});
  Object.defineProperty(o, 'style', {
    get: function(){
      var s = {};
      ['display','visibility','color','background','width','height'].forEach(function(k){
        Object.defineProperty(s, k, {
          get: function(){ return __domStyleGet(o, k); },
          set: function(v){ __domStyleSet(o, k, v); }
        });
      });
      return s;
    }
  });
  o.appendChild = function(n){ __domAppendChild(this, n); return n; };
  o.removeChild = function(n){ __domRemoveChild(this, n); return n; };
  o.insertBefore = function(n, ref){ __domInsertBefore(this, n, ref); return n; };
  o.remove = function(){ __domRemove(this); };
  o.setAttribute = function(k, v){ __domSetAttr(this, String(k), String(v)); };
  o.getAttribute = function(k){ return __domGetAttr(this, String(k)); };
  o.removeAttribute = function(k){ __domRemoveAttr(this, String(k)); };
  o.addEventListener = function(t, f){ __domAddListener(this, String(t), f); };
  o.click = function(){ __domFire(this, 'click'); };
  o.dispatchEvent = function(e){ __domFire(this, e && e.type ? e.type : String(e)); return true; };
  o.toString = function(){ return __domGetProp(this, 'outerHTML'); };
  return o;
}
`)
	if err != nil {
		return err
	}
	return d.installDocument()
}

func (d *DOMRuntime) nodeID(v goja.Value) int {
	if v == nil || goja.IsUndefined(v) || goja.IsNull(v) {
		return 0
	}
	o, ok := v.(*goja.Object)
	if !ok {
		return 0
	}
	return int(o.Get("__nodeId").ToInteger())
}

func (d *DOMRuntime) nodeByValue(v goja.Value) *html.Node {
	return d.nodes[d.nodeID(v)]
}

func (d *DOMRuntime) objectFor(n *html.Node) goja.Value {
	if n == nil {
		return goja.Null()
	}
	if id, ok := d.ids[n]; ok {
		return d.objs[id]
	}
	id := d.nextID
	d.nextID++
	d.nodes[id] = n
	d.ids[n] = id
	o := d.vm.NewObject()
	o.Set("__nodeId", id)
	d.objs[id] = o
	fn, ok := goja.AssertFunction(d.vm.Get("__inklingDefineNode"))
	if ok {
		_, _ = fn(goja.Undefined(), o)
	}
	return o
}

func (d *DOMRuntime) nodeArray(nodes []*html.Node) goja.Value {
	items := make([]interface{}, 0, len(nodes))
	for _, n := range nodes {
		items = append(items, d.objectFor(n))
	}
	return d.vm.NewArray(items...)
}

func nodeChildren(n *html.Node, elementsOnly bool) []*html.Node {
	var out []*html.Node
	for c := n.FirstChild; c != nil; c = c.NextSibling {
		if elementsOnly && c.Type != html.ElementNode {
			continue
		}
		out = append(out, c)
	}
	return out
}

func renderNodes(nodes []*html.Node) string {
	var b bytes.Buffer
	for _, n := range nodes {
		_ = html.Render(&b, n)
	}
	return b.String()
}

func nodeInnerHTML(n *html.Node) string {
	return renderNodes(nodeChildren(n, false))
}

func nodeText(n *html.Node) string {
	if n == nil {
		return ""
	}
	if n.Type == html.TextNode {
		return n.Data
	}
	var sb strings.Builder
	for c := n.FirstChild; c != nil; c = c.NextSibling {
		sb.WriteString(nodeText(c))
	}
	return sb.String()
}

func nodeAttr(n *html.Node, key string) string {
	for _, a := range n.Attr {
		if strings.EqualFold(a.Key, key) {
			return a.Val
		}
	}
	return ""
}

func setNodeAttr(n *html.Node, key, val string) {
	for i := range n.Attr {
		if strings.EqualFold(n.Attr[i].Key, key) {
			n.Attr[i].Val = val
			return
		}
	}
	n.Attr = append(n.Attr, html.Attribute{Key: key, Val: val})
}

func removeNodeAttr(n *html.Node, key string) {
	for i := range n.Attr {
		if strings.EqualFold(n.Attr[i].Key, key) {
			n.Attr = append(n.Attr[:i], n.Attr[i+1:]...)
			return
		}
	}
}

func replaceChildren(n *html.Node, nodes []*html.Node) {
	for c := n.FirstChild; c != nil; {
		next := c.NextSibling
		c.Parent = nil
		c.PrevSibling = nil
		c.NextSibling = nil
		n.FirstChild = next
		if next != nil {
			next.PrevSibling = nil
		}
		c = next
	}
	n.LastChild = nil
	for _, c := range nodes {
		n.AppendChild(c)
	}
}

func parseFragment(s string) []*html.Node {
	ctx := &html.Node{Type: html.ElementNode, Data: "div"}
	nodes, err := html.ParseFragment(strings.NewReader(s), ctx)
	if err != nil {
		return nil
	}
	for _, n := range nodes {
		n.Parent = nil
	}
	return nodes
}

func (d *DOMRuntime) nativeGetProp(call goja.FunctionCall) goja.Value {
	n := d.nodeByValue(call.Argument(0))
	prop := call.Argument(1).String()
	dirty := true
	defer func() {
		if dirty {
			d.dirty = true
		}
	}()
	switch prop {
	case "innerHTML":
		return d.vm.ToValue(nodeInnerHTML(n))
	case "outerHTML":
		var b bytes.Buffer
		_ = html.Render(&b, n)
		return d.vm.ToValue(b.String())
	case "textContent":
		return d.vm.ToValue(nodeText(n))
	case "id", "className", "value", "href", "src", "tagName":
		if n == nil {
			return goja.Null()
		}
		key := prop
		if prop == "className" {
			key = "class"
		}
		if prop == "tagName" {
			return d.vm.ToValue(strings.ToUpper(n.Data))
		}
		return d.vm.ToValue(nodeAttr(n, key))
	case "nodeType":
		if n == nil {
			return d.vm.ToValue(0)
		}
		if n.Type == html.TextNode {
			return d.vm.ToValue(3)
		}
		return d.vm.ToValue(1)
	}
	dirty = false
	return goja.Undefined()
}

func (d *DOMRuntime) nativeSetProp(call goja.FunctionCall) goja.Value {
	n := d.nodeByValue(call.Argument(0))
	prop := call.Argument(1).String()
	val := call.Argument(2).String()
	switch prop {
	case "innerHTML":
		replaceChildren(n, parseFragment(val))
	case "textContent":
		replaceChildren(n, []*html.Node{{Type: html.TextNode, Data: val}})
	case "id":
		setNodeAttr(n, "id", val)
	case "className":
		setNodeAttr(n, "class", val)
	case "value":
		setNodeAttr(n, "value", val)
	default:
		return goja.Undefined()
	}
	d.dirty = true
	return goja.Undefined()
}

func (d *DOMRuntime) nativeChildren(call goja.FunctionCall) goja.Value {
	n := d.nodeByValue(call.Argument(0))
	return d.nodeArray(nodeChildren(n, true))
}

func (d *DOMRuntime) nativeAppendChild(call goja.FunctionCall) goja.Value {
	p, c := d.nodeByValue(call.Argument(0)), d.nodeByValue(call.Argument(1))
	if p != nil && c != nil {
		if c.Parent != nil {
			c.Parent.RemoveChild(c)
		}
		p.AppendChild(c)
		d.dirty = true
	}
	return goja.Undefined()
}

func (d *DOMRuntime) nativeRemoveChild(call goja.FunctionCall) goja.Value {
	p, c := d.nodeByValue(call.Argument(0)), d.nodeByValue(call.Argument(1))
	if p != nil && c != nil {
		p.RemoveChild(c)
		d.dirty = true
	}
	return goja.Undefined()
}

func (d *DOMRuntime) nativeInsertBefore(call goja.FunctionCall) goja.Value {
	p, c, ref := d.nodeByValue(call.Argument(0)), d.nodeByValue(call.Argument(1)), d.nodeByValue(call.Argument(2))
	if p == nil || c == nil {
		return goja.Undefined()
	}
	if ref != nil && ref.Parent == p {
		p.InsertBefore(c, ref)
	} else {
		p.AppendChild(c)
	}
	d.dirty = true
	return goja.Undefined()
}

func (d *DOMRuntime) nativeRemove(call goja.FunctionCall) goja.Value {
	n := d.nodeByValue(call.Argument(0))
	if n != nil && n.Parent != nil {
		n.Parent.RemoveChild(n)
		d.dirty = true
	}
	return goja.Undefined()
}

func (d *DOMRuntime) nativeSetAttr(call goja.FunctionCall) goja.Value {
	n := d.nodeByValue(call.Argument(0))
	if n != nil {
		setNodeAttr(n, call.Argument(1).String(), call.Argument(2).String())
		d.dirty = true
	}
	return goja.Undefined()
}

func (d *DOMRuntime) nativeGetAttr(call goja.FunctionCall) goja.Value {
	n := d.nodeByValue(call.Argument(0))
	if n == nil {
		return goja.Null()
	}
	return d.vm.ToValue(nodeAttr(n, call.Argument(1).String()))
}

func (d *DOMRuntime) nativeRemoveAttr(call goja.FunctionCall) goja.Value {
	n := d.nodeByValue(call.Argument(0))
	if n != nil {
		removeNodeAttr(n, call.Argument(1).String())
		d.dirty = true
	}
	return goja.Undefined()
}

func (d *DOMRuntime) keyForNode(n *html.Node, event string) string {
	id := d.ids[n]
	return fmt.Sprintf("n%d:%s", id, event)
}

func (d *DOMRuntime) nativeAddListener(call goja.FunctionCall) goja.Value {
	n := d.nodeByValue(call.Argument(0))
	event := call.Argument(1).String()
	if fn, ok := goja.AssertFunction(call.Argument(2)); ok {
		d.listeners[d.keyForNode(n, event)] = append(d.listeners[d.keyForNode(n, event)], fn)
	}
	return goja.Undefined()
}

func (d *DOMRuntime) nativeFire(call goja.FunctionCall) goja.Value {
	n := d.nodeByValue(call.Argument(0))
	d.fireNode(n, call.Argument(1).String())
	return goja.Undefined()
}

func (d *DOMRuntime) fireNode(n *html.Node, event string) {
	key := d.keyForNode(n, event)
	fns := append([]goja.Callable(nil), d.listeners[key]...)
	d.listeners[key] = nil
	for _, fn := range fns {
		_, _ = fn(goja.Undefined(), d.vm.ToValue(event))
		_, _ = d.vm.RunString("void 0")
	}
}

func (d *DOMRuntime) nativeClassList(call goja.FunctionCall) goja.Value {
	n := d.nodeByValue(call.Argument(0))
	o := d.vm.NewObject()
	classes := func() []string {
		if n == nil {
			return nil
		}
		return strings.Fields(nodeAttr(n, "class"))
	}
	_ = o.Set("contains", func(c string) bool {
		for _, x := range classes() {
			if x == c {
				return true
			}
		}
		return false
	})
	_ = o.Set("add", func(c string) {
		if n == nil {
			return
		}
		set := map[string]bool{}
		for _, x := range classes() {
			set[x] = true
		}
		set[c] = true
		var out []string
		for x := range set {
			out = append(out, x)
		}
		setNodeAttr(n, "class", strings.Join(out, " "))
		d.dirty = true
	})
	_ = o.Set("remove", func(c string) {
		if n == nil {
			return
		}
		var out []string
		for _, x := range classes() {
			if x != c {
				out = append(out, x)
			}
		}
		setNodeAttr(n, "class", strings.Join(out, " "))
		d.dirty = true
	})
	return o
}

func (d *DOMRuntime) nativeStyleGet(call goja.FunctionCall) goja.Value {
	n := d.nodeByValue(call.Argument(0))
	prop := call.Argument(1).String()
	if n == nil {
		return goja.Null()
	}
	var out string
	for _, part := range strings.Split(nodeAttr(n, "style"), ";") {
		kv := strings.SplitN(strings.TrimSpace(part), ":", 2)
		if len(kv) == 2 && strings.EqualFold(strings.TrimSpace(kv[0]), prop) {
			out = strings.TrimSpace(kv[1])
		}
	}
	return d.vm.ToValue(out)
}

func (d *DOMRuntime) nativeStyleSet(call goja.FunctionCall) goja.Value {
	n := d.nodeByValue(call.Argument(0))
	prop, val := call.Argument(1).String(), call.Argument(2).String()
	if n != nil {
		parts := []string{}
		for _, part := range strings.Split(nodeAttr(n, "style"), ";") {
			kv := strings.SplitN(strings.TrimSpace(part), ":", 2)
			if len(kv) == 2 && !strings.EqualFold(strings.TrimSpace(kv[0]), prop) {
				parts = append(parts, strings.TrimSpace(part))
			}
		}
		parts = append(parts, prop+": "+val)
		setNodeAttr(n, "style", strings.Join(parts, "; "))
		d.dirty = true
	}
	return goja.Undefined()
}

func (d *DOMRuntime) nativeDocGet(call goja.FunctionCall) goja.Value {
	prop := call.Argument(0).String()
	switch prop {
	case "readyState":
		return d.vm.ToValue(d.readyState)
	case "title":
		if t := htmlquery.FindOne(d.doc, "//title"); t != nil {
			return d.vm.ToValue(nodeText(t))
		}
		return d.vm.ToValue("")
	case "body":
		return d.objectFor(htmlquery.FindOne(d.doc, "//body"))
	case "head":
		return d.objectFor(htmlquery.FindOne(d.doc, "//head"))
	case "documentElement":
		return d.objectFor(d.doc.FirstChild)
	case "characterSet":
		return d.vm.ToValue("UTF-8")
	case "compatMode":
		return d.vm.ToValue("CSS1Compat")
	case "location":
		return d.vm.Get("location")
	}
	return goja.Undefined()
}

func (d *DOMRuntime) nativeDocSet(call goja.FunctionCall) goja.Value {
	prop, val := call.Argument(0).String(), call.Argument(1).String()
	if prop == "title" {
		head := htmlquery.FindOne(d.doc, "//head")
		if head == nil {
			return goja.Undefined()
		}
		t := htmlquery.FindOne(head, "title")
		if t == nil {
			t = &html.Node{Type: html.ElementNode, Data: "title"}
			head.AppendChild(t)
		}
		replaceChildren(t, []*html.Node{{Type: html.TextNode, Data: val}})
		d.dirty = true
	}
	return goja.Undefined()
}

func (d *DOMRuntime) queryAll(sel string) []*html.Node {
	var out []*html.Node
	seen := map[*html.Node]bool{}
	for _, part := range strings.Split(sel, ",") {
		xp := cssToXPath(strings.TrimSpace(part))
		if xp == "" || !strings.HasPrefix(xp, "//") {
			continue
		}
		nodes, err := htmlquery.QueryAll(d.doc, xp)
		if err != nil {
			continue
		}
		for _, n := range nodes {
			if !seen[n] {
				seen[n] = true
				out = append(out, n)
			}
		}
	}
	return out
}

func (d *DOMRuntime) nativeQuery(call goja.FunctionCall) goja.Value {
	nodes := d.queryAll(call.Argument(0).String())
	firstOnly := len(call.Arguments) > 1 && call.Argument(1).ToBoolean()
	if firstOnly {
		if len(nodes) == 0 {
			return goja.Null()
		}
		return d.objectFor(nodes[0])
	}
	return d.nodeArray(nodes)
}

func (d *DOMRuntime) nativeByID(call goja.FunctionCall) goja.Value {
	id := call.Argument(0).String()
	nodes, _ := htmlquery.QueryAll(d.doc, "//*[@id]")
	for _, n := range nodes {
		if nodeAttr(n, "id") == id {
			return d.objectFor(n)
		}
	}
	return goja.Null()
}

func (d *DOMRuntime) nativeByClass(call goja.FunctionCall) goja.Value {
	cls := call.Argument(0).String()
	var out []*html.Node
	nodes, _ := htmlquery.QueryAll(d.doc, "//*[@class]")
	for _, n := range nodes {
		for _, c := range strings.Fields(nodeAttr(n, "class")) {
			if c == cls {
				out = append(out, n)
				break
			}
		}
	}
	return d.nodeArray(out)
}

func (d *DOMRuntime) nativeByTag(call goja.FunctionCall) goja.Value {
	tag := strings.ToLower(call.Argument(0).String())
	nodes, _ := htmlquery.QueryAll(d.doc, "//"+tag)
	return d.nodeArray(nodes)
}

func (d *DOMRuntime) nativeCreate(call goja.FunctionCall) goja.Value {
	tag := strings.ToLower(call.Argument(0).String())
	if tag == "" {
		return goja.Null()
	}
	return d.objectFor(&html.Node{Type: html.ElementNode, Data: tag})
}

func (d *DOMRuntime) nativeCreateText(call goja.FunctionCall) goja.Value {
	return d.objectFor(&html.Node{Type: html.TextNode, Data: call.Argument(0).String()})
}

func (d *DOMRuntime) nativeRender(call goja.FunctionCall) goja.Value {
	n := d.nodeByValue(call.Argument(0))
	if n == nil {
		return d.vm.ToValue("")
	}
	var b bytes.Buffer
	_ = html.Render(&b, n)
	return d.vm.ToValue(b.String())
}

func (d *DOMRuntime) nativeLog(call goja.FunctionCall) goja.Value {
	parts := make([]string, 0, len(call.Arguments))
	for _, a := range call.Arguments {
		parts = append(parts, a.String())
	}
	d.console = append(d.console, strings.Join(parts, " "))
	return goja.Undefined()
}

func (d *DOMRuntime) installDocument() error {
	docObj := d.vm.NewObject()
	meta := map[string]func(goja.FunctionCall) goja.Value{
		"querySelector":          d.nativeQuery,
		"querySelectorAll":       d.nativeQuery,
		"getElementById":         d.nativeByID,
		"getElementsByClassName": d.nativeByClass,
		"getElementsByTagName":   d.nativeByTag,
		"createElement":          d.nativeCreate,
		"createTextNode":         d.nativeCreateText,
		"addEventListener":       d.nativeDocAddListener,
	}
	for k, v := range meta {
		if err := docObj.Set(k, v); err != nil {
			return err
		}
	}
	if err := d.vm.Set("document", docObj); err != nil {
		return err
	}
	_, err := d.vm.RunString(`
(function(doc){
  ['body','head','documentElement','title','readyState','characterSet','compatMode','location'].forEach(function(k){
    Object.defineProperty(doc, k, {
      configurable: true,
      get: function(){ return __docGet(k); },
      set: k === 'title' ? function(v){ __docSet('title', String(v)); } : undefined
    });
  });
})(document);
`)
	if err != nil {
		return err
	}
	if err := d.vm.Set("window", d.vm.GlobalObject()); err != nil {
		return err
	}
	return nil
}

func (d *DOMRuntime) nativeDocAddListener(call goja.FunctionCall) goja.Value {
	event := call.Argument(0).String()
	if fn, ok := goja.AssertFunction(call.Argument(1)); ok {
		key := "document:" + event
		d.listeners[key] = append(d.listeners[key], fn)
	}
	return goja.Undefined()
}

func (d *DOMRuntime) fireDocument(event string) {
	key := "document:" + event
	fns := append([]goja.Callable(nil), d.listeners[key]...)
	d.listeners[key] = nil
	for _, fn := range fns {
		_, _ = fn(goja.Undefined(), d.vm.ToValue(event))
		_, _ = d.vm.RunString("void 0")
	}
}

func (d *DOMRuntime) serialize() string {
	var b bytes.Buffer
	_ = html.Render(&b, d.doc)
	return b.String()
}
