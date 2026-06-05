package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"image/color"
	"io"
	"log"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"fyne.io/fyne/v2"
	"fyne.io/fyne/v2/app"
	"fyne.io/fyne/v2/canvas"
	"fyne.io/fyne/v2/container"
	"fyne.io/fyne/v2/dialog"
	"fyne.io/fyne/v2/storage"
	"fyne.io/fyne/v2/theme"
	"fyne.io/fyne/v2/widget"

	htmltomarkdown "github.com/JohannesKaufmann/html-to-markdown/v2"
	"github.com/JohannesKaufmann/html-to-markdown/v2/converter"
	"golang.org/x/net/html"
)

// -----------------------------------------------------------------------
// Defaults (the UI exposes these as editable fields)
// -----------------------------------------------------------------------
const (
	defTopN            = 20
	defMinHTMLLen      = 20
	defMaxPagesPerHost = 300
	defMaxPerPrefix    = 20
	defHTTPTimeoutSec  = 10
	defPerLinkSec      = 30 // overall budget = perLink * #seeds

	defaultUserAgent = "Mozilla/5.0 (Windows NT 10.0; Win64; x64) " +
		"AppleWebKit/537.36 (KHTML, like Gecko) Chrome/124.0 Safari/537.36"

	logCapLines = 2000 // hard cap on lines kept in the log box
)

// ANSI Color (unused in UI, kept for parity)
const (
	Reset  = "\033[0m"
	Red    = "\033[31m"
	Green  = "\033[32m"
	Yellow = "\033[33m"
	Blue   = "\033[34m"
)

// Status colors
var (
	colorIdle    = color.NRGBA{R: 170, G: 190, B: 220, A: 255}
	colorRunning = color.NRGBA{R: 255, G: 200, B: 90, A: 255}
	colorOK      = color.NRGBA{R: 80, G: 220, B: 120, A: 255}
	colorErr     = color.NRGBA{R: 240, G: 90, B: 90, A: 255}
)

// -----------------------------------------------------------------------
// Types
// -----------------------------------------------------------------------
type Page struct {
	URL      string   `json:"url"`
	Prefix   string   `json:"prefix"`
	Links    []string `json:"links"`
	Markdown string   `json:"markdown"`
}

// Config carries every formerly-const knob.
type Config struct {
	TopN            int
	MinHTMLLen      int
	MaxPagesPerHost int
	MaxPerPrefix    int
	HTTPTimeout     time.Duration
	PerLinkBudget   time.Duration
}

// crawlState holds per-run scraper state so we can reset between clicks
// without leaking results from a previous run.
type crawlState struct {
	visited     map[string]bool
	hostCount   map[string]int
	prefixCount map[string]int
	pages       []Page
	mu          sync.Mutex
	client      *http.Client
	cfg         Config
}

func newCrawlState(cfg Config) *crawlState {
	return &crawlState{
		visited:     map[string]bool{},
		hostCount:   map[string]int{},
		prefixCount: map[string]int{},
		client:      &http.Client{Timeout: cfg.HTTPTimeout},
		cfg:         cfg,
	}
}

func GetDownloadDir() string {
	homeDir, err := os.UserHomeDir()
	if err != nil {
		log.Fatalf("Failed to detect home directory: %v", err)
	}
	// Join the home directory with the standard "Downloads" folder name
	downloadDir := filepath.Join(homeDir, "Downloads")
	return downloadDir
}

// =======================================================================
// Custom Theme — readable light-blue text on a dark navy background.
// =======================================================================
type appTheme struct{}

var _ fyne.Theme = (*appTheme)(nil)

func (appTheme) Color(name fyne.ThemeColorName, _ fyne.ThemeVariant) color.Color {
	switch name {
	case theme.ColorNameForeground:
		return color.NRGBA{R: 220, G: 235, B: 255, A: 255}
	case theme.ColorNameBackground:
		return color.NRGBA{R: 18, G: 22, B: 32, A: 255}
	case theme.ColorNameInputBackground:
		return color.NRGBA{R: 28, G: 34, B: 48, A: 255}
	case theme.ColorNameDisabled:
		return color.NRGBA{R: 170, G: 190, B: 220, A: 255}
	case theme.ColorNamePlaceHolder:
		return color.NRGBA{R: 140, G: 160, B: 190, A: 255}
	case theme.ColorNamePrimary:
		return color.NRGBA{R: 90, G: 160, B: 255, A: 255}
	case theme.ColorNameHover:
		return color.NRGBA{R: 40, G: 50, B: 70, A: 255}
	case theme.ColorNameButton:
		return color.NRGBA{R: 35, G: 45, B: 65, A: 255}
	}
	return theme.DefaultTheme().Color(name, theme.VariantDark)
}

