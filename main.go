// quarry — search the web, or read a page.
// build: CGO_ENABLED=0 go build -trimpath -ldflags="-s -w"
package main

import (
	"bufio"
	"bytes"
	"cmp"
	"crypto/tls"
	_ "embed"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"hash/fnv"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/JohannesKaufmann/dom"
	"github.com/JohannesKaufmann/html-to-markdown/v2/converter"
	"github.com/JohannesKaufmann/html-to-markdown/v2/plugin/base"
	"github.com/JohannesKaufmann/html-to-markdown/v2/plugin/commonmark"
	"github.com/JohannesKaufmann/html-to-markdown/v2/plugin/table"
	"golang.org/x/net/html"
)

//go:embed skills/quarry/SKILL.md
var skill string

// the help a person reads is the skill a model reads: its description, then its body
var usage = func() string {
	_, fm, _ := strings.Cut(skill, "---\n")
	fm, body, _ := strings.Cut(fm, "---\n")
	_, desc, _ := strings.Cut(fm, "description: ")
	desc, _, _ = strings.Cut(desc, "\n")
	return desc + "\n" + body
}()

const (
	maxChars = 1_000_000
	maxBody  = 32 << 20
	par      = 8 // pages fetched at once
)

var (
	outDir           string
	include, exclude []string
	since, until     string
	num              int
	apiKey           string
	phrasings        [][]string // each -s or -p begins one; the words after it are its text
	kind             string     // exa's category for the search; "" is the whole web
)

// opener is a flag that begins a phrasing each time it is given; -s=news
// names the kind, and -p is -s=publication
type opener string

func (o opener) IsBoolFlag() bool { return true }
func (o opener) String() string   { return string(o) }
func (o opener) Set(v string) error {
	if v != "true" {
		o = opener(v)
	}
	if o != "" && kind != "" && string(o) != kind {
		return fmt.Errorf("one kind per search, not %s and %s", kind, o)
	}
	kind = cmp.Or(string(o), kind)
	phrasings = append(phrasings, nil)
	return nil
}

func main() {
	fs := flag.NewFlagSet("quarry", flag.ExitOnError)
	fs.Usage = func() { fmt.Fprint(os.Stderr, usage); os.Exit(2) }
	fs.Func("d", "", func(d string) error {
		if h, ok := strings.CutPrefix(d, "-"); ok {
			exclude = append(exclude, h)
		} else {
			include = append(include, d)
		}
		return nil
	})
	fs.IntVar(&num, "n", 8, "")
	fs.Func("t", "", func(t string) (err error) {
		a, b, _ := strings.Cut(t, "..")
		if since, err = instant(a, false); err == nil {
			until, err = instant(b, true)
		}
		return err
	})
	fs.Var(opener(""), "s", "")
	fs.Var(opener("publication"), "p", "")
	get := fs.Bool("f", false, "")

	// flag stops at the first operand, so a flag after a url would be fetched as
	// a page; resume after each operand so flags and operands mix in any order.
	// An operand belongs to the phrasing begun last; those before any, to the
	// first.
	var loose []string
	for rest := os.Args[1:]; ; rest = fs.Args()[1:] {
		fs.Parse(rest)
		if fs.NArg() == 0 {
			break
		}
		if n := len(phrasings); n > 0 {
			phrasings[n-1] = append(phrasings[n-1], fs.Arg(0))
		} else {
			loose = append(loose, fs.Arg(0))
		}
	}
	// the operation is named, never guessed from the operands: fetch, or search
	if *get == (len(phrasings) > 0) {
		fs.Usage()
	}
	if !*get {
		phrasings[0] = append(loose, phrasings[0]...)
	}
	apiKey = key("EXA_API_KEY", "exa-api-key")
	// the user's own cache, ~/.cache or ~/Library/Caches, not the /tmp every
	// user on the machine can read
	cache, err := os.UserCacheDir()
	if err != nil {
		die(2, "%v", err)
	}
	outDir = cache + "/quarry"
	os.MkdirAll(outDir, 0o700)
	// a page not fetched again within a week goes; nothing else clears a cache
	if es, err := os.ReadDir(outDir); err == nil {
		for _, e := range es {
			if fi, err := e.Info(); err == nil && time.Since(fi.ModTime()) > 7*24*time.Hour {
				os.Remove(outDir + "/" + e.Name())
			}
		}
	}

	if !*get {
		search()
		return
	}
	// the words among the urls are a question about them
	urls := slices.DeleteFunc(slices.Clone(loose), func(a string) bool { return !isURL(a) })
	if len(urls) == 0 {
		die(2, "-f needs at least one http(s) url")
	}
	if !read(urls, strings.Join(slices.DeleteFunc(loose, isURL), " ")) {
		os.Exit(1)
	}
}

