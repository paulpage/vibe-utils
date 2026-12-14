// loctree counts lines of code in the current working directory using scc
// (github.com/boyter/scc) as a library and serves an HTML page for exploring
// the counts as a collapsible tree, filterable by language.
//
//	go run . [-addr localhost:3000]
package main

import (
	"bytes"
	"encoding/json"
	"flag"
	"fmt"
	"html"
	"html/template"
	"io"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/boyter/gocodewalker"
	"github.com/boyter/scc/v3/processor"
	"github.com/starfederation/datastar-go/datastar"
)

type fileResult struct {
	Path     []string // path segments relative to root
	Language string
	Code     int64
	Comment  int64
	Blank    int64
}

// node is the compact tree serialised into the page.
// Directories: {"n":name,"d":[children...]}
// Files:       {"n":name,"f":[langIndex, code, comment, blank]}
type node struct {
	Name     string  `json:"n"`
	Children []*node `json:"d,omitempty"`
	File     []int64 `json:"f,omitempty"`
	childIdx map[string]*node
}

func main() {
	addr := flag.String("addr", "localhost:3000", "address to listen on")
	flag.Parse()

	root, err := os.Getwd()
	if err != nil {
		fatal(err)
	}
	processor.ProcessConstants()

	// Every page load recounts, so refreshing the browser picks up changes.
	http.HandleFunc("GET /{$}", func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		results := count(root)
		tree, langs := buildTree(filepath.Base(root), results)

		var buf bytes.Buffer
		if err := renderHTML(&buf, root, tree, langs, len(results)); err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = buf.WriteTo(w)
		log.Printf("counted %d files in %s", len(results), time.Since(start).Round(time.Millisecond))
	})

	// File preview, requested by Datastar when a file row is clicked. Paths are
	// opened through os.Root so they can't escape the counted directory.
	rootDir, err := os.OpenRoot(root)
	if err != nil {
		fatal(err)
	}
	http.HandleFunc("GET /preview", func(w http.ResponseWriter, r *http.Request) {
		sse := datastar.NewSSE(w, r)
		p := r.URL.Query().Get("path")
		if p == "" {
			_ = sse.PatchElements(`<aside id="preview"></aside>`)
			return
		}
		_ = sse.PatchElements(renderPreview(rootDir, p))
	})

	log.Printf("serving line counts for %s at http://%s", root, *addr)
	fatal(http.ListenAndServe(*addr, nil))
}

func fatal(err error) {
	fmt.Fprintln(os.Stderr, "error:", err)
	os.Exit(1)
}

// count walks root (honouring .gitignore/.ignore like scc does) and counts every
// recognised file in parallel.
func count(root string) []fileResult {
	files := make(chan *gocodewalker.File, 1000)
	walker := gocodewalker.NewParallelFileWalker([]string{root}, files)
	walker.IncludeHidden = true
	walker.ExcludeDirectory = []string{".git", ".hg", ".svn"}
	walker.CustomIgnore = []string{".sccignore"}
	walker.SetErrorHandler(func(e error) bool { return true })
	go func() { _ = walker.Start() }()

	resultsCh := make(chan fileResult, 1000)
	var wg sync.WaitGroup
	for i := 0; i < runtime.NumCPU(); i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for f := range files {
				if r, ok := countFile(root, f); ok {
					resultsCh <- r
				}
			}
		}()
	}
	go func() { wg.Wait(); close(resultsCh) }()

	var results []fileResult
	for r := range resultsCh {
		results = append(results, r)
	}
	return results
}

// countFile mirrors what scc's own file worker does for a single file.
func countFile(root string, f *gocodewalker.File) (fileResult, bool) {
	info, err := os.Lstat(f.Location)
	if err != nil || !info.Mode().IsRegular() {
		return fileResult{}, false
	}
	// scc doesn't count ignore files by default
	if f.Filename == ".gitignore" || f.Filename == ".ignore" {
		return fileResult{}, false
	}
	if possible, _ := processor.DetectLanguage(f.Filename); len(possible) == 0 {
		return fileResult{}, false
	}
	content, err := os.ReadFile(f.Location)
	if err != nil {
		return fileResult{}, false
	}
	job, ok := analyze(f.Filename, content, nil)
	if !ok {
		return fileResult{}, false
	}

	rel, err := filepath.Rel(root, f.Location)
	if err != nil {
		rel = f.Location
	}
	return fileResult{
		Path:     strings.Split(filepath.ToSlash(rel), "/"),
		Language: job.Language,
		Code:     job.Code,
		Comment:  job.Comment,
		Blank:    job.Blank,
	}, true
}