func (appTheme) Font(s fyne.TextStyle) fyne.Resource     { return theme.DefaultTheme().Font(s) }
func (appTheme) Icon(n fyne.ThemeIconName) fyne.Resource { return theme.DefaultTheme().Icon(n) }
func (appTheme) Size(n fyne.ThemeSizeName) float32       { return theme.DefaultTheme().Size(n) }

// =======================================================================
// Searcher
// =======================================================================
type Searcher struct {
	Client    *http.Client
	UserAgent string
	PerQuery  int
	Debug     bool
}

func NewSearcher(cfg Config) *Searcher {
	return &Searcher{
		Client:    &http.Client{Timeout: cfg.HTTPTimeout},
		UserAgent: defaultUserAgent,
		PerQuery:  cfg.TopN,
		Debug:     false,
	}
}

func (s *Searcher) SearchEngineQuery(ctx context.Context, queries []string, engine string) ([]string, error) {
	engine = strings.ToLower(strings.TrimSpace(engine))

	var fn func(context.Context, string, int) ([]string, error)
	switch engine {
	case "bing":
		fn = s.bingSearch
	case "duckduckgo", "ddg":
		fn = s.duckduckgoSearch
	default:
		return nil, fmt.Errorf("unknown search engine %q (want \"bing\" or \"duckduckgo\")", engine)
	}

	seen := map[string]bool{}
	var out []string
	for _, q := range queries {
		if ctx.Err() != nil {
			break
		}
		q = strings.TrimSpace(q)
		if q == "" {
			continue
		}
		results, err := fn(ctx, q, s.PerQuery)
		if err != nil {
			fmt.Fprintf(os.Stderr, "  [search error for %q on %s: %v]\n", q, engine, err)
			continue
		}
		for _, link := range results {
			if seen[link] {
				continue
			}
			seen[link] = true
			out = append(out, link)
		}
	}
	return out, nil
}

func (s *Searcher) Scrape(urls []string) []string {
	seen := map[string]bool{}
	var out []string
	for _, raw := range urls {
		raw = strings.TrimSpace(raw)
		if raw == "" {
			continue
		}
		u, err := url.Parse(raw)
		if err != nil || u.Scheme == "" || u.Host == "" {
			fmt.Fprintf(os.Stderr, "  [skipping invalid seed URL %q]\n", raw)
			continue
		}
		canonical := u.String()
		if seen[canonical] {
			continue
		}
		seen[canonical] = true
		out = append(out, canonical)
	}
	return out
}

func (s *Searcher) duckduckgoSearch(ctx context.Context, query string, n int) ([]string, error) {
	req, err := http.NewRequestWithContext(ctx, "POST", "https://html.duckduckgo.com/html/",
		strings.NewReader(url.Values{"q": {query}}.Encode()))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("User-Agent", s.UserAgent)

	resp, err := s.Client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, err
	}

	doc, err := html.Parse(bytes.NewReader(body))
	if err != nil {
		return nil, err
	}

	seen := map[string]bool{}
	var links []string
	var walk func(*html.Node)
	walk = func(node *html.Node) {
		if len(links) >= n {
			return
		}
		if node.Type == html.ElementNode && node.Data == "a" {
			for _, a := range node.Attr {
				if a.Key != "href" {
					continue
				}
				href := strings.TrimSpace(a.Val)
				if parsed, err := url.Parse(href); err == nil {
					if uddg := parsed.Query().Get("uddg"); uddg != "" {
						href, _ = url.QueryUnescape(uddg)
					}
				}
				if !strings.HasPrefix(href, "http") ||
					strings.Contains(href, "duckduckgo.com") ||
					seen[href] {
					continue
				}
				seen[href] = true
				links = append(links, href)
			}
		}
		for c := node.FirstChild; c != nil; c = c.NextSibling {
			walk(c)
		}
	}
	walk(doc)
	return links, nil
}

