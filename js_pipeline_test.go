package main

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func testServer() *httptest.Server {
	mux := http.NewServeMux()
	const static = `<!doctype html><html><head><title>Static</title></head><body>` +
		`<a href="/a">This is a perfectly long static headline one</a>` +
		`<a href="/b">This is a perfectly long static headline two</a>` +
		`<a href="/c">This is a perfectly long static headline three</a>` +
		`</body></html>`
	mux.HandleFunc("/static", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		_, _ = w.Write([]byte(static))
	})
	mux.HandleFunc("/api", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`[{"title":"Dynamic headline from fetch API","url":"/d"}]`))
	})
	mux.HandleFunc("/xhrapi", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"title":"Dynamic headline from XHR API","url":"/e"}`))
	})
	mux.HandleFunc("/js", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		_, _ = w.Write([]byte(`<!doctype html><html><head><title>JS</title></head><body>
<div id="root"></div>
<script>
fetch('/api').then(function(r){ return r.json(); }).then(function(items){
  var root = document.getElementById('root');
  items.forEach(function(it){
    var a = document.createElement('a');
    a.setAttribute('href', it.url);
    a.textContent = it.title;
    root.appendChild(a);
  });
});
setTimeout(function(){
  var x = new XMLHttpRequest();
  x.open('GET', '/xhrapi', true);
  x.onload = function(){
    var d = JSON.parse(x.responseText);
    var a = document.createElement('a');
    a.href = d.url;
    a.textContent = d.title;
    document.body.appendChild(a);
  };
  x.send();
}, 20);
</script></body></html>`))
	})
	return httptest.NewServer(mux)
}

func TestExtractXPaths(t *testing.T) {
	in := `Reply: {"xpaths":["//h2/a[@href]","//article//a[@href]"]}`
	got := extractXPaths(in)
	if len(got) != 2 || got[0] != "//h2/a[@href]" || got[1] != "//article//a[@href]" {
		t.Fatalf("multi-pattern parse failed: %#v", got)
	}
	complex := "{\"xpaths\":[\"//h3/a[@href and contains(., ' ') and substring(.,1,4) != '/']\",\"//a[contains(@href,'/') and contains(.,' ') and substring(.,1,4) != '/' and not(contains(.,'/national') or contains(.,'/politics') or contains(.,'/valley') or contains(.,'/opinion') or contains(.,'/money') or contains(.,'/sports'))]\"]}"
	got = extractXPaths(complex)
	if len(got) != 2 {
		t.Fatalf("complex multi-pattern parse failed: %#v", got)
	}
	old := `{"xpath":"//h1//a[@href]"}`
	got = extractXPaths(old)
	if len(got) != 1 || got[0] != "//h1//a[@href]" {
		t.Fatalf("legacy single-pattern parse failed: %#v", got)
	}
}

func TestExtractContentDesignArrays(t *testing.T) {
	in := `{"include":["//*[@id='content']","//article"],"exclude":["//nav","//aside"]}`
	d, ok := extractContentDesign(in)
	if !ok || len(d.Includes) != 2 || len(d.Excludes) != 2 {
		t.Fatalf("content arrays parse failed: %#v ok=%v", d, ok)
	}
	if d.Includes[0] != "//*[@id='content']" || d.Excludes[1] != "//aside" {
		t.Fatalf("unexpected content arrays: %#v", d)
	}
}

func TestRenderPageStaticUnchanged(t *testing.T) {
	s := testServer()
	defer s.Close()
	opts := DefaultPageRenderOptions()
	opts.Mode = "false"
	opts.Profile.AllowLocal = true
	body, _, _, err := RenderPage(s.URL+"/static", opts)
	if err != nil {
		t.Fatalf("RenderPage: %v", err)
	}
	if !strings.Contains(body, "perfectly long static headline one") {
		t.Fatalf("static body lost content: %s", body)
	}
	if !strings.HasPrefix(body, "<!doctype html>") {
		t.Fatalf("static body was re-serialized instead of returned unchanged")
	}
}

func TestRenderPageGojaFetchAndXHR(t *testing.T) {
	s := testServer()
	defer s.Close()
	opts := DefaultPageRenderOptions()
	opts.Mode = "true"
	opts.Profile.AllowLocal = true
	opts.WaitFor = "Dynamic headline from XHR API"
	opts.SettleMS = 200
	opts.TimeoutMS = 5000
	body, _, _, err := RenderPage(s.URL+"/js", opts)
	if err != nil {
		t.Fatalf("RenderPage: %v", err)
	}
	for _, want := range []string{"Dynamic headline from fetch API", "Dynamic headline from XHR API"} {
		if !strings.Contains(body, want) {
			t.Fatalf("rendered DOM missing %q:\n%s", want, body)
		}
	}
	if !strings.Contains(body, fmt.Sprintf("href=\"%s/d\"", "")) && !strings.Contains(body, "href=\"/d\"") {
		t.Fatalf("rendered links missing href:\n%s", body)
	}
}
