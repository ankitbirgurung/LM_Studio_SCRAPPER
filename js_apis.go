package main

import (
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/dop251/goja"
	"golang.org/x/net/html"
)

type jsTimer struct {
	id       int
	fn       goja.Callable
	due      time.Time
	interval time.Duration
}

func (d *DOMRuntime) installBrowserAPIs() error {
	_ = d.vm.Set("__ua", d.profile.UserAgent)
	_ = d.vm.Set("__lang", d.profile.Language)
	_ = d.vm.Set("__platform", d.profile.Platform)
	_ = d.vm.Set("__href", d.session.resolve(""))
	natives := map[string]func(goja.FunctionCall) goja.Value{
		"__inkling_fetch":       d.nativeFetch,
		"__inkling_xhr":         d.nativeXHR,
		"__inkling_setTimeout":  d.nativeSetTimeout,
		"__inkling_setInterval": d.nativeSetInterval,
		"__inkling_clearTimer":  d.nativeClearTimer,
		"__browserGet":          d.nativeBrowserGet,
		"__storageOp":           d.nativeStorageOp,
		"__computedStyle":       d.nativeComputedStyle,
	}
	for k, v := range natives {
		if err := d.vm.Set(k, v); err != nil {
			return err
		}
	}
	_, err := d.vm.RunString(`
// fetch(): Promise-based wrapper around the Go HTTP bridge.
window.fetch = function(url, opts) {
  return new Promise(function(resolve, reject) {
    __inkling_fetch(String(url), opts || {}, function(status, body) {
      resolve({
        ok: status >= 200 && status < 300,
        status: status,
        statusText: String(status),
        url: String(url),
        text: function(){ return Promise.resolve(body); },
        json: function(){ try { return Promise.resolve(JSON.parse(body)); } catch(e) { return Promise.reject(e); } },
        headers: { get: function(){ return null; }, has: function(){ return false; } }
      });
    }, function(err){ reject(new Error(err)); });
  });
};

// XMLHttpRequest: small subset sufficient for ordinary data loading.
function XMLHttpRequest() {
  this.readyState = 0; this.status = 0; this.statusText = '';
  this.responseText = ''; this.response = '';
  this.onreadystatechange = null; this.onload = null; this.onerror = null;
  this._headers = {}; this._method = 'GET'; this._url = '';
}
XMLHttpRequest.prototype.open = function(method, url) {
  this._method = String(method || 'GET').toUpperCase();
  this._url = String(url);
  this.readyState = 1;
  if (this.onreadystatechange) this.onreadystatechange();
};
XMLHttpRequest.prototype.setRequestHeader = function(k, v) { this._headers[String(k)] = String(v); };
XMLHttpRequest.prototype.getAllResponseHeaders = function(){ return ''; };
XMLHttpRequest.prototype.send = function(body) {
  var self = this;
  __inkling_xhr(this._method, this._url, body == null ? '' : String(body), this._headers,
    function(status, text) {
      self.readyState = 4; self.status = status; self.statusText = String(status);
      self.responseText = text; self.response = text;
      if (self.onreadystatechange) self.onreadystatechange();
      if (status >= 200 && status < 300 && self.onload) self.onload();
      if (!(status >= 200 && status < 300) && self.onerror) self.onerror();
    }, function(err) {
      self.readyState = 4; self.status = 0;
      if (self.onerror) self.onerror(new Error(err));
    });
};
window.XMLHttpRequest = XMLHttpRequest;

window.setTimeout = function(fn, ms){ return __inkling_setTimeout(fn, ms || 0); };
window.setInterval = function(fn, ms){ return __inkling_setInterval(fn, ms || 0); };
window.clearTimeout = function(id){ __inkling_clearTimer(id); };
window.clearInterval = function(id){ __inkling_clearTimer(id); };
window.queueMicrotask = function(fn){ Promise.resolve().then(fn); };

window.console = {
  log: function(){ __domLog(Array.prototype.join.call(arguments, ' ')); },
  warn: function(){ __domLog(Array.prototype.join.call(arguments, ' ')); },
  error: function(){ __domLog(Array.prototype.join.call(arguments, ' ')); }
};
window.alert = function(){};
window.prompt = function(){ return null; };
window.confirm = function(){ return false; };
window.requestAnimationFrame = function(fn){ return __inkling_setTimeout(fn, 16); };
window.cancelAnimationFrame = function(id){ __inkling_clearTimer(id); };

// navigator values come from one profile; getters prevent inconsistent mutation.
window.navigator = {};
[
  'userAgent','language','languages','platform','vendor','hardwareConcurrency',
  'deviceMemory','maxTouchPoints','webdriver','cookieEnabled','onLine','brands','mobile'
].forEach(function(k){
  Object.defineProperty(window.navigator, k, { enumerable:true, get:function(){ return __browserGet(k); }});
});
Object.defineProperty(window.navigator, 'userAgentData', {
  enumerable:true,
  get: function(){
    var self = this;
    return {
      brands: JSON.parse(__browserGet('brands')),
      mobile: __browserGet('mobile'),
      platform: __browserGet('platform'),
      getHighEntropyValues: function(){
        return Promise.resolve({
          architecture:'x86', bitness:'64', model:'',
          platformVersion:'10.0.0', fullVersionList: JSON.parse(__browserGet('brands'))
        });
      }
    };
  }
});
var __loc = (function(){
  try { return new URL(__href); } catch(e) { return { href:__href, protocol:'https:', host:'', hostname:'', pathname:'/', search:'', origin:'' }; }
})();
window.location = {
  href: __loc.href, protocol: __loc.protocol, host: __loc.host, hostname: __loc.hostname,
  pathname: __loc.pathname, search: __loc.search, origin: __loc.origin,
  assign: function(u){}, replace: function(u){}, reload: function(){}
};
['innerWidth','outerWidth','innerHeight','outerHeight','devicePixelRatio',
 'screenX','screenY','scrollX','scrollY'].forEach(function(k){
  Object.defineProperty(window, k, { enumerable:true, get:function(){ return __browserGet(k); }});
});
window.screen = {};
['width','height','availWidth','availHeight','colorDepth','pixelDepth'].forEach(function(k){
  Object.defineProperty(window.screen, k, { enumerable:true, get:function(){ return __browserGet(k); }});
});
window.performance = {
  timeOrigin: __browserGet('timeOrigin'),
  now: function(){ return __browserGet('performanceNow'); }
};
window.top = window; window.self = window; window.parent = window;
['onload','onerror'].forEach(function(k){
  Object.defineProperty(window, k, {
    configurable: true,
    set: function(fn){ if (typeof fn === 'function') window.addEventListener(k.slice(2).toLowerCase(), fn); }
  });
});

function __inklingStorage(kind) {
  return {
    getItem: function(k){ return __storageOp(kind, 'get', String(k)); },
    setItem: function(k,v){ __storageOp(kind, 'set', String(k), String(v)); },
    removeItem: function(k){ __storageOp(kind, 'remove', String(k)); },
    clear: function(){ __storageOp(kind, 'clear', ''); },
    get length(){ return __storageOp(kind, 'length', ''); }
  };
}
window.localStorage = __inklingStorage('local');
window.sessionStorage = __inklingStorage('session');
window.history = { pushState: function(){}, replaceState: function(){}, back: function(){}, length:1 };
window.scrollTo = function(){};
window.getComputedStyle = function(el){ return __computedStyle(el); };
window.matchMedia = function(q){ return { media:String(q), matches:false, addListener:function(){}, removeListener:function(){}, addEventListener:function(){}, removeEventListener:function(){} }; };
`)
	return err
}