func (s *Searcher) bingSearch(ctx context.Context, query string, n int) ([]string, error) {
	u := "https://www.bing.com/search?q=" + url.QueryEscape(query)
	req, err := http.NewRequestWithContext(ctx, "GET", u, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", s.UserAgent)
	req.Header.Set("Accept", "text/html,application/xhtml+xml,application/xml;q=0.9,*/*;q=0.8")
	req.Header.Set("Accept-Language", "en-US,en;q=0.9")

	resp, err := s.Client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, err
	}

	doc, err := html.Parse(bytes.NewReader(body))
	if err != nil {
		return nil, err
	}

	hasClass := func(node *html.Node, want string) bool {
		if node.Type != html.ElementNode {
			return false
		}
		for _, a := range node.Attr {
			if a.Key == "class" {
				for _, c := range strings.Fields(a.Val) {
					if c == want {
						return true
					}
				}
			}
		}
		return false
	}

	var firstResultLink func(*html.Node) string
	firstResultLink = func(node *html.Node) string {
		if node.Type == html.ElementNode && node.Data == "a" {
			for _, a := range node.Attr {
				if a.Key != "href" {
					continue
				}
				href := strings.TrimSpace(a.Val)
				if strings.HasPrefix(href, "http") &&
					!strings.Contains(href, "bing.com") &&
					!strings.Contains(href, "microsoft.com/") &&
					!strings.Contains(href, "go.microsoft.com") {
					return href
				}
			}
		}
		for c := node.FirstChild; c != nil; c = c.NextSibling {
			if got := firstResultLink(c); got != "" {
				return got
			}
		}
		return ""
	}

	seen := map[string]bool{}
	var links []string
	var walk func(*html.Node)
	walk = func(node *html.Node) {
		if len(links) >= n {
			return
		}
		if hasClass(node, "b_algo") {
			if href := firstResultLink(node); href != "" && !seen[href] {
				seen[href] = true
				links = append(links, href)
			}
			return
		}
		for c := node.FirstChild; c != nil; c = c.NextSibling {
			walk(c)
		}
	}
	walk(doc)
	return links, nil
}

// =======================================================================
// Helpers / boilerplate stripping / scraper
// =======================================================================

func pathPrefix(rawURL string) string {
	u, err := url.Parse(rawURL)
	if err != nil {
		return rawURL
	}
	parts := strings.Split(strings.TrimRight(u.Path, "/"), "/")
	if len(parts) > 1 {
		parts = parts[:len(parts)-1]
	}
	return u.Host + strings.Join(parts, "/")
}

func extractLinks(n *html.Node, pageURL, baseHost string) []string {
	base, _ := url.Parse(pageURL)
	var links []string
	var walk func(*html.Node)
	walk = func(n *html.Node) {
		if n.Type == html.ElementNode && n.Data == "a" {
			for _, a := range n.Attr {
				if a.Key == "href" {
					resolved, err := base.Parse(strings.TrimSpace(a.Val))
					if err == nil && resolved.Host == baseHost {
						resolved.Fragment = ""
						links = append(links, resolved.String())
					}
				}
			}
		}
		for c := n.FirstChild; c != nil; c = c.NextSibling {
			walk(c)
		}
	}
	walk(n)
	return links
}

var stripTags = map[string]bool{
	"script": true, "style": true, "noscript": true,
	"header": true, "footer": true, "aside": true,
	"form": true, "iframe": true, "svg": true, "template": true,
}

var stripRoles = map[string]bool{
	"navigation": true, "banner": true, "contentinfo": true,
	"complementary": true, "search": true,
}

var stripClassSubstrings = []string{
	"cookie", "consent", "gdpr",
	"newsletter", "subscribe",
	"social", "share",
	"breadcrumb",
	"sidebar",
	"modal", "popup", "overlay",
	"advert", "promo",
}

func shouldStrip(n *html.Node) bool {
	if n.Type == html.CommentNode {
		return true
	}
	if n.Type != html.ElementNode {
		return false
	}
	if stripTags[n.Data] {
		return true
	}
	for _, a := range n.Attr {
		switch a.Key {
		case "aria-hidden":
			if strings.EqualFold(a.Val, "true") {
				return true
			}
		case "role":
			if stripRoles[strings.ToLower(strings.TrimSpace(a.Val))] {
				return true
			}
		case "class", "id":
			val := strings.ToLower(a.Val)
			for _, sub := range stripClassSubstrings {
				if strings.Contains(val, sub) {
					return true
				}
			}
		}
	}
	return false
}

