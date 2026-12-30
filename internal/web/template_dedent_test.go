package web

import (
	"bytes"
	"fmt"
	"html/template"
	"io/fs"
	"slices"
	"strings"
	"testing"
	"text/template/parse"

	"hashbooks/internal/model"
)

func dedentTestFuncs() template.FuncMap {
	return template.FuncMap{
		"join":                 strings.Join,
		"formatName":           func(any) string { return "Paperback" },
		"statusName":           func(any) string { return "Reading" },
		"outcomeStr":           func(any) string { return "Exact" },
		"ratingStr":            func(any) string { return "4.5" },
		"ratingPct":            func(any) int { return 90 },
		"dateStr":              func(any) string { return "2026-01-01" },
		"timeStr":              func(any) string { return "2026-01-01" },
		"yearStr":              func(any) string { return "2026" },
		"audioStr":             func(any) string { return "1h 0m" },
		"hasTone":              func(any, any) bool { return false },
		"toneBit":              func(string) model.ToneMask { return 0 },
		"toneLabel":            func(string) string { return "Atmospheric" },
		"genreLabel":           func(string) string { return "Sci-Fi" },
		"classificationSource": func(any) string { return "" },
		"abridgedLabel":        func(any) string { return "" },
		"dnfKindLabel":         func(any) string { return "" },
		"noteKindLabel":        func(any) string { return "Thought" },
		"anchorLabel":          func(any, uint32) string { return "p. 25" },
		"isAnnotation":         func(any) bool { return false },
		"hasShelf":             func(any, any) bool { return false },
		"hasOwned":             func(any, any) bool { return false },
		"toneList":             func(any) []string { return nil },
		"genreList":            func(any) []string { return nil },
		"scopeLabel":           func(any) string { return "Read" },
		"add":                  func(a, b int) int { return a + b },
		"mul":                  func(a, b int) int { return a * b },
		"pct":                  func(any, any) int { return 50 },
		"float1":               func(v float64) string { return fmt.Sprintf("%.1f", v) },
		"float2":               func(v float64) string { return fmt.Sprintf("%.2f", v) },
		"unitName":             func(any) string { return "pages" },
		"unitVal":              func(any, uint32) uint32 { return 100 },
	}
}

func collapseWS(s string) string {
	return strings.Join(strings.Fields(s), " ")
}

func collectTextNodes(t *template.Template) []string {
	var out []string
	seen := make(map[*parse.Tree]struct{})
	var walk func(n parse.Node)
	walk = func(n parse.Node) {
		if n == nil {
			return
		}
		switch x := n.(type) {
		case *parse.ListNode:
			if x == nil {
				return
			}
			for _, c := range x.Nodes {
				walk(c)
			}
		case *parse.TextNode:
			if x != nil {
				out = append(out, string(x.Text))
			}
		case *parse.IfNode:
			if x != nil {
				walk(x.List)
				walk(x.ElseList)
			}
		case *parse.RangeNode:
			if x != nil {
				walk(x.List)
				walk(x.ElseList)
			}
		case *parse.WithNode:
			if x != nil {
				walk(x.List)
				walk(x.ElseList)
			}
		}
	}
	tmpls := t.Templates()
	slices.SortFunc(tmpls, func(a, b *template.Template) int {
		return strings.Compare(a.Name(), b.Name())
	})
	for _, tmpl := range tmpls {
		if tmpl == nil || tmpl.Tree == nil || tmpl.Tree.Root == nil {
			continue
		}
		if _, ok := seen[tmpl.Tree]; ok {
			continue
		}
		seen[tmpl.Tree] = struct{}{}
		walk(tmpl.Tree.Root)
	}
	return out
}

func totalTextBytes(t *template.Template) int {
	n := 0
	for _, s := range collectTextNodes(t) {
		n += len(s)
	}
	return n
}