func die(code int, f string, a ...any) {
	fmt.Fprintf(os.Stderr, "quarry: "+f+"\n", a...)
	os.Exit(code)
}

// key reads an api key from $env, else from ~/.config/quarry/file, on every
// platform, as gh and most command-line tools do
func key(env, file string) string {
	if k := os.Getenv(env); k != "" {
		return k
	}
	dir := os.Getenv("XDG_CONFIG_HOME")
	if dir == "" {
		home, _ := os.UserHomeDir()
		dir = home + "/.config"
	}
	b, _ := os.ReadFile(dir + "/quarry/" + file)
	return strings.TrimSpace(string(b))
}

func isURL(s string) bool { return strings.HasPrefix(s, "http://") || strings.HasPrefix(s, "https://") }

var (
	age   = regexp.MustCompile(`^(\d+)([ymwd])$`)
	units = map[string][3]int{"y": {1, 0, 0}, "m": {0, 1, 0}, "w": {0, 0, 7}, "d": {0, 0, 1}}
	dates = []struct{ layout, unit string }{{"2006", "y"}, {"2006-01", "m"}, {"2006-01-02", "d"}}
)

// instant reads one side of -t: a date, which as an end takes in its whole
// year, month or day, or an age counted back from now; "" leaves it open
func instant(s string, end bool) (string, error) {
	if s == "" {
		return "", nil
	}
	if m := age.FindStringSubmatch(s); m != nil {
		n, _ := strconv.Atoi(m[1])
		u := units[m[2]]
		return time.Now().UTC().AddDate(-n*u[0], -n*u[1], -n*u[2]).Format(time.RFC3339), nil
	}
	for _, d := range dates {
		if t, err := time.Parse(d.layout, s); err == nil {
			if u := units[d.unit]; end {
				t = t.AddDate(u[0], u[1], u[2])
			}
			return t.Format(time.RFC3339), nil
		}
	}
	return "", fmt.Errorf("%q is neither a date (2026, 2026-03, 2026-03-14) nor an age (30d, 8w, 6m, 2y)", s)
}

// ─── exa ───────────────────────────────────────────────────────────────────

type exaResult struct {
	ID, URL, Title, PublishedDate, Author, Text string
	Highlights                                  []string
	Entities                                    []exaEntity
}

type exaEntity struct {
	Type       string
	Properties struct {
		Year          int
		CitationCount *int
		Venue         string
		Authors       []struct{ Name string }
	}
}

type exaNotice struct {
	Code, Message string
}

type exaResponse struct {
	Results  []exaResult
	Statuses []exaStatus
	Notices  []exaNotice
	Error    string
}

type exaStatus struct {
	ID, Status, Source string
	Error              struct{ Tag string }
}

var exaClient = &http.Client{Timeout: 120 * time.Second}

func post(endpoint string, req map[string]any) (*exaResponse, error) {
	if apiKey == "" {
		die(2, "no exa api key ($EXA_API_KEY or ~/.config/quarry/exa-api-key)")
	}
	body, _ := json.Marshal(req)
	// an unreachable, busy or failing exa is asked twice more, after what it
	// asks to wait or one second, then two
	for try := 0; ; try++ {
		r, _ := http.NewRequest("POST", "https://api.exa.ai/"+endpoint, bytes.NewReader(body))
		r.Header.Set("x-api-key", apiKey)
		r.Header.Set("Content-Type", "application/json")
		r.Header.Set("Exa-Beta", "dynamic-highlights-2026-08-28")
		resp, err := exaClient.Do(r)
		var out exaResponse
		c, wait := 0, 1<<try
		if err == nil {
			err = json.NewDecoder(resp.Body).Decode(&out)
			resp.Body.Close()
			c = resp.StatusCode
			if s, e := strconv.Atoi(resp.Header.Get("Retry-After")); e == nil && s <= 10 {
				wait = s
			}
		}
		switch {
		case c == 200:
			return &out, err
		case (c == 0 || c == 429 || c >= 500) && try < 2:
			time.Sleep(time.Duration(wait) * time.Second)
		case c == 0:
			return nil, err
		default:
			// exa explains a refusal in the body
			return nil, fmt.Errorf("exa %d: %s", c, out.Error)
		}
	}
}