func stripBoilerplate(n *html.Node) {
	c := n.FirstChild
	for c != nil {
		next := c.NextSibling
		if shouldStrip(c) {
			n.RemoveChild(c)
		} else {
			stripBoilerplate(c)
		}
		c = next
	}
}

func htmlNodeToMarkdown(doc *html.Node, pageURL string) string {
	opts := []converter.ConvertOptionFunc{}
	if u, err := url.Parse(pageURL); err == nil && u.Scheme != "" && u.Host != "" {
		opts = append(opts, converter.WithDomain(u.Scheme+"://"+u.Host))
	}
	md, err := htmltomarkdown.ConvertNode(doc, opts...)
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(md))
}

func scrape(ctx context.Context, st *crawlState, baseHost, rawURL string, wg *sync.WaitGroup, log func(string)) {
	defer wg.Done()

	// Fast bail if the overall run is already over budget / cancelled.
	if ctx.Err() != nil {
		return
	}

	prefix := pathPrefix(rawURL)

	st.mu.Lock()
	if st.visited[rawURL] {
		st.mu.Unlock()
		return
	}
	if st.hostCount[baseHost] >= st.cfg.MaxPagesPerHost {
		st.mu.Unlock()
		log(fmt.Sprintf("  [host limit reached for %s]", baseHost))
		return
	}
	if st.prefixCount[prefix] >= st.cfg.MaxPerPrefix {
		st.mu.Unlock()
		return
	}
	st.visited[rawURL] = true
	st.hostCount[baseHost]++
	st.prefixCount[prefix]++
	st.mu.Unlock()

	req, err := http.NewRequestWithContext(ctx, "GET", rawURL, nil)
	if err != nil {
		return
	}
	resp, err := st.client.Do(req)
	if err != nil || resp.StatusCode != 200 {
		if resp != nil {
			resp.Body.Close()
		}
		return
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return
	}
	if len(body) < st.cfg.MinHTMLLen {
		log(fmt.Sprintf("  [skipping %s — response too short]", rawURL))
		return
	}

	doc, err := html.Parse(bytes.NewReader(body))
	if err != nil {
		return
	}

	stripBoilerplate(doc)

	links := extractLinks(doc, rawURL, baseHost)
	markdown := htmlNodeToMarkdown(doc, rawURL)

	st.mu.Lock()
	st.pages = append(st.pages, Page{
		URL:      rawURL,
		Prefix:   prefix,
		Links:    links,
		Markdown: markdown,
	})
	st.mu.Unlock()

	log(rawURL)

	for _, link := range links {
		if ctx.Err() != nil {
			return
		}
		wg.Add(1)
		go scrape(ctx, st, baseHost, link, wg, log)
	}
}

// =======================================================================
// Orchestration
// =======================================================================

func loadInputJSON(path string) ([]string, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var arr []string
	if err := json.Unmarshal(raw, &arr); err == nil {
		return arr, nil
	}
	var wrap struct {
		Items   []string `json:"items"`
		URLs    []string `json:"urls"`
		Queries []string `json:"queries"`
	}
	if err := json.Unmarshal(raw, &wrap); err != nil {
		return nil, fmt.Errorf("input JSON must be a string array or {items|urls|queries: [...]}: %w", err)
	}
	switch {
	case len(wrap.Items) > 0:
		return wrap.Items, nil
	case len(wrap.URLs) > 0:
		return wrap.URLs, nil
	case len(wrap.Queries) > 0:
		return wrap.Queries, nil
	}
	return nil, fmt.Errorf("input JSON contained no usable strings")
}