func (d *DOMRuntime) nativeBrowserGet(call goja.FunctionCall) goja.Value {
	prop := call.Argument(0).String()
	p := d.profile
	switch prop {
	case "userAgent":
		return d.vm.ToValue(p.UserAgent)
	case "language":
		return d.vm.ToValue(p.Language)
	case "languages":
		return d.vm.ToValue([]string{p.Language, "en"})
	case "platform":
		return d.vm.ToValue(p.Platform)
	case "vendor":
		return d.vm.ToValue("Google Inc.")
	case "brands":
		return d.vm.ToValue(fmt.Sprintf(`[{"brand":%q,"version":%q},{"brand":"Google Chrome","version":%q},{"brand":"Not?A_Brand","version":"8"}]`, p.Brand, p.Version, p.Version))
	case "mobile":
		return d.vm.ToValue(p.Mobile)
	case "hardwareConcurrency":
		return d.vm.ToValue(p.HardwareConcurrency)
	case "deviceMemory":
		return d.vm.ToValue(8)
	case "maxTouchPoints":
		return d.vm.ToValue(0)
	case "webdriver":
		return d.vm.ToValue(false)
	case "cookieEnabled", "onLine":
		return d.vm.ToValue(true)
	case "innerWidth", "outerWidth", "screenWidth", "availWidth":
		return d.vm.ToValue(p.ScreenWidth)
	case "innerHeight", "outerHeight", "screenHeight", "availHeight":
		return d.vm.ToValue(p.ScreenHeight)
	case "devicePixelRatio":
		return d.vm.ToValue(float64(p.DevicePixelRatio))
	case "colorDepth", "pixelDepth":
		return d.vm.ToValue(p.ColorDepth)
	case "screenX", "screenY", "scrollX", "scrollY":
		return d.vm.ToValue(0)
	case "performanceNow":
		return d.vm.ToValue(float64(time.Since(d.browserStart).Microseconds()) / 1000)
	case "timeOrigin":
		return d.vm.ToValue(float64(d.browserStart.UnixNano()) / 1e6)
	}
	return goja.Undefined()
}