func TestDedentTemplateAllEmbedded(t *testing.T) {
	entries, err := fs.ReadDir(templateFS, "templates")
	if err != nil {
		t.Fatalf("read templates dir: %v", err)
	}
	funcs := dedentTestFuncs()

	var totalOrig, totalDedented int
	for _, entry := range entries {
		name := entry.Name()
		if entry.IsDir() || !strings.HasSuffix(name, ".html") {
			continue
		}

		parseOne := func() *template.Template {
			var tmpl *template.Template
			var parseErr error
			if name == "base.html" {
				tmpl, parseErr = template.New(name).Funcs(funcs).ParseFS(templateFS, "templates/base.html")
			} else {
				tmpl, parseErr = template.New("base.html").Funcs(funcs).ParseFS(templateFS, "templates/base.html", "templates/"+name)
			}
			if parseErr != nil {
				t.Fatalf("parse %s: %v", name, parseErr)
			}
			return tmpl
		}

		orig := parseOne()
		dedented := parseOne()
		dedentTemplateSet(dedented)

		origNodes := collectTextNodes(orig)
		dedNodes := collectTextNodes(dedented)
		if len(origNodes) != len(dedNodes) {
			t.Fatalf("%s: text node count mismatch: orig=%d dedented=%d", name, len(origNodes), len(dedNodes))
		}
		for i := range origNodes {
			if collapseWS(dedNodes[i]) != collapseWS(origNodes[i]) {
				t.Fatalf("%s: text node %d whitespace equivalence failed:\norig:     %q\ndedented: %q", name, i, origNodes[i], dedNodes[i])
			}
		}

		// Measure standalone template file text bytes (excluding shared base.html except for base.html itself).
		var singleOrig, singleDed *template.Template
		var pErr error
		singleOrig, pErr = template.New(name).Funcs(funcs).ParseFS(templateFS, "templates/"+name)
		if pErr != nil {
			t.Fatalf("parse standalone %s: %v", name, pErr)
		}
		singleDed, pErr = template.New(name).Funcs(funcs).ParseFS(templateFS, "templates/"+name)
		if pErr != nil {
			t.Fatalf("parse standalone %s: %v", name, pErr)
		}
		dedentTemplateSet(singleDed)

		bOrig := totalTextBytes(singleOrig)
		bDed := totalTextBytes(singleDed)
		totalOrig += bOrig
		totalDedented += bDed
		saved := bOrig - bDed
		pctSaved := 0.0
		if bOrig > 0 {
			pctSaved = float64(saved) * 100 / float64(bOrig)
		}
		t.Logf("%-20s raw text: %5d B -> %5d B (saved %4d B, %4.1f%%)", name, bOrig, bDed, saved, pctSaved)
	}

	totalSaved := totalOrig - totalDedented
	totalPct := 0.0
	if totalOrig > 0 {
		totalPct = float64(totalSaved) * 100 / float64(totalOrig)
	}
	t.Logf("%-20s raw text: %5d B -> %5d B (saved %4d B, %4.1f%%)", "TOTAL", totalOrig, totalDedented, totalSaved, totalPct)
}