// ─── search: the results, each with its highlights ─────────────────────────

var spaces = regexp.MustCompile(`\s+`)

func search() {
	// lift inline site: tokens into exa's domain filter
	inc := slices.Clone(include)
	var texts []string
	for _, words := range phrasings {
		var kept []string
		for _, tok := range strings.Fields(strings.Join(words, " ")) {
			if h, ok := strings.CutPrefix(tok, "site:"); ok && h != "" {
				inc = append(inc, scheme.ReplaceAllString(h, ""))
			} else {
				kept = append(kept, tok)
			}
		}
		if len(kept) == 0 {
			die(2, "empty query")
		}
		texts = append(texts, strings.Join(kept, " "))
	}

	req := map[string]any{
		"query":      texts[0],
		"numResults": num,
		"contents":   map[string]any{"highlights": map[string]any{"dynamic": true}},
	}
	// Several phrasings go as one deep search, which searches them together
	// and again on what it finds. On 50 multi-hop questions (frames) it put
	// the answer in the top 8 for 86%, against 68% for merging separate
	// searches and 66% for one; for a single phrasing deep did no better
	// than plain, at twice the price and several times the wait.
	if len(texts) > 1 {
		req["type"] = "deep"
		req["additionalQueries"] = texts[1:]
	}
	for k, v := range map[string]string{"category": kind, "startPublishedDate": since, "endPublishedDate": until} {
		if v != "" {
			req[k] = v
		}
	}
	if len(inc) > 0 {
		req["includeDomains"] = inc
	}
	if len(exclude) > 0 {
		req["excludeDomains"] = exclude
	}
	res, err := post("search", req)
	if err != nil {
		die(2, "%v", err)
	}
	for _, n := range res.Notices {
		if n.Message != "" {
			fmt.Fprintf(os.Stderr, "! %s\n", n.Message)
		}
	}
	if len(res.Results) == 0 && len(inc) > 0 {
		die(1, "no results from %s; exa may not index it", strings.Join(inc, ", "))
	} else if len(res.Results) == 0 {
		die(1, "no results")
	}
	w := bufio.NewWriter(os.Stdout)
	defer w.Flush()
	for i, r := range res.Results {
		title := strings.TrimSpace(spaces.ReplaceAllString(r.Title, " "))
		if title == "" {
			title = "untitled"
		}
		if meta := resultMeta(r); len(meta) > 0 {
			title += "  (" + strings.Join(meta, " · ") + ")"
		}
		fmt.Fprintf(w, "[%d] %s\n%s\n", i+1, title, r.URL)
		for _, h := range r.Highlights {
			fmt.Fprintf(w, "  %s\n", spaces.ReplaceAllString(h, " "))
		}
		fmt.Fprintln(w)
	}
}

// resultMeta is a result's date and, for a paper, its authors, venue and
// citations; exa's author field on other pages is a site name or a stray line
func resultMeta(r exaResult) []string {
	var parts []string
	if len(r.PublishedDate) >= 10 {
		parts = append(parts, r.PublishedDate[:10])
	}
	i := slices.IndexFunc(r.Entities, func(e exaEntity) bool { return e.Type == "publication" })
	if i < 0 {
		return parts
	}
	p := r.Entities[i].Properties
	if len(parts) == 0 && p.Year > 0 {
		parts = append(parts, strconv.Itoa(p.Year))
	}
	var names []string
	for _, a := range p.Authors {
		names = append(names, a.Name)
	}
	if len(names) == 0 {
		names = strings.Split(r.Author, ",")
	}
	names = slices.DeleteFunc(names, func(n string) bool { return strings.TrimSpace(n) == "" })
	if len(names) > 0 {
		authors := clip(strings.Join(names[:min(3, len(names))], ", "), 60)
		if len(names) > 3 {
			authors += " et al."
		}
		parts = append(parts, strings.TrimSpace(spaces.ReplaceAllString(authors, " ")))
	}
	if p.Venue != "" {
		parts = append(parts, clip(p.Venue, 40))
	}
	if p.CitationCount != nil {
		parts = append(parts, fmt.Sprintf("%d cit.", *p.CitationCount))
	}
	return parts
}