// runPipeline resolves seeds, runs the crawl, writes the JSON output.
// Returns (pagesWritten, outPath, error).
func runPipeline(ctx context.Context, items []string, useSearch bool, engine string,
	outDir, outName string, cfg Config, log func(string)) (int, string, error) {

	log(fmt.Sprintf("Loaded %d items", len(items)))

	searcher := NewSearcher(cfg)

	var seeds []string
	var err error
	if useSearch {
		log(fmt.Sprintf("Running %d queries via %s...", len(items), engine))
		seeds, err = searcher.SearchEngineQuery(ctx, items, engine)
		if err != nil {
			return 0, "", fmt.Errorf("search: %w", err)
		}
	} else {
		seeds = searcher.Scrape(items)
	}
	log(fmt.Sprintf("Got %d unique seed URLs, starting crawl...", len(seeds)))

	// Now that we know seed count, derive the overall deadline.
	overall := cfg.PerLinkBudget * time.Duration(max1(len(seeds)))
	runCtx, cancel := context.WithTimeout(ctx, overall)
	defer cancel()
	log(fmt.Sprintf("Overall crawl budget: %s (%s/link × %d links)",
		overall.Truncate(time.Second), cfg.PerLinkBudget, len(seeds)))

	st := newCrawlState(cfg)
	var wg sync.WaitGroup
	for _, seed := range seeds {
		u, err := url.Parse(seed)
		if err != nil {
			continue
		}
		wg.Add(1)
		go scrape(runCtx, st, u.Host, seed, &wg, log)
	}
	wg.Wait()

	if runCtx.Err() == context.DeadlineExceeded {
		log("⏱  Overall budget exceeded — writing whatever was collected.")
	}

	sort.Slice(st.pages, func(i, j int) bool { return st.pages[i].URL < st.pages[j].URL })

	var filtered []Page
	for _, p := range st.pages {
		if utf8.RuneCountInString(p.Markdown) >= 20 {
			filtered = append(filtered, p)
		}
	}

	if !strings.HasSuffix(strings.ToLower(outName), ".json") {
		outName += ".json"
	}
	outPath := filepath.Join(outDir, outName)
	f, err := os.Create(outPath)
	if err != nil {
		return 0, "", fmt.Errorf("creating output file: %w", err)
	}
	defer f.Close()
	enc := json.NewEncoder(f)
	enc.SetIndent("", "  ")
	if err := enc.Encode(filtered); err != nil {
		return 0, "", fmt.Errorf("writing JSON: %w", err)
	}

	log(fmt.Sprintf("Done. %d pages written to %s", len(filtered), outPath))
	return len(filtered), outPath, nil
}

func max1(n int) int {
	if n < 1 {
		return 1
	}
	return n
}

// =======================================================================
// UI helpers
// =======================================================================

func atoiOr(s string, def int) int {
	v, err := strconv.Atoi(strings.TrimSpace(s))
	if err != nil || v <= 0 {
		return def
	}
	return v
}

// numEntry builds a small entry preloaded with `def` and validated to ints.
func numEntry(def int) *widget.Entry {
	e := widget.NewEntry()
	e.SetText(strconv.Itoa(def))
	e.Validator = func(s string) error {
		if _, err := strconv.Atoi(strings.TrimSpace(s)); err != nil {
			return fmt.Errorf("must be an integer")
		}
		return nil
	}
	return e
}

