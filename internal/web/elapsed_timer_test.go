package web

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/ddombrow/malachi-legion/internal/config"
	"github.com/ddombrow/malachi-legion/internal/item"
	"github.com/ddombrow/malachi-legion/internal/pipeline"
)

// elapsedRe matches a live timer for started, with its initial text in the
// shape dur gives: 42s, 2m5s or 1h2m3s.
func elapsedRe(started time.Time) *regexp.Regexp {
	ts := started.UTC().Format(time.RFC3339)
	return regexp.MustCompile(`<time class="elapsed"[^>]*data-started="` + regexp.QuoteMeta(ts) + `"[^>]*>(?:\d+h)?(?:\d+m)?\d+s</time>`)
}

// section cuts the header (.head) or the current Runs row out of a page.
func section(t *testing.T, body, start, end string) string {
	t.Helper()
	i := strings.Index(body, start)
	if i < 0 {
		t.Fatalf("no %s in: %s", start, body)
	}
	j := strings.Index(body[i:], end)
	if j < 0 {
		t.Fatalf("no %s after %s", end, start)
	}
	return body[i : i+j+len(end)]
}

// renderDetail executes the detail template for an item, with the running
// state and current run set the way the handler sets them from the Runner.
func renderDetail(t *testing.T, s *Server, id string, running bool, cur *item.Run) string {
	t.Helper()
	d, err := s.detail(id)
	if err != nil {
		t.Fatal(err)
	}
	d.Running, d.Current = running, cur
	var b bytes.Buffer
	if err := s.tmpl.ExecuteTemplate(&b, "detail", d); err != nil {
		t.Fatal(err)
	}
	return b.String()
}

func newItemServer(t *testing.T) (*Server, *item.Item) {
	t.Helper()
	r := pipeline.New(config.Default(), openStore(t, t.TempDir()), nil)
	s := New(context.Background(), r, 1)
	it, err := item.New(r.Store, "", "/repo", "time the steps")
	if err != nil {
		t.Fatal(err)
	}
	return s, it
}

// Criteria 1 and 2: a running step's header and current Runs row carry a
// live timer, with or without a model set yet.
func TestRunningStepHasLiveTimer(t *testing.T) {
	s, it := newItemServer(t)
	started := time.Now().Add(-125 * time.Second).Truncate(time.Second)
	for _, cur := range []item.Run{
		{Agent: "builder", Round: 1, Model: "opencode-go/some-model", Started: started},
		{Agent: "checks", Round: 1, Model: "", Started: started}, // a step with no agent model
	} {
		cur := cur
		body := renderDetail(t, s, it.ID, true, &cur)
		re := elapsedRe(started)
		head := section(t, body, `<div class="head">`, `</div>`)
		if !re.MatchString(head) {
			t.Fatalf("%s: no live timer in the header:\n%s", cur.Agent, head)
		}
		row := section(t, body, `<tr class="current">`, `</tr>`)
		if !re.MatchString(row) {
			t.Fatalf("%s: no live timer in the current Runs row:\n%s", cur.Agent, row)
		}
		if n := len(regexp.MustCompile(`<time class="elapsed"`).FindAllString(body, -1)); n < 2 {
			t.Fatalf("%s: %d elapsed timers, want at least 2", cur.Agent, n)
		}
	}
}

// Criterion 3: finished runs keep their static duration, with no timer
// markup. This holds today and must keep holding.
func TestFinishedRunsAreStatic(t *testing.T) {
	s, it := newItemServer(t)
	base := time.Date(2026, 12, 8, 10, 0, 0, 0, time.UTC)
	it.Runs = []item.Run{{Agent: "builder", Round: 1, Started: base, Ended: base.Add(195 * time.Second), Outcome: "ok", Log: it.Path("logs/builder-1.md")}}
	if err := it.Save(); err != nil {
		t.Fatal(err)
	}
	body := renderDetail(t, s, it.ID, false, nil)
	if !strings.Contains(body, "<td>3m15s</td>") {
		t.Fatalf("finished run's static duration missing:\n%s", body)
	}
	if strings.Contains(body, `class="elapsed"`) || strings.Contains(body, "data-started") {
		t.Fatalf("finished run carries timer markup:\n%s", body)
	}
}

// Criterion 4: the page loads timer.js, and the file is served.
func TestTimerScriptLoadedAndServed(t *testing.T) {
	s, it := newItemServer(t)
	h := s.Handler()
	get := func(path string) *httptest.ResponseRecorder {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
		return rec
	}
	page := get("/items/" + it.ID)
	if page.Code != http.StatusOK {
		t.Fatalf("GET /items/%s = %d", it.ID, page.Code)
	}
	if !strings.Contains(page.Body.String(), `<script src="/static/timer.js" defer></script>`) {
		t.Fatal("page does not load /static/timer.js")
	}
	js := get("/static/timer.js")
	if js.Code != http.StatusOK {
		t.Fatalf("GET /static/timer.js = %d", js.Code)
	}
	for _, want := range []string{"data-started", "Date.parse", "setInterval"} {
		if !strings.Contains(js.Body.String(), want) {
			t.Fatalf("timer.js does not use %s", want)
		}
	}
}