func clip(s string, n int) string {
	if r := []rune(s); len(r) > n {
		return string(r[:n])
	}
	return s
}

// ─── read ──────────────────────────────────────────────────────────────────

type page struct {
	url   string
	ok    bool
	notes []string
	md    []byte
	bin   []byte
}

func (p *page) say(f string, a ...any) { p.notes = append(p.notes, fmt.Sprintf(f, a...)) }

func words(md []byte) int { return len(word.FindAllIndex(linkURL.ReplaceAll(md, []byte("]")), -1)) }

var (
	linkURL = regexp.MustCompile(`\]\([^)]*\)`)
	word    = regexp.MustCompile(`[\p{L}\p{N}]+`)
)

func read(urls []string, question string) (all bool) {
	// Every page is also asked of exa, and exa's copy kept when it has over
	// twice the words: where both got the page they agree within a few
	// percent, and where one did not, the other has many times the text.
	// Nothing reaches disk before that, so a page that 403s today keeps
	// yesterday's good copy.
	pages := make([]*page, len(urls))
	sem := make(chan struct{}, par)
	var wg sync.WaitGroup
	for i, u := range urls {
		wg.Go(func() { sem <- struct{}{}; pages[i] = fetch(u); <-sem })
	}
	exa := &exaResponse{}
	// exa's cache, crawling only on a miss: forcing a crawl timed out on
	// ~1 in 4 wikipedia reads
	if apiKey != "" {
		wg.Go(func() {
			r, err := post("contents", map[string]any{"urls": urls, "text": map[string]any{"maxCharacters": maxChars}})
			if err != nil {
				fmt.Fprintf(os.Stderr, "quarry: %v\n", err)
				return
			}
			exa = r
		})
	}
	wg.Wait()

	jevKey := key("TYPESAFE_API_KEY", "typesafe-api-key")
	w := bufio.NewWriter(os.Stdout)
	defer w.Flush()
	all = true
	for _, p := range pages {
		out := outDir + "/" + slug(p.url) + ".md"
		var hit exaResult
		for _, r := range exa.Results {
			if r.ID == p.url || r.URL == p.url {
				hit = r
			}
		}
		var st exaStatus
		for _, s := range exa.Statuses {
			if s.ID == p.url {
				st = s
			}
		}

		mine := 0
		if p.ok {
			mine = words(p.md)
			if mine == 0 && p.bin == nil {
				p.say("the page as served has no text")
			}
		}
		if theirs := words([]byte(hit.Text)); theirs > 2*mine {
			if mine > 0 {
				p.say("the page as served had %d words, exa's copy %d; kept exa's", mine, theirs)
			}
			p.md, p.bin, p.ok = []byte(hit.Text), nil, true
			p.say("text came from exa (%s)", cmp.Or(st.Source, "unknown source"))
		} else if mine == 0 && p.bin == nil {
			p.ok = false
			p.say("exa could not get it either (%s)", strings.ToLower(cmp.Or(st.Error.Tag, "no text")))
		}

		saved := false
		if p.ok {
			if p.bin != nil {
				bin := strings.TrimSuffix(out, ".md") + ".bin"
				os.WriteFile(bin, p.bin, 0o644)
				p.md = fmt.Appendf(p.md, "saved to %s\n", bin)
			}
			p.md = wrap(p.md)
			saved = os.WriteFile(out, p.md, 0o644) == nil
		} else if fi, err := os.Stat(out); err == nil {
			p.say("kept the copy saved %s", fi.ModTime().Format("2006-01-02 15:04"))
			p.md, _ = os.ReadFile(out)
			saved = true
		}
		all = all && saved
		// stdout holds only what was saved, so a line there is a file to read;
		// what went wrong goes to stderr
		if saved {
			fmt.Fprintf(w, "%s  (%d B, %d lines)\n", out, len(p.md), bytes.Count(p.md, []byte("\n")))
			if question != "" && jevKey != "" {
				where, err := locate(jevKey, p.md, question)
				if where != "" {
					fmt.Fprintln(w, where)
				}
				if err != nil {
					p.say("%v", err)
				}
			}
		}
		if len(p.notes) > 0 {
			fmt.Fprintf(os.Stderr, "! %s: %s\n", p.url, strings.Join(p.notes, "; "))
		}
	}
	return all
}