// =======================================================================
// Fyne UI
// =======================================================================
func main() {
	a := app.New()
	a.Settings().SetTheme(&appTheme{})

	w := a.NewWindow("Capy Scraper")
	w.Resize(fyne.NewSize(820, 780))

	// --- Input JSON picker ---
	inputPathEntry := widget.NewEntry()
	inputPathEntry.SetPlaceHolder("Path to input JSON (string array)...")
	pickInputBtn := widget.NewButton("Browse...", func() {
		fd := dialog.NewFileOpen(func(rc fyne.URIReadCloser, err error) {
			if err != nil || rc == nil {
				return
			}
			defer rc.Close()
			inputPathEntry.SetText(rc.URI().Path())
		}, w)
		fd.SetFilter(storage.NewExtensionFileFilter([]string{".json"}))
		fd.Show()
	})
	inputRow := container.NewBorder(nil, nil, nil, pickInputBtn, inputPathEntry)

	// --- Paste-directly mode ---
	pasteEntry := widget.NewMultiLineEntry()
	pasteEntry.SetPlaceHolder("Paste one URL or query per line, e.g.\nhttps://example.com\nhttps://another.com")
	pasteEntry.SetMinRowsVisible(6)
	pasteEntry.Hide()

	pasteCheck := widget.NewCheck("Paste URLs/queries directly (one per line)", func(checked bool) {
		if checked {
			inputRow.Hide()
			pasteEntry.Show()
		} else {
			inputRow.Show()
			pasteEntry.Hide()
		}
	})

	pasteCheck.SetChecked(true)
	// --- Mode + engine selector ---
	useSearchCheck := widget.NewCheck("Use search engine (otherwise treat input as direct URLs)", nil)
	engineSelect := widget.NewSelect([]string{"bing", "duckduckgo"}, nil)
	engineSelect.SetSelected("bing")
	engineSelect.Disable()
	useSearchCheck.OnChanged = func(checked bool) {
		if checked {
			engineSelect.Enable()
		} else {
			engineSelect.Disable()
		}
	}
	modeRow := container.NewBorder(nil, nil, nil, engineSelect, useSearchCheck)

	// --- Tunable parameters (formerly consts) ---
	topNEntry := numEntry(defTopN)
	minHTMLEntry := numEntry(defMinHTMLLen)
	maxHostEntry := numEntry(defMaxPagesPerHost)
	maxPrefixEntry := numEntry(defMaxPerPrefix)
	httpTimeoutEntry := numEntry(defHTTPTimeoutSec)
	perLinkEntry := numEntry(defPerLinkSec)

	paramsGrid := container.New(
		// 4 columns: label, entry, label, entry
		// Using a simple form for cleanliness:
		nil,
	)
	_ = paramsGrid // not used; we'll use widget.Form below

	paramsForm := &widget.Form{
		Items: []*widget.FormItem{
			{Text: "Results per query (topN)", Widget: topNEntry},
			{Text: "Min HTML length (bytes)", Widget: minHTMLEntry},
			{Text: "Max pages per host", Widget: maxHostEntry},
			{Text: "Max pages per path prefix", Widget: maxPrefixEntry},
			{Text: "HTTP timeout (seconds)", Widget: httpTimeoutEntry},
			{Text: "Budget per link (seconds)", Widget: perLinkEntry},
		},
	}

	// --- Output directory + filename ---
	outDirEntry := widget.NewEntry()
	defaultOutDir := GetDownloadDir()
	outDirEntry.SetPlaceHolder(defaultOutDir)
	outDirEntry.SetText(defaultOutDir)
	pickDirBtn := widget.NewButton("Browse...", func() {
		dialog.ShowFolderOpen(func(uri fyne.ListableURI, err error) {
			if err != nil || uri == nil {
				return
			}
			outDirEntry.SetText(uri.Path())
		}, w)
	})
	outDirRow := container.NewBorder(nil, nil, nil, pickDirBtn, outDirEntry)

	outNameEntry := widget.NewEntry()
	outNameEntry.SetPlaceHolder("Output filename (.json appended if missing)")
	outNameEntry.SetText("output.json")

	// --- Status banner (always visible, colored) ---
	statusText := canvas.NewText("Idle", colorIdle)
	statusText.TextStyle = fyne.TextStyle{Bold: true}
	statusText.TextSize = 16

	setStatus := func(msg string, c color.Color) {
		fyne.Do(func() {
			statusText.Text = msg
			statusText.Color = c
			statusText.Refresh()
		})
	}

	// --- Log area + show-logs toggle ---
	showLogsCheck := widget.NewCheck("Show logs (uncheck to save memory on big crawls)", nil)
	showLogsCheck.SetChecked(false)

	logBox := widget.NewMultiLineEntry()
	logBox.Wrapping = fyne.TextWrapWord
	logBox.SetMinRowsVisible(15)
	logBox.Disable()

	logScroll := container.NewScroll(logBox)

	showLogsCheck.OnChanged = func(checked bool) {
		if checked {
			logScroll.Show()
		} else {
			logScroll.Hide()
			// Free the buffer when hidden.
			fyne.Do(func() { logBox.SetText("") })
		}
	}

	var logMu sync.Mutex
	appendLog := func(s string) {
		if !showLogsCheck.Checked {
			return // gated: don't build up text in memory
		}
		logMu.Lock()
		defer logMu.Unlock()
		fyne.Do(func() {
			cur := logBox.Text
			// Hard cap the buffer so the entry can't grow without bound.
			if n := strings.Count(cur, "\n"); n > logCapLines {
				// Drop the oldest ~25% of lines.
				lines := strings.Split(cur, "\n")
				cut := len(lines) - (logCapLines * 3 / 4)
				if cut < 0 {
					cut = 0
				}
				cur = strings.Join(lines[cut:], "\n")
			}
			logBox.SetText(cur + s + "\n")
			logBox.CursorRow = strings.Count(logBox.Text, "\n")
		})
	}

	runBtn := widget.NewButton("Run", nil)
	outDir := GetDownloadDir()
	runBtn.OnTapped = func() {
		outDir = strings.TrimSpace(outDirEntry.Text)
		outName := strings.TrimSpace(outNameEntry.Text)

		if outDir == "" {
			dialog.ShowError(fmt.Errorf("please select an output directory"), w)
			return
		}
		if outName == "" {
			outName = "output.json"
		}

		// Build Config from the widgets.
		cfg := Config{
			TopN:            atoiOr(topNEntry.Text, defTopN),
			MinHTMLLen:      atoiOr(minHTMLEntry.Text, defMinHTMLLen),
			MaxPagesPerHost: atoiOr(maxHostEntry.Text, defMaxPagesPerHost),
			MaxPerPrefix:    atoiOr(maxPrefixEntry.Text, defMaxPerPrefix),
			HTTPTimeout:     time.Duration(atoiOr(httpTimeoutEntry.Text, defHTTPTimeoutSec)) * time.Second,
			PerLinkBudget:   time.Duration(atoiOr(perLinkEntry.Text, defPerLinkSec)) * time.Second,
		}

		// Resolve items from whichever input mode is active.
		var items []string
		if pasteCheck.Checked {
			for _, line := range strings.Split(pasteEntry.Text, "\n") {
				line = strings.TrimSpace(line)
				if line != "" {
					items = append(items, line)
				}
			}
			if len(items) == 0 {
				dialog.ShowError(fmt.Errorf("please paste at least one URL or query"), w)
				return
			}
		} else {
			inputPath := strings.TrimSpace(inputPathEntry.Text)
			if inputPath == "" {
				dialog.ShowError(fmt.Errorf("please select an input JSON file (or switch to paste mode)"), w)
				return
			}
			loaded, err := loadInputJSON(inputPath)
			if err != nil {
				dialog.ShowError(fmt.Errorf("loading input: %w", err), w)
				return
			}
			items = loaded
		}

		useSearch := useSearchCheck.Checked
		engine := engineSelect.Selected
		if engine == "" {
			engine = "bing"
		}

		runBtn.Disable()
		fyne.Do(func() { logBox.SetText("") })
		setStatus("Running...", colorRunning)
		appendLog("=== Starting run ===")

		go func() {
			start := time.Now()
			defer fyne.Do(func() { runBtn.Enable() })

			// Outer cap = a little more than the worst case so a stuck
			// HTTP call can still be killed even if PerLinkBudget is huge.
			outerCap := cfg.PerLinkBudget*time.Duration(max1(len(items))) + 5*time.Minute
			ctx, cancel := context.WithTimeout(context.Background(), outerCap)
			defer cancel()

			n, outPath, err := runPipeline(ctx, items, useSearch, engine, outDir, outName, cfg, appendLog)
			elapsed := time.Since(start).Truncate(time.Second)
			if err != nil {
				appendLog("ERROR: " + err.Error())
				setStatus("Error: "+err.Error(), colorErr)
				fyne.Do(func() { dialog.ShowError(err, w) })
				return
			}

			msg := fmt.Sprintf("✔ Done — %d pages written to %s  (%s)", n, outPath, elapsed)
			setStatus(msg, colorOK) // GREEN, always shown, regardless of log visibility
			fyne.Do(func() {
				dialog.ShowInformation("Done", msg, w)
			})
		}()
	}

	form := container.NewVBox(
		widget.NewLabelWithStyle("Input", fyne.TextAlignLeading, fyne.TextStyle{Bold: true}),
		pasteCheck,
		inputRow,
		pasteEntry,
		widget.NewSeparator(),
		widget.NewLabelWithStyle("Mode", fyne.TextAlignLeading, fyne.TextStyle{Bold: true}),
		modeRow,
		widget.NewSeparator(),
		widget.NewAccordion(
			&widget.AccordionItem{Title: "Parameters (advanced)", Detail: paramsForm, Open: false},
		),

		widget.NewSeparator(),
		widget.NewLabelWithStyle("Output", fyne.TextAlignLeading, fyne.TextStyle{Bold: true}),
		outDirRow,
		outNameEntry,
		widget.NewSeparator(),
		runBtn,
		statusText,
		widget.NewSeparator(),
		showLogsCheck,
		widget.NewLabelWithStyle("Log", fyne.TextAlignLeading, fyne.TextStyle{Bold: true}),
	)

	formScroll := container.NewVScroll(form)
	split := container.NewVSplit(formScroll, logScroll)
	split.Offset = 0.8 // 80% to the form, 20% to the log
	root := container.NewBorder(nil, nil, nil, nil, split)

	w.SetContent(root)
	w.ShowAndRun()
}