// Criterion 5 and the ticking part of 4: run timer.js in node against a
// stub DOM and a fixed clock, and read the text it writes. node is needed
// to run the script at all.
func TestTimerFormatsElapsed(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node is not installed; cannot run timer.js")
	}
	src, err := assets.ReadFile("static/timer.js")
	if err != nil {
		t.Fatal("static/timer.js is missing")
	}
	dir := t.TempDir()
	timer := filepath.Join(dir, "timer.js")
	if err := os.WriteFile(timer, src, 0o644); err != nil {
		t.Fatal(err)
	}
	harness := filepath.Join(dir, "harness.js")
	if err := os.WriteFile(harness, []byte(timerHarness), 0o644); err != nil {
		t.Fatal(err)
	}
	// Seconds elapsed for each element, and what Go's dur gives for them.
	offsets := []int{0, 45, 60, 195, 3723, -5}
	raw, err := json.Marshal(offsets)
	if err != nil {
		t.Fatal(err)
	}
	out, err := exec.Command(node, harness, timer, string(raw)).CombinedOutput()
	if err != nil {
		t.Fatalf("node: %v\n%s", err, out)
	}
	var got struct {
		First     []string `json:"first"`
		Second    []string `json:"second"`
		Intervals int      `json:"intervals"`
		Ms        []int    `json:"ms"`
	}
	if err := json.Unmarshal(out, &got); err != nil {
		t.Fatalf("harness output %q: %v", out, err)
	}
	want := []string{"0s", "45s", "1m0s", "3m15s", "1h2m3s", "0s"}
	if strings.Join(got.First, " ") != strings.Join(want, " ") {
		t.Fatalf("on load: got %q, want %q", got.First, want)
	}
	wantNext := []string{"1s", "46s", "1m1s", "3m16s", "1h2m4s", "0s"}
	if strings.Join(got.Second, " ") != strings.Join(wantNext, " ") {
		t.Fatalf("after one second: got %q, want %q", got.Second, wantNext)
	}
	if got.Intervals != 1 {
		t.Fatalf("timer.js registered %d intervals, want exactly one", got.Intervals)
	}
	if len(got.Ms) != 1 || got.Ms[0] != 1000 {
		t.Fatalf("interval delays %v, want [1000]", got.Ms)
	}
}

// timerHarness runs timer.js with a fake DOM, a clock the test moves, and
// setInterval that the test fires by hand. It prints the text each element
// shows on load and after one tick.
const timerHarness = `
const fs = require('fs');
const vm = require('vm');
const src = fs.readFileSync(process.argv[2], 'utf8');
const offsets = JSON.parse(process.argv[3]);
let FIXED = 1700000000000;
const RealDate = Date;
class FakeDate extends RealDate {
  constructor(...a) { if (a.length === 0) super(FIXED); else super(...a); }
  static now() { return FIXED; }
}
globalThis.Date = FakeDate;
const handlers = {};
const timers = [];
const els = offsets.map(o => {
  const attrs = { 'data-started': new RealDate(FIXED - o * 1000).toISOString().replace(/\.\d{3}Z$/, 'Z'), class: 'elapsed' };
  return {
    tagName: 'TIME', className: 'elapsed', textContent: '',
    getAttribute(n) { return n in attrs ? attrs[n] : null; },
    setAttribute(n, v) { attrs[n] = String(v); },
    hasAttribute(n) { return n in attrs; },
    get dataset() { return { started: attrs['data-started'] }; },
  };
});
const body = { appendChild() {}, addEventListener() {}, style: {} };
globalThis.document = {
  readyState: 'complete',
  body, documentElement: body,
  getElementById() { return body; },
  querySelector(sel) { return sel.includes('data-started') ? (els[0] || null) : null; },
  querySelectorAll(sel) { return sel.includes('data-started') ? els : []; },
  addEventListener(t, f) { (handlers[t] = handlers[t] || []).push(f); },
  removeEventListener() {},
  createElement() { return { style: {}, appendChild() {} }; },
};
globalThis.window = globalThis;
globalThis.addEventListener = document.addEventListener.bind(document);
globalThis.MutationObserver = class { constructor(cb) { this.cb = cb; } observe() {} disconnect() {} takeRecords() { return []; } };
globalThis.setInterval = (f, ms) => { timers.push({ f, ms }); return timers.length; };
globalThis.clearInterval = () => {};
vm.runInThisContext(src, { filename: 'timer.js' });
const fire = t => (handlers[t] || []).forEach(f => f({ type: t }));
fire('DOMContentLoaded');
fire('load');
const snap = () => els.map(e => e.textContent);
const first = snap();
FIXED += 1000;
timers.slice().forEach(t => t.f());
const second = snap();
console.log(JSON.stringify({ first, second, intervals: timers.length, ms: timers.map(t => t.ms) }));
`