// file tools cut a line at 2000 characters
const lineCap = 2000

func wrap(md []byte) []byte {
	out := make([]byte, 0, len(md)+len(md)/lineCap+1)
	for line := range bytes.Lines(md) {
		line = bytes.TrimSuffix(line, []byte("\n"))
		for len(line) > lineCap {
			cut := bytes.LastIndex(line[:lineCap], []byte(". ")) + 1
			if cut < lineCap/2 {
				cut = bytes.LastIndexByte(line[:lineCap], ' ')
			}
			if cut <= 0 {
				break
			}
			out = append(append(out, line[:cut]...), '\n')
			line = line[cut+1:]
		}
		out = append(append(out, line...), '\n')
	}
	return out
}

// A current desktop Chrome with the headers Chrome sends alongside its
// user agent. On 22 bot-walled sites (sept 2026) this passed 12 against 9 for
// the user agent alone and 3 to 5 for named crawlers, ChatGPT-User and
// Googlebot among them; TLS impersonation passed no more. Asking for markdown
// first costs nothing and gets it from sites that serve it. Keep the version
// current: a stale Chrome is itself a bot signal.
var browser = map[string]string{
	"User-Agent":                "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/153.0.0.0 Safari/537.36",
	"Accept":                    "text/markdown, text/html,application/xhtml+xml,application/xml;q=0.9,image/avif,image/webp,image/apng,*/*;q=0.8",
	"Accept-Language":           "en-US,en;q=0.9",
	"Sec-Ch-Ua":                 `"Chromium";v="153", "Not-A.Brand";v="24", "Google Chrome";v="153"`,
	"Sec-Ch-Ua-Mobile":          "?0",
	"Sec-Ch-Ua-Platform":        `"Windows"`,
	"Sec-Fetch-Dest":            "document",
	"Sec-Fetch-Mode":            "navigate",
	"Sec-Fetch-Site":            "none",
	"Sec-Fetch-User":            "?1",
	"Upgrade-Insecure-Requests": "1",
}

var (
	unslug    = regexp.MustCompile(`[^A-Za-z0-9._-]+`)
	scheme    = regexp.MustCompile(`^https?://`)
	webClient = &http.Client{Timeout: 45 * time.Second}
)

// slug names a url's file; one cut short carries a hash of the whole url, so
// two long urls sharing a prefix don't overwrite each other
func slug(u string) string {
	s := unslug.ReplaceAllString(scheme.ReplaceAllString(u, ""), "-")
	if len(s) <= 72 {
		return s
	}
	h := fnv.New32a()
	h.Write([]byte(u))
	return fmt.Sprintf("%s-%08x", s[:63], h.Sum32())
}

func fetch(u string) *page {
	p := &page{url: u}
	req, _ := http.NewRequest("GET", u, nil)
	for k, v := range browser {
		req.Header.Set(k, v)
	}
	resp, err := webClient.Do(req)
	var body []byte
	if err == nil {
		defer resp.Body.Close()
		body, err = io.ReadAll(io.LimitReader(resp.Body, maxBody+1))
		if err == nil && len(body) > maxBody {
			err = errors.New("larger than 32 MiB")
		}
	}
	if err != nil {
		var dnsErr *net.DNSError
		var certErr *tls.CertificateVerificationError
		var netErr net.Error
		switch {
		case errors.As(err, &dnsErr):
			p.say("dns did not resolve — check the hostname")
		case errors.Is(err, syscall.ECONNREFUSED):
			p.say("connection refused — nothing is listening there")
		case errors.As(err, &netErr) && netErr.Timeout():
			p.say("timed out after 45s — the server hung")
		case errors.As(err, &certErr):
			p.say("tls handshake failed — cert or protocol mismatch")
		default:
			p.say("could not be reached (%v)", err)
		}
		return p
	}
	if c := resp.StatusCode; c/100 != 2 {
		p.say("HTTP %d", c)
		return p
	}
	if final := resp.Request.URL.String(); final != req.URL.String() {
		p.say("redirected to %s", final)
	}

	p.ok = true
	ctype := resp.Header.Get("Content-Type")
	if ctype == "" || strings.Contains(ctype, "octet-stream") {
		ctype = http.DetectContentType(body)
	}
	switch {
	case strings.Contains(ctype, "html"):
		p.md = fromHTML(body, resp.Request.URL.String())
	case strings.Contains(ctype, "json"):
		var b bytes.Buffer
		if json.Indent(&b, body, "", "  ") == nil {
			p.md = append(b.Bytes(), '\n')
		} else {
			p.md = body
		}
	case strings.Contains(ctype, "pdf"):
		p.md = fromPDF(body)
	case strings.HasPrefix(ctype, "text/"), strings.Contains(ctype, "markdown"), strings.Contains(ctype, "xml"),
		strings.Contains(ctype, "x-sh"), strings.Contains(ctype, "javascript"):
		p.md = body
	default:
		p.bin = body
		p.md = fmt.Appendf(nil, "# binary content\n%s, %d bytes\n", ctype, len(body))
	}
	return p
}