// analyze detects the language of a file and counts it with scc, the same way
// scc's own file worker does. cb, if set, receives the type of every line.
func analyze(filename string, content []byte, cb processor.FileJobCallback) (*processor.FileJob, bool) {
	possible, _ := processor.DetectLanguage(filename)
	if len(possible) == 0 {
		return nil, false
	}
	job := &processor.FileJob{
		Filename:          filename,
		PossibleLanguages: possible,
		Content:           content,
		Bytes:             int64(len(content)),
		Callback:          cb,
	}
	job.Language = processor.DetermineLanguage(job.Filename, job.Language, job.PossibleLanguages, content)
	if job.Language == processor.SheBang {
		head := content
		if len(head) > 200 {
			head = head[:200]
		}
		lang, err := processor.DetectSheBang(string(head))
		if err != nil {
			return nil, false
		}
		job.Language = lang
		processor.LoadLanguageFeature(lang)
	}

	processor.CountStats(job)
	if job.Binary {
		return nil, false
	}
	return job, true
}

// lineTypes records scc's classification of each line, for the preview.
type lineTypes []processor.LineType

func (l *lineTypes) ProcessLine(_ *processor.FileJob, _ int64, t processor.LineType) bool {
	*l = append(*l, t)
	return true
}

const maxPreviewBytes = 1 << 20

// renderPreview returns the #preview element for a file under root, as HTML
// for Datastar to patch into the page.
func renderPreview(root *os.Root, relPath string) string {
	var b strings.Builder
	esc := html.EscapeString
	header := func(meta string) {
		b.WriteString(`<aside id="preview"><div class="ph"><strong>`)
		b.WriteString(esc(relPath))
		b.WriteString(`</strong><span class="muted">`)
		b.WriteString(meta)
		b.WriteString(`</span><button class="close" title="Close" data-on:click="@get('/preview')">&times;</button></div>`)
	}

	name := filepath.ToSlash(filepath.Clean(relPath))
	info, err := root.Stat(name)
	if err != nil || !info.Mode().IsRegular() {
		header("")
		b.WriteString(`<p class="msg">Can't open this file.</p></aside>`)
		return b.String()
	}
	f, err := root.Open(name)
	if err != nil {
		header("")
		b.WriteString(`<p class="msg">Can't open this file.</p></aside>`)
		return b.String()
	}
	defer f.Close()
	content, _ := io.ReadAll(io.LimitReader(f, maxPreviewBytes))

	var types lineTypes
	job, ok := analyze(filepath.Base(name), content, &types)
	if !ok {
		header("")
		b.WriteString(`<p class="msg">Binary or unrecognised file.</p></aside>`)
		return b.String()
	}

	meta := fmt.Sprintf("%s &middot; %d code &middot; %d comments &middot; %d blank",
		esc(job.Language), job.Code, job.Comment, job.Blank)
	if info.Size() > maxPreviewBytes {
		meta += " &middot; showing first 1 MiB"
	}
	header(meta)

	b.WriteString(`<pre>`)
	lines := strings.Split(strings.TrimSuffix(strings.ReplaceAll(string(content), "\r\n", "\n"), "\n"), "\n")
	for i, line := range lines {
		cls := "l"
		if i < len(types) {
			switch types[i] {
			case processor.LINE_COMMENT:
				cls = "l c"
			case processor.LINE_BLANK:
				cls = "l b"
			}
		}
		b.WriteString(`<span class="` + cls + `">`)
		b.WriteString(esc(line))
		b.WriteString(`</span>`)
	}
	b.WriteString(`</pre></aside>`)
	return b.String()
}

func buildTree(rootName string, results []fileResult) (*node, []string) {
	langSet := map[string]bool{}
	for _, r := range results {
		langSet[r.Language] = true
	}
	langs := make([]string, 0, len(langSet))
	for l := range langSet {
		langs = append(langs, l)
	}
	sort.Strings(langs)
	langIdx := map[string]int64{}
	for i, l := range langs {
		langIdx[l] = int64(i)
	}

	root := &node{Name: rootName, Children: []*node{}, childIdx: map[string]*node{}}
	for _, r := range results {
		cur := root
		for _, dir := range r.Path[:len(r.Path)-1] {
			next, ok := cur.childIdx[dir]
			if !ok {
				next = &node{Name: dir, Children: []*node{}, childIdx: map[string]*node{}}
				cur.childIdx[dir] = next
				cur.Children = append(cur.Children, next)
			}
			cur = next
		}
		cur.Children = append(cur.Children, &node{
			Name: r.Path[len(r.Path)-1],
			File: []int64{langIdx[r.Language], r.Code, r.Comment, r.Blank},
		})
	}
	return root, langs
}

