package proxy

import (
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

func TestInspectPageSecurityHeadersAndNoToken(t *testing.T) {
	old := proxyToken
	proxyToken = "aipmc-inspect-test-token"
	defer func() { proxyToken = old }()

	rec := httptest.NewRecorder()
	handleInspectPage(rec, httptest.NewRequest(http.MethodGet, "/__proxy/inspect", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("inspect status = %d", rec.Code)
	}
	csp := rec.Header().Get("Content-Security-Policy")
	if !strings.Contains(csp, "default-src 'none'") || !strings.Contains(csp, "script-src 'nonce-") ||
		!strings.Contains(csp, "style-src 'nonce-") || !strings.Contains(csp, "frame-ancestors 'none'") ||
		strings.Contains(csp, "unsafe-inline") {
		t.Fatalf("unexpected CSP: %q", csp)
	}
	body := rec.Body.String()
	for _, banned := range []string{proxyToken, "__AIPMC_PROXY_TOKEN__", "AIPMC_TOKEN", "innerHTML", "onclick="} {
		if strings.Contains(body, banned) {
			t.Fatalf("inspect page contains banned %q", banned)
		}
	}
	nonceRe := regexp.MustCompile(`'nonce-([^']+)'`)
	m := nonceRe.FindStringSubmatch(csp)
	if len(m) != 2 {
		t.Fatalf("no CSP nonce: %q", csp)
	}
	if strings.Count(body, `nonce="`+m[1]+`"`) < 2 {
		t.Fatalf("style/script nonce %q not applied twice", m[1])
	}
	cookies := rec.Result().Cookies()
	var inspectCookie *http.Cookie
	for _, c := range cookies {
		if c.Name == inspectCookieName {
			inspectCookie = c
		}
	}
	if inspectCookie == nil {
		t.Fatal("inspect session cookie not set")
	}
	if !inspectCookie.HttpOnly || inspectCookie.SameSite != http.SameSiteStrictMode || inspectCookie.Path != inspectCookiePath {
		t.Fatalf("inspect cookie attributes = %+v", inspectCookie)
	}
	if inspectCookie.Value == proxyToken || !validInspectCookieValue(inspectCookie.Value, proxyToken) {
		t.Fatalf("inspect cookie value is not a valid derived session value")
	}
}

func TestInspectCookieAuthRejectsCrossSite(t *testing.T) {
	old := proxyToken
	proxyToken = "aipmc-inspect-cookie-token"
	defer func() { proxyToken = old }()
	t.Setenv("HOME", t.TempDir())
	t.Setenv("USERPROFILE", t.TempDir())

	h := NewHandler(Options{})
	cookieVal := inspectCookieValue(proxyToken)
	// No credential -> 401.
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/__proxy/inspect", nil))
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("no auth status = %d", rec.Code)
	}

	// The raw management token is not accepted as a cookie value.
	rawReq := httptest.NewRequest(http.MethodGet, "http://127.0.0.1:19530/__proxy/capture", nil)
	rawReq.Host = "127.0.0.1:19530"
	rawReq.AddCookie(&http.Cookie{Name: inspectCookieName, Value: proxyToken})
	rawRec := httptest.NewRecorder()
	h.ServeHTTP(rawRec, rawReq)
	if rawRec.Code != http.StatusUnauthorized {
		t.Fatalf("raw token cookie accepted: %d", rawRec.Code)
	}

	// Cookie + same-origin fetch works.
	req := httptest.NewRequest(http.MethodGet, "http://127.0.0.1:19530/__proxy/capture", nil)
	req.Host = "127.0.0.1:19530"
	req.AddCookie(&http.Cookie{Name: inspectCookieName, Value: cookieVal})
	req.Header.Set("Sec-Fetch-Site", "same-origin")
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("cookie same-origin capture status = %d: %s", rec.Code, rec.Body.String())
	}

	// Cross-site cookie use is rejected.
	for _, mutate := range []func(*http.Request){
		func(r *http.Request) { r.Header.Set("Sec-Fetch-Site", "cross-site") },
		func(r *http.Request) {
			r.Header.Set("Sec-Fetch-Site", "same-origin")
			r.Header.Set("Origin", "https://evil.example")
		},
		func(r *http.Request) {
			r.Header.Set("Sec-Fetch-Site", "same-origin")
			r.Header.Set("Referer", "https://evil.example/x")
		},
	} {
		req := httptest.NewRequest(http.MethodGet, "http://127.0.0.1:19530/__proxy/capture", nil)
		req.Host = "127.0.0.1:19530"
		req.AddCookie(&http.Cookie{Name: inspectCookieName, Value: cookieVal})
		mutate(req)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusUnauthorized {
			t.Fatalf("cross-site cookie request status = %d, want 401", rec.Code)
		}
	}

	// Top-level navigation from the web UI (same-site, different port) loads
	// the inspect page with the cookie.
	req = httptest.NewRequest(http.MethodGet, "http://127.0.0.1:19530/__proxy/inspect", nil)
	req.Host = "127.0.0.1:19530"
	req.AddCookie(&http.Cookie{Name: inspectCookieName, Value: cookieVal})
	req.Header.Set("Sec-Fetch-Site", "same-site")
	req.Header.Set("Referer", "http://127.0.0.1:8720/")
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("same-site inspect navigation status = %d: %s", rec.Code, rec.Body.String())
	}
}