// The reader greps, so text stays as written: no escapes, and < > ride
// through the converter as noncharacters, which no page can contain.
var (
	hideAngles = strings.NewReplacer("<", "\uFDD0", ">", "\uFDD1")
	showAngles = strings.NewReplacer("\uFDD0", "<", "\uFDD1", ">")
)

var conv = func() *converter.Converter {
	c := converter.NewConverter(converter.WithEscapeMode(converter.EscapeModeDisabled), converter.WithPlugins(
		base.NewBasePlugin(), commonmark.NewCommonmarkPlugin(), table.NewTablePlugin()))
	c.Register.TextTransformer(func(_ converter.Context, s string) string { return hideAngles.Replace(s) }, converter.PriorityEarly)
	// image urls are unreadable noise; alt text is the only part worth keeping
	c.Register.RendererFor("img", converter.TagTypeInline, func(_ converter.Context, w converter.Writer, n *html.Node) converter.RenderStatus {
		if alt := strings.TrimSpace(dom.GetAttributeOr(n, "alt", "")); alt != "" {
			w.WriteString("![" + alt + "]")
		}
		return converter.RenderSuccess
	}, converter.PriorityEarly)
	// a link around nothing readable — a heading permalink's icon, an image
	// without alt text — would otherwise come out as a bare [](…)
	c.Register.RendererFor("a", converter.TagTypeInline, func(_ converter.Context, _ converter.Writer, n *html.Node) converter.RenderStatus {
		if strings.TrimSpace(dom.CollectText(n)) != "" || slices.ContainsFunc(dom.AllNodes(n), func(m *html.Node) bool {
			return m.Data == "img" && strings.TrimSpace(dom.GetAttributeOr(m, "alt", "")) != ""
		}) {
			return converter.RenderTryNext
		}
		return converter.RenderSuccess
	}, converter.PriorityEarly)
	return c
}()

func fromHTML(body []byte, final string) []byte {
	doc, err := html.Parse(bytes.NewReader(body))
	if err != nil {
		return nil
	}
	all := dom.AllNodes(doc)
	// a forum's posts and a listing's teasers are articles too, so an article
	// is the content only when it is the page's one article
	articles := 0
	for _, n := range all {
		if n.Type == html.ElementNode && n.Data == "article" {
			articles++
		}
	}
	root := doc
narrow:
	for _, match := range []func(*html.Node) bool{
		func(n *html.Node) bool { return n.Data == "main" },
		func(n *html.Node) bool { return dom.GetAttributeOr(n, "role", "") == "main" },
		func(n *html.Node) bool { return n.Data == "article" && articles == 1 },
	} {
		for _, n := range all {
			if n.Type == html.ElementNode && match(n) && len(strings.TrimSpace(dom.CollectText(n))) > 500 {
				root = n
				break narrow
			}
		}
	}
	md, _ := conv.ConvertNode(root, converter.WithDomain(final))
	return append([]byte(showAngles.Replace(string(md))), '\n')
}

func fromPDF(body []byte) []byte {
	f, err := os.CreateTemp("", "quarry-*.pdf")
	if err != nil {
		return nil
	}
	defer os.Remove(f.Name())
	f.Write(body)
	f.Close()
	text, _ := exec.Command("pdftotext", "-layout", f.Name(), "-").Output()
	return text
}