func renderHTML(w io.Writer, root string, tree *node, langs []string, fileCount int) error {
	treeJSON, err := json.Marshal(tree)
	if err != nil {
		return err
	}
	langJSON, _ := json.Marshal(langs)

	return page.Execute(w, map[string]any{
		"Root":      root,
		"Generated": time.Now().Format("2006-01-02 15:04"),
		"Files":     fileCount,
		"Tree":      template.JS(treeJSON),
		"Langs":     template.JS(langJSON),
	})
}

var page = template.Must(template.New("page").Parse(`<!DOCTYPE html>
<html lang="en">
<head>
<meta charset="utf-8">
<meta name="viewport" content="width=device-width, initial-scale=1">
<title>loctree: {{.Root}}</title>
<style>
  :root { --bg:#fff; --fg:#1f2328; --muted:#656d76; --line:#d0d7de; --hover:#f6f8fa; --bar:#4c8eda; --chip:#eef1f4; --sel:#ddeafb; --comment:#3d7a3d; }
  @media (prefers-color-scheme: dark) {
    :root { --bg:#0d1117; --fg:#e6edf3; --muted:#8d96a0; --line:#30363d; --hover:#161b22; --bar:#3f7fca; --chip:#21262d; --sel:#1c2d45; --comment:#7fb57f; }
  }
  * { box-sizing: border-box; }
  body { margin:0; font:14px/1.45 system-ui, -apple-system, "Segoe UI", sans-serif; background:var(--bg); color:var(--fg); }
  header { position:sticky; top:0; z-index:2; background:var(--bg); border-bottom:1px solid var(--line); padding:12px 20px; }
  h1 { font-size:16px; margin:0 0 2px; }
  .meta { color:var(--muted); font-size:12px; margin-bottom:10px; }
  .filters { display:flex; flex-wrap:wrap; gap:6px; align-items:center; }
  .filters label { display:inline-flex; align-items:center; gap:4px; background:var(--chip); border-radius:12px; padding:2px 10px 2px 6px; cursor:pointer; user-select:none; font-size:13px; }
  .filters label.off { opacity:.45; }
  .filters label small { color:var(--muted); }
  .filters button { font:inherit; font-size:12px; padding:2px 10px; border:1px solid var(--line); background:var(--bg); color:var(--fg); border-radius:6px; cursor:pointer; }
  .filters input[type=search] { font:inherit; font-size:13px; padding:2px 8px; border:1px solid var(--line); border-radius:6px; background:var(--bg); color:var(--fg); width:160px; }
  main { display:flex; align-items:flex-start; gap:20px; padding:8px 20px 40px; }
  table { border-collapse:collapse; flex:none; }
  th { text-align:right; font-weight:600; color:var(--muted); font-size:12px; padding:6px 8px; border-bottom:1px solid var(--line); position:sticky; top:var(--hdr,0); background:var(--bg); cursor:pointer; white-space:nowrap; }
  th:first-child { text-align:left; }
  th.sorted::after { content:" \25BE"; }
  td { padding:2px 8px; text-align:right; font-variant-numeric:tabular-nums; white-space:nowrap; }
  td.name { text-align:left; padding-right:24px; }
  tr:hover td { background:var(--hover); }
  tr.file { cursor:pointer; }
  tr.selected td { background:var(--sel); }
  .tw { display:inline-block; width:14px; color:var(--muted); cursor:pointer; }
  .dir > .label { font-weight:600; cursor:pointer; }
  #preview { flex:1; min-width:0; position:sticky; top:calc(var(--hdr,0px) + 8px); height:calc(100vh - var(--hdr,0px) - 16px);
             display:flex; flex-direction:column; border:1px solid var(--line); border-radius:8px; overflow:hidden; }
  #preview:empty { display:none; }
  #preview .ph { display:flex; align-items:baseline; gap:10px; padding:8px 12px; border-bottom:1px solid var(--line); }
  #preview .ph strong { font-size:13px; overflow-wrap:anywhere; }
  #preview .ph .muted { font-size:12px; flex:1; }
  #preview .close { font:inherit; font-size:18px; line-height:1; border:0; background:none; color:var(--muted); cursor:pointer; padding:0 4px; }
  #preview .msg { padding:12px; color:var(--muted); }
  #preview pre { margin:0; padding:8px 0; overflow:auto; flex:1; counter-reset:ln; tab-size:4; font:12px/1.5 ui-monospace, Consolas, "Cascadia Mono", monospace; }
  #preview .l { display:block; padding-right:12px; min-height:1.5em; }
  #preview .l::before { counter-increment:ln; content:counter(ln); display:inline-block; width:3.5em; margin-right:1em; text-align:right; color:var(--muted); user-select:none; }
  #preview .l.c { color:var(--comment); }
  .bar { display:inline-block; height:8px; background:var(--bar); border-radius:2px; vertical-align:middle; }
  td.barcell { width:120px; text-align:left; }
  .muted { color:var(--muted); }
</style>
</head>
<body>
<header>
  <h1>{{.Root}}</h1>
  <div class="meta">{{.Files}} files counted with scc &middot; generated {{.Generated}}</div>
  <div class="filters" id="filters">
    <button id="all">All</button><button id="none">None</button>
    <button id="expand">Expand all</button><button id="collapse">Collapse all</button>
    <input type="search" id="search" placeholder="Filter by path...">
  </div>
</header>
<main>
  <table>
    <thead><tr>
      <th data-k="name">Name</th>
      <th data-k="code" class="sorted">Code</th>
      <th data-k="comment">Comments</th>
      <th data-k="blank">Blank</th>
      <th data-k="lines">Lines</th>
      <th data-k="files">Files</th>
      <th>% of parent</th>
    </tr></thead>
    <tbody id="rows" data-on:click="evt.target.closest('tr.file') && @get('/preview?path=' + encodeURIComponent(evt.target.closest('tr.file').dataset.path))"></tbody>
  </table>
  <aside id="preview"></aside>
</main>
<script type="module" src="https://cdn.jsdelivr.net/gh/starfederation/datastar@1.0.5/bundles/datastar.js"></script>
<script>
const TREE = {{.Tree}};
const LANGS = {{.Langs}};

const enabled = new Set(LANGS.map((_, i) => i));
const open = new Set([""]);
let sortKey = "code";
let query = "";
let selected = null; // path of the file shown in the preview panel

// Give every node a path and per-language totals so filtering is cheap.
(function prep(n, path) {
  n.path = path;
  n.byLang = {};
  if (n.f) {
    n.byLang[n.f[0]] = [n.f[1], n.f[2], n.f[3], 1];
    return;
  }
  for (const c of n.d) {
    prep(c, path ? path + "/" + c.n : c.n);
    for (const k in c.byLang) {
      const a = n.byLang[k] || (n.byLang[k] = [0, 0, 0, 0]);
      const b = c.byLang[k];
      a[0] += b[0]; a[1] += b[1]; a[2] += b[2]; a[3] += b[3];
    }
  }
})(TREE, "");

function totals(n) {
  const t = { code: 0, comment: 0, blank: 0, files: 0 };
  for (const k in n.byLang) {
    if (!enabled.has(+k)) continue;
    const a = n.byLang[k];
    t.code += a[0]; t.comment += a[1]; t.blank += a[2]; t.files += a[3];
  }
  t.lines = t.code + t.comment + t.blank;
  return t;
}

function matches(n) {
  if (!query) return true;
  if (n.path.toLowerCase().includes(query)) return true;
  return n.d ? n.d.some(matches) : false;
}

function renderFilters() {
  const box = document.getElementById("filters");
  box.querySelectorAll("label").forEach(l => l.remove());
  const order = LANGS.map((name, i) => ({ name, i, code: (TREE.byLang[i] || [0])[0] }))
                     .sort((a, b) => b.code - a.code);
  const anchor = document.getElementById("all");
  for (const { name, i, code } of order) {
    const l = document.createElement("label");
    l.className = enabled.has(i) ? "" : "off";
    l.title = "Click to toggle, alt+click to show only this language";
    const cb = document.createElement("input");
    cb.type = "checkbox"; cb.checked = enabled.has(i);
    l.append(cb, document.createTextNode(name + " "));
    const s = document.createElement("small"); s.textContent = code.toLocaleString();
    l.append(s);
    l.addEventListener("click", e => {
      e.preventDefault();
      if (e.altKey) { enabled.clear(); enabled.add(i); }
      else if (enabled.has(i)) enabled.delete(i); else enabled.add(i);
      update();
    });
    box.insertBefore(l, anchor);
  }
}

function render() {
  const tbody = document.getElementById("rows");
  const frag = document.createDocumentFragment();
  const rootT = totals(TREE);
  addRow(frag, TREE, 0, rootT, rootT);
  tbody.replaceChildren(frag);
}

function addRow(frag, n, depth, t, parentT) {
  const tr = document.createElement("tr");
  const isDir = !!n.d;
  const isOpen = open.has(n.path) || (!!query && !!n.d);
  tr.className = isDir ? "dir" : "file";

  const name = document.createElement("td");
  name.className = "name";
  name.style.paddingLeft = (8 + depth * 18) + "px";
  const tw = document.createElement("span");
  tw.className = "tw";
  tw.textContent = isDir ? (isOpen ? "▾" : "▸") : "";
  const label = document.createElement("span");
  label.className = "label";
  label.textContent = isDir && depth > 0 ? n.n + "/" : n.n;
  name.append(tw, label);
  if (!isDir) {
    // Clicks are handled by Datastar on #rows, which requests /preview.
    tr.dataset.path = n.path;
    tr.title = LANGS[n.f[0]];
    if (n.path === selected) tr.classList.add("selected");
  }
  if (isDir) {
    name.addEventListener("click", () => {
      if (open.has(n.path)) open.delete(n.path); else open.add(n.path);
      render();
    });
  }
  tr.append(name);

  for (const k of ["code", "comment", "blank", "lines", "files"]) {
    const td = document.createElement("td");
    td.textContent = t[k].toLocaleString();
    if (k !== "code") td.className = "muted";
    tr.append(td);
  }
  const pct = parentT.code ? t.code / parentT.code : 0;
  const bc = document.createElement("td");
  bc.className = "barcell";
  const bar = document.createElement("span");
  bar.className = "bar"; bar.style.width = Math.round(pct * 80) + "px";
  const pt = document.createElement("span");
  pt.className = "muted"; pt.style.marginLeft = "6px"; pt.style.fontSize = "12px";
  pt.textContent = depth === 0 ? "" : (pct * 100).toFixed(1) + "%";
  bc.append(bar, pt);
  tr.append(bc);
  frag.append(tr);

  if (isDir && isOpen) {
    const kids = n.d
      .map(c => ({ c, t: totals(c) }))
      .filter(x => x.t.files > 0 && matches(x.c));
    kids.sort((a, b) => {
      if (sortKey === "name") {
        if (!!a.c.d !== !!b.c.d) return a.c.d ? -1 : 1;
        return a.c.n.localeCompare(b.c.n);
      }
      return b.t[sortKey] - a.t[sortKey] || a.c.n.localeCompare(b.c.n);
    });
    for (const { c, t: ct } of kids) addRow(frag, c, depth + 1, ct, t);
  }
}

function update() { renderFilters(); render(); }

function setOpenAll(n, on) {
  if (!n.d) return;
  if (on) open.add(n.path); else if (n.path) open.delete(n.path);
  n.d.forEach(c => setOpenAll(c, on));
}

document.getElementById("all").onclick = () => { LANGS.forEach((_, i) => enabled.add(i)); update(); };
document.getElementById("none").onclick = () => { enabled.clear(); update(); };
document.getElementById("expand").onclick = () => { setOpenAll(TREE, true); render(); };
document.getElementById("collapse").onclick = () => { setOpenAll(TREE, false); render(); };
document.getElementById("search").oninput = e => { query = e.target.value.trim().toLowerCase(); render(); };
document.querySelectorAll("th[data-k]").forEach(th => th.onclick = () => {
  sortKey = th.dataset.k;
  document.querySelectorAll("th").forEach(x => x.classList.toggle("sorted", x === th));
  render();
});
// Highlight the previewed file; Datastar does the fetching.
function select(path) {
  selected = path;
  document.querySelectorAll("#rows tr.file").forEach(tr => tr.classList.toggle("selected", tr.dataset.path === path));
}
document.getElementById("rows").addEventListener("click", e => {
  const tr = e.target.closest("tr.file");
  if (tr) select(tr.dataset.path);
});
document.addEventListener("click", e => { if (e.target.closest("#preview .close")) select(null); });

function syncHeader() {
  document.documentElement.style.setProperty("--hdr", document.querySelector("header").offsetHeight + "px");
}
window.addEventListener("resize", syncHeader);

update();
syncHeader();
</script>
</body>
</html>
`))