func TestDedentTemplateRenderedEquivalence(t *testing.T) {
	funcs := dedentTestFuncs()
	user := &model.User{Handle: "alice", DisplayName: "Alice"}
	csrf := map[string]string{"logout": "tok-logout", "add": "tok-add"}

	cases := []struct {
		name string
		data any
	}{
		{
			name: "landing.html",
			data: struct {
				pageBase
				Providers struct {
					Google, GitHub, Apple bool
				}
				AnonCSRF string
			}{
				pageBase: pageBase{Title: "HashBooks", Nav: "", CSRF: csrf},
				AnonCSRF: "anon-tok",
			},
		},
		{
			name: "auth.html",
			data: struct {
				pageBase
				Mode          string
				Next          string
				AnonCSRF      string
				FormError     string
				Identifier    string
				NeedTOTP      bool
				TOTPChallenge string
				Handle        string
				Name          string
				Email         string
				Providers     []struct {
					ID    string
					Label string
				}
			}{
				pageBase: pageBase{Title: "Sign in", Nav: "login", CSRF: csrf},
				Mode:     "login",
				AnonCSRF: "anon-tok",
			},
		},
		{
			name: "error.html",
			data: struct {
				pageBase
				Status  int
				Heading string
				Message string
			}{
				pageBase: pageBase{Title: "404 — HashBooks", User: user, CSRF: csrf, FlashMsg: "Saved"},
				Status:   404,
				Heading:  "Not Found",
				Message:  "Page not found.",
			},
		},
		{
			name: "import.html",
			data: struct {
				pageBase
				Jobs []any
			}{
				pageBase: pageBase{Title: "Import", Nav: "import", User: user, CSRF: csrf},
			},
		},
		{
			name: "link_complete.html",
			data: struct {
				pageBase
				Provider    string
				Email       string
				DisplayName string
				Nonce       string
			}{
				pageBase:    pageBase{Title: "Link Account", User: user, CSRF: map[string]string{"logout": "tok-logout", "link:complete": "tok-link"}},
				Provider:    "GitHub",
				Email:       "alice@example.com",
				DisplayName: "Alice",
				Nonce:       "nonce-123",
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			orig, err := template.New("base.html").Funcs(funcs).ParseFS(templateFS, "templates/base.html", "templates/"+tc.name)
			if err != nil {
				t.Fatalf("parse %s: %v", tc.name, err)
			}
			ded, err := template.New("base.html").Funcs(funcs).ParseFS(templateFS, "templates/base.html", "templates/"+tc.name)
			if err != nil {
				t.Fatalf("parse %s: %v", tc.name, err)
			}
			dedentTemplateSet(ded)

			var bOrig, bDed bytes.Buffer
			if err := orig.ExecuteTemplate(&bOrig, "base", tc.data); err != nil {
				t.Fatalf("exec orig %s: %v", tc.name, err)
			}
			if err := ded.ExecuteTemplate(&bDed, "base", tc.data); err != nil {
				t.Fatalf("exec dedented %s: %v", tc.name, err)
			}
			if collapseWS(bDed.String()) != collapseWS(bOrig.String()) {
				t.Fatalf("%s: rendered whitespace-collapsed HTML mismatch:\norig:     %q\ndedented: %q", tc.name, bOrig.String(), bDed.String())
			}
			if bDed.Len() >= bOrig.Len() {
				t.Fatalf("%s: expected byte reduction, got orig=%d dedented=%d", tc.name, bOrig.Len(), bDed.Len())
			}
			t.Logf("%s rendered: %d B -> %d B (saved %d B, %.1f%%)", tc.name, bOrig.Len(), bDed.Len(), bOrig.Len()-bDed.Len(), float64(bOrig.Len()-bDed.Len())*100/float64(bOrig.Len()))
		})
	}
}

func TestDedentTemplateInlineSiblingAndFormatting(t *testing.T) {
	src := "<div>\n    <a>foo</a>\n    <a>bar</a>\n\t\t<span>{{.X}}</span>\r\n    <p>end</p>\n</div>\n"
	tmpl, err := template.New("inline").Parse(src)
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	dedentTemplateSet(tmpl)

	var buf bytes.Buffer
	if err := tmpl.Execute(&buf, struct{ X string }{"baz"}); err != nil {
		t.Fatalf("exec: %v", err)
	}
	want := "<div>\n<a>foo</a>\n<a>bar</a>\n<span>baz</span>\r\n<p>end</p>\n</div>\n"
	if buf.String() != want {
		t.Fatalf("got:\n%q\nwant:\n%q", buf.String(), want)
	}
	// Confirm inline sibling newline was preserved, not collapsed to "</a><a>".
	if strings.Contains(buf.String(), "</a><a>") {
		t.Fatalf("inline sibling newline was collapsed: %q", buf.String())
	}
}

func TestDedentTemplateIdempotent(t *testing.T) {
	src := "<div>\n    {{if .Ok}}\n      <p>yes</p>\n    {{else}}\n      <p>no</p>\n    {{end}}\n</div>\n"
	tmpl, err := template.New("idem").Parse(src)
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	dedentTemplateSet(tmpl)
	first := collectTextNodes(tmpl)
	dedentTemplateSet(tmpl)
	second := collectTextNodes(tmpl)
	if strings.Join(first, "|") != strings.Join(second, "|") {
		t.Fatalf("dedentTemplateSet is not idempotent:\nfirst:  %q\nsecond: %q", first, second)
	}
}