func TestInspectPageRendersMaliciousContentAsText(t *testing.T) {
	rec := httptest.NewRecorder()
	handleInspectPage(rec, httptest.NewRequest(http.MethodGet, "/__proxy/inspect", nil))
	body := rec.Body.String()
	// Static guarantee: dynamic data can only enter through DOM textContent.
	for _, sink := range []string{"innerHTML", "outerHTML", "insertAdjacentHTML", "document.write", "onclick="} {
		if strings.Contains(body, sink) {
			t.Fatalf("inspector uses unsafe HTML sink %q", sink)
		}
	}
	scriptRe := regexp.MustCompile(`(?s)<script[^>]*>(.*?)</script>`)
	m := scriptRe.FindStringSubmatch(body)
	if len(m) != 2 {
		t.Fatal("inspector script not found")
	}
	node, err := exec.LookPath("node")
	if err != nil {
		t.Log("node not available; skipping dynamic DOM regression harness")
		return
	}
	dir := t.TempDir()
	scriptPath := filepath.Join(dir, "inspect.js")
	if err := os.WriteFile(scriptPath, []byte(m[1]), 0o600); err != nil {
		t.Fatal(err)
	}
	harness := `const vm=require('vm'), fs=require('fs');
const script=fs.readFileSync(process.argv[2],'utf8');
const mModel='<img src=x onerror="globalThis.pwned=1">';
const mRole='<img src=x onerror=globalThis.pwned=2>';
const mContent='<script>globalThis.pwned=3<\/script>';
const mThinking='<svg onload=globalThis.pwned=4>';
const mTool='<img src=x onerror=globalThis.pwned=5>';
const mToolID='<img src=x onerror=globalThis.pwned=6>';
let innerHTMLSet=false;
class ClassList{
 constructor(el){this.el=el;}
 _set(){this.el._classes=new Set(String(this.el.className||'').split(/\s+/).filter(Boolean));}
 add(...cs){this._set();for(const c of cs)this.el._classes.add(c);this.el.className=[...this.el._classes].join(' ');}
 remove(...cs){this._set();for(const c of cs)this.el._classes.delete(c);this.el.className=[...this.el._classes].join(' ');}
 toggle(c,force){this._set();const has=this.el._classes.has(c);const want=force===undefined?!has:!!force;if(want)this.el._classes.add(c);else this.el._classes.delete(c);this.el.className=[...this.el._classes].join(' ');return want;}
}
class El{
 constructor(tag){this.tagName=tag;this.children=[];this._text='';this.className='';this.dataset={};this.listeners={};this.classList=new ClassList(this);}
 set textContent(v){this._text=String(v);this.children=[];}
 get textContent(){if(this.children.length)return this.children.map(c=>c.textContent).join('');return this._text;}
 set innerHTML(v){innerHTMLSet=true;}
 get innerHTML(){innerHTMLSet=true;return '';}
 append(...ns){for(const n of ns)this.children.push(typeof n==='string'?{textContent:n,children:[]}:n);}
 replaceChildren(...ns){this.children=[];this.append(...ns);}
 addEventListener(ev,fn){this.listeners[ev]=fn;}
}
const byId={};
function getEl(id){if(!byId[id])byId[id]=new El('div');return byId[id];}
for(const id of ['preq','punified','presp','pevents']){getEl(id).append(new El('pre'));}
const tabs=['request','unified','response','events','messages'].map(t=>{const e=new El('div');e.className='tab';e.dataset.tab=t;return e;});
const panes=['preq','punified','presp','pevents','pmsg'].map(getEl);
const document={
 getElementById:getEl,
 createElement:t=>new El(t),
 querySelector(sel){const m=/^#(\w+) pre$/.exec(sel);if(m){const box=getEl(m[1]);return box.children.find(c=>c.tagName==='pre')||new El('pre');}return null;},
 querySelectorAll(sel){if(sel==='.tab')return tabs;if(sel==='.pane')return panes;return [];},
};
const captures=[{id:'cap_1',time:'12:00',agent:'claude',method:'POST',path:'/v1/chat/completions',model:mModel,status:200,duration:'1ms',req_size:1,resp_size:2,prompt_tokens:10,completion_tokens:2,cache_reported:false,cache_hit_tokens:0,dedup:{enabled:false}}];
const unified=JSON.stringify({Messages:[{Role:mRole,Content:mContent,Thinking:mThinking,ToolCallID:mToolID,ToolCalls:[{Name:mTool,Arguments:'<b>arg</b>'}]}]});
const detail=Object.assign({},captures[0],{req_body:JSON.stringify({messages:[{role:mRole,content:mContent}]}),req_unified:unified,resp_body:'{}',resp_events:''});
const fetch=async url=>({ok:true,status:200,json:async()=>{if(url.startsWith('/__proxy/capture?')){if(url.includes('id='))return detail;return {captures,dedup_enabled:true};}return {};}});
const ctx={document,fetch,setInterval:()=>1,clearInterval:()=>{},confirm:()=>true,console,JSON,Math,Number,String,Array,Object,Date,encodeURIComponent};
ctx.globalThis=ctx;
vm.createContext(ctx);
vm.runInContext(script,ctx,{filename:'inspect.js'});
(async()=>{
 await ctx.loadList();
 await ctx.loadDetail('cap_1');
 if(innerHTMLSet)throw new Error('innerHTML was used');
 if(ctx.pwned!==undefined)throw new Error('XSS executed');
 const list=getEl('list');
 const listText=list.children.map(tr=>tr.children.map(td=>td.textContent).join('|')).join('\n');
 if(!listText.includes(mModel))throw new Error('malicious model not literal: '+listText);
 for(const tr of list.children)for(const td of tr.children)if(String(td.className||'').includes('img'))throw new Error('class injection: '+td.className);
 const meta=getEl('dmeta');
 if(!meta.textContent.includes(mModel))throw new Error('detail model missing');
 const msgText=getEl('msglist').textContent;
 for(const want of [mRole,mContent,mThinking,mTool,mToolID]){if(!msgText.includes(want))throw new Error('missing literal malicious value '+want+' in '+msgText);}
 let bad=false;
 (function walk(n){if(!n||!n.children)return;const cn=String(n.className||'');if(cn.includes('onerror')||cn.includes('onload')||cn.includes('script'))bad=true;for(const c of n.children)walk(c);})(getEl('msglist'));
 if(bad)throw new Error('malicious class/attribute injected');
 // Raw-message fallback path must also be text-only.
 ctx.renderMessages({req_body:JSON.stringify({messages:[{role:mRole,content:[{type:'text',text:mContent}]}]})});
 const rawText=getEl('msglist').textContent;
 if(!rawText.includes(mContent)||!rawText.includes(mRole))throw new Error('raw message not literal: '+rawText);
 console.log('OK');
})().catch(e=>{console.error(e.stack||e);process.exit(1)});`
	harnessPath := filepath.Join(dir, "harness.js")
	if err := os.WriteFile(harnessPath, []byte(harness), 0o600); err != nil {
		t.Fatal(err)
	}
	out, err := exec.Command(node, harnessPath, scriptPath).CombinedOutput()
	if err != nil {
		t.Fatalf("inspector XSS regression harness failed: %v\n%s", err, out)
	}
	if !strings.Contains(string(out), "OK") {
		t.Fatalf("unexpected harness output: %s", out)
	}
}