func (d *DOMRuntime) nativeStorageOp(call goja.FunctionCall) goja.Value {
	kind := call.Argument(0).String()
	op := call.Argument(1).String()
	key := call.Argument(2).String()
	store := d.session.storage[kind]
	if store == nil {
		store = map[string]string{}
		d.session.storage[kind] = store
	}
	switch op {
	case "get":
		if v, ok := store[key]; ok {
			return d.vm.ToValue(v)
		}
		return goja.Null()
	case "set":
		store[key] = call.Argument(3).String()
	case "remove":
		delete(store, key)
	case "clear":
		for k := range store {
			delete(store, k)
		}
	case "length":
		return d.vm.ToValue(len(store))
	}
	return goja.Undefined()
}

func (d *DOMRuntime) nativeComputedStyle(call goja.FunctionCall) goja.Value {
	n := d.nodeByValue(call.Argument(0))
	o := d.vm.NewObject()
	for _, prop := range []string{"display", "visibility", "color", "background", "width", "height"} {
		v := ""
		if n != nil {
			v = nativeStyleValue(n, prop)
		}
		_ = o.Set(prop, v)
	}
	return o
}

func nativeStyleValue(n *html.Node, prop string) string {
	var out string
	for _, part := range strings.Split(nodeAttr(n, "style"), ";") {
		kv := strings.SplitN(strings.TrimSpace(part), ":", 2)
		if len(kv) == 2 && strings.EqualFold(strings.TrimSpace(kv[0]), prop) {
			out = strings.TrimSpace(kv[1])
		}
	}
	return out
}

func jsHeaders(v goja.Value) map[string]string {
	out := map[string]string{}
	if v == nil || goja.IsUndefined(v) || goja.IsNull(v) {
		return out
	}
	o, ok := v.(*goja.Object)
	if !ok {
		return out
	}
	for _, k := range o.Keys() {
		out[k] = o.Get(k).String()
	}
	return out
}