func TestDedentTemplatePreAndTextareaSafety(t *testing.T) {
	panicCases := []struct {
		name string
		src  string
	}{
		{"pre_multiline", "<div>\n  <pre>\n  code\n  </pre>\n</div>"},
		{"pre_upper", "<div>\n  <PRE>\n  code\n  </PRE>\n</div>"},
		{"pre_attrs", `<pre class="mono">` + "\n  line\n</pre>"},
		{"pre_across_action", `<pre>{{.Code}}` + "\n  more</pre>"},
		{"pre_inside_if", `{{if .Show}}<pre>` + "\n  x\n</pre>{{end}}"},
		{"textarea_multiline", "<div>\n  <textarea>\n  text\n  </textarea>\n</div>"},
		{"textarea_mixed_case", "<div>\n  <TextArea rows=\"4\">\n  text\n  </TextArea>\n</div>"},
		{"textarea_across_action", `<textarea name="n">{{.Val}}` + "\n  tail</textarea>"},
		{"textarea_cr", "<textarea>a\rb</textarea>"},
		{"pre_unclosed_newline", "<pre>\n"},
		{"range_unclosed_pre_wrap", "{{range .Items}}\n  <pre>{{.}}{{end}}"},
		{"if_split_open_close", "{{if .A}}<pre>{{end}}\n  inside{{if .A}}</pre>{{end}}"},
	}

	for _, tc := range panicCases {
		t.Run("panic_"+tc.name, func(t *testing.T) {
			tmpl, err := template.New(tc.name).Parse(tc.src)
			if err != nil {
				t.Fatalf("parse %s: %v", tc.name, err)
			}
			defer func() {
				if r := recover(); r == nil {
					t.Fatalf("expected panic for %s (%q), got none", tc.name, tc.src)
				}
			}()
			dedentTemplateSet(tmpl)
		})
	}

	safeCases := []struct {
		name string
		src  string
		want string
	}{
		{
			name: "inline_textarea_empty",
			src:  "  <div>\n    <textarea id=\"a\" name=\"a\" placeholder=\"x > y\"></textarea>\n  </div>\n",
			want: "  <div>\n<textarea id=\"a\" name=\"a\" placeholder=\"x > y\"></textarea>\n</div>\n",
		},
		{
			name: "inline_textarea_action",
			src:  "<div>\n  <textarea id=\"r\" name=\"r\">{{.Val}}</textarea>\n</div>\n",
			want: "<div>\n<textarea id=\"r\" name=\"r\">{{.Val}}</textarea>\n</div>\n",
		},
		{
			name: "inline_pre_no_newline",
			src:  "<div>\n  <pre>single line</pre>\n</div>\n",
			want: "<div>\n<pre>single line</pre>\n</div>\n",
		},
		{
			name: "prefix_tag_not_pre",
			src:  "<div>\n  <prefix>\n    <span>ok</span>\n  </prefix>\n</div>\n",
			want: "<div>\n<prefix>\n<span>ok</span>\n</prefix>\n</div>\n",
		},
		{
			name: "html_comment_mentioning_pre",
			src:  "<div>\n  <!-- <pre>\n  example\n  </pre> -->\n  <p>ok</p>\n</div>\n",
			want: "<div>\n<!-- <pre>\nexample\n</pre> -->\n<p>ok</p>\n</div>\n",
		},
	}

	for _, tc := range safeCases {
		t.Run("safe_"+tc.name, func(t *testing.T) {
			tmpl, err := template.New(tc.name).Parse(tc.src)
			if err != nil {
				t.Fatalf("parse %s: %v", tc.name, err)
			}
			dedentTemplateSet(tmpl)
			got := strings.Join(collectTextNodes(tmpl), "{{.Val}}")
			if tc.name == "inline_textarea_action" {
				if got != tc.want {
					t.Fatalf("got %q, want %q", got, tc.want)
				}
				return
			}
			if got != tc.want {
				t.Fatalf("got %q, want %q", got, tc.want)
			}
		})
	}
}