func (d *DOMRuntime) nativeFetch(call goja.FunctionCall) goja.Value {
	rawURL := call.Argument(0).String()
	var opts *goja.Object
	if ov := call.Argument(1); ov != nil && !goja.IsUndefined(ov) && !goja.IsNull(ov) {
		opts = ov.ToObject(d.vm)
	} else {
		opts = d.vm.NewObject()
	}
	method := http.MethodGet
	if m := opts.Get("method"); m != nil && !goja.IsUndefined(m) && !goja.IsNull(m) {
		method = strings.ToUpper(m.String())
	}
	headers := jsHeaders(opts.Get("headers"))
	body := ""
	if b := opts.Get("body"); b != nil && !goja.IsUndefined(b) && !goja.IsNull(b) {
		body = b.String()
	}
	okFn, _ := goja.AssertFunction(call.Argument(2))
	errFn, _ := goja.AssertFunction(call.Argument(3))

	d.pending++
	data, status, _, err := d.session.request(method, rawURL, strings.NewReader(body), headers, d.session.resolve(""), false)
	d.pending--
	if err != nil {
		if errFn != nil {
			_, _ = errFn(goja.Undefined(), d.vm.ToValue(err.Error()))
		}
		return goja.Undefined()
	}
	if okFn != nil {
		_, _ = okFn(goja.Undefined(), d.vm.ToValue(status), d.vm.ToValue(string(data)))
		_, _ = d.vm.RunString("void 0")
	}
	return goja.Undefined()
}

func (d *DOMRuntime) nativeXHR(call goja.FunctionCall) goja.Value {
	method, rawURL := call.Argument(0).String(), call.Argument(1).String()
	body := call.Argument(2).String()
	headers := jsHeaders(call.Argument(3))
	okFn, _ := goja.AssertFunction(call.Argument(4))
	errFn, _ := goja.AssertFunction(call.Argument(5))

	d.pending++
	data, status, _, err := d.session.request(method, rawURL, strings.NewReader(body), headers, d.session.resolve(""), false)
	d.pending--
	if err != nil {
		if errFn != nil {
			_, _ = errFn(goja.Undefined(), d.vm.ToValue(err.Error()))
		}
		return goja.Undefined()
	}
	if okFn != nil {
		_, _ = okFn(goja.Undefined(), d.vm.ToValue(status), d.vm.ToValue(string(data)))
		_, _ = d.vm.RunString("void 0")
	}
	return goja.Undefined()
}

func (d *DOMRuntime) addTimer(fn goja.Callable, delay time.Duration, interval time.Duration) int {
	if len(d.timers) >= d.profile.MaxTimers {
		logf("timer limit reached (%d)", d.profile.MaxTimers)
		return 0
	}
	d.timerID++
	id := d.timerID
	d.timers[id] = &jsTimer{id: id, fn: fn, due: time.Now().Add(delay), interval: interval}
	return id
}

func (d *DOMRuntime) nativeSetTimeout(call goja.FunctionCall) goja.Value {
	fn, ok := goja.AssertFunction(call.Argument(0))
	if !ok {
		return goja.Undefined()
	}
	ms := call.Argument(1).ToInteger()
	id := d.addTimer(fn, time.Duration(ms)*time.Millisecond, 0)
	return d.vm.ToValue(id)
}

func (d *DOMRuntime) nativeSetInterval(call goja.FunctionCall) goja.Value {
	fn, ok := goja.AssertFunction(call.Argument(0))
	if !ok {
		return goja.Undefined()
	}
	ms := call.Argument(1).ToInteger()
	id := d.addTimer(fn, time.Duration(ms)*time.Millisecond, time.Duration(ms)*time.Millisecond)
	return d.vm.ToValue(id)
}

func (d *DOMRuntime) nativeClearTimer(call goja.FunctionCall) goja.Value {
	id := int(call.Argument(0).ToInteger())
	delete(d.timers, id)
	return goja.Undefined()
}

// pumpTimers runs due timers and drains microtasks until ready() returns true
// or the page has been quiet for settle.
func (d *DOMRuntime) pumpTimers(ready func() bool, settle, timeout time.Duration) {
	deadline := time.Now().Add(timeout)
	lastWork := time.Now()
	for time.Now().Before(deadline) {
		now := time.Now()
		ran := false
		for id, t := range d.timers {
			if now.Before(t.due) {
				continue
			}
			delete(d.timers, id)
			if t.interval > 0 {
				t.due = now.Add(t.interval)
				d.timers[id] = t
			}
			if t.fn != nil {
				_, _ = t.fn(goja.Undefined())
				_, _ = d.vm.RunString("void 0")
			}
			ran = true
			lastWork = now
		}
		if ready != nil && ready() {
			return
		}
		if ran {
			continue
		}
		if d.pending == 0 && time.Since(lastWork) >= settle {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
}
