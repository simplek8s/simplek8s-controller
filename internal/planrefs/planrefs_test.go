// planrefs_test.go guards the reference conventions documented in
// doc.go.
package planrefs

import (
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"testing"
)

// root is the repo root (this file lives in internal/planrefs/).
func root(t *testing.T) string {
	t.Helper()
	_, this, _, ok := runtime.Caller(0)
	if !ok {
		t.Fatal("cannot locate the repo root")
	}
	return filepath.Dir(filepath.Dir(filepath.Dir(this)))
}

// skip reports whether a path is never scanned (the guard's own source
// contains the match patterns as literals, and PLAN.md/AGENTS.md carry
// intentional meta-references to the historical plans).
func skip(rel string) bool {
	switch filepath.ToSlash(rel) {
	case "PLAN.md", "AGENTS.md", "internal/planrefs/planrefs_test.go":
		return true
	}
	return false
}

// scanned reports whether a file's comments carry references worth
// checking: Go sources, build/deploy files, scripts and docs.
func scanned(rel string) bool {
	base := filepath.Base(rel)
	switch base {
	case "Makefile", "Dockerfile":
		return true
	}
	switch strings.ToLower(filepath.Ext(rel)) {
	case ".go", ".sh", ".yaml", ".yml", ".service", ".md":
		return true
	}
	return false
}

// oldRef matches the pre-merge reference formats that must not come
// back: `PLAN 3.9`, `PLAN §7.8`, `PLAN-M2 3.6`, `PLAN-M6 D9`,
// `PLAN-M2.md 3.2`, `(PLAN-M2):`.
var oldRef = regexp.MustCompile("\bPLAN\\s+[0-9§]|\\bPLAN-M[0-9]+(\\.md)?(\\s+[0-9§D`]|\\s*:)")

// sectionRef matches an explicit current-section reference.
var sectionRef = regexp.MustCompile(`PLAN\.md\s*§([0-9]+)(?:\.([0-9]+))?\b`)

// bareSection matches a bare `§N[.M]` in code/build files (there §
// always means a PLAN.md section; docs/*.md may use § for their own
// headings, so bare refs are only checked outside .md files).
var bareSection = regexp.MustCompile(`§([0-9]+)(?:\.([0-9]+))?\b`)

// decisionRef matches `§4.N D<n>` (slash lists allowed).
var decisionRef = regexp.MustCompile(`§4\.([0-9]+)\s+D([0-9]+(?:/D?[0-9]+)*)\b`)

// todoRef matches an explicit TODO.md item reference.
var todoRef = regexp.MustCompile(`\bTODO\s+([0-9]+)\b`)

func TestPlanRefsResolve(t *testing.T) {
	root := root(t)
	plan, err := os.ReadFile(filepath.Join(root, "PLAN.md"))
	if err != nil {
		t.Fatalf("read PLAN.md: %v", err)
	}
	todo, err := os.ReadFile(filepath.Join(root, "TODO.md"))
	if err != nil {
		t.Fatalf("read TODO.md: %v", err)
	}
	planText := string(plan)
	todoText := string(todo)

	var files []string
	err = filepath.Walk(root, func(path string, info os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		if info.IsDir() {
			switch info.Name() {
			case ".git", "bin", "build", "assets", "keys", "vendor", "node_modules":
				return filepath.SkipDir
			}
			return nil
		}
		rel, err := filepath.Rel(root, path)
		if err != nil {
			return err
		}
		if skip(rel) || !scanned(rel) {
			return nil
		}
		files = append(files, path)
		return nil
	})
	if err != nil {
		t.Fatalf("walk: %v", err)
	}

	for _, path := range files {
		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatalf("read %s: %v", path, err)
		}
		rel, _ := filepath.Rel(root, path)
		checkFile(t, rel, string(data), planText, todoText)
	}
}

func checkFile(t *testing.T, rel, text, planText, todoText string) {
	t.Helper()
	isMD := strings.HasSuffix(rel, ".md")
	for i, line := range strings.Split(text, "\n") {
		loc := rel + ":" + strconv.Itoa(i+1)
		if m := oldRef.FindString(line); m != "" {
			t.Errorf("%s: pre-merge reference format %q — use `PLAN.md §N.M` for current sections or an era tag (`M2 §3.6`, `M6 D13`) for historical plans", loc, m)
		}
		for _, m := range sectionRef.FindAllStringSubmatch(line, -1) {
			if !hasSection(planText, m[1], m[2]) {
				t.Errorf("%s: PLAN.md §%s%s does not exist — renumbered or removed?", loc, m[1], dot(m[2]))
			}
		}
		if !isMD {
			for _, m := range bareSection.FindAllStringSubmatch(line, -1) {
				if !hasSection(planText, m[1], m[2]) {
					t.Errorf("%s: bare §%s%s does not resolve to a PLAN.md section", loc, m[1], dot(m[2]))
				}
			}
		}
		for _, m := range decisionRef.FindAllStringSubmatch(line, -1) {
			max := maxDecision(planText, m[1])
			for _, d := range strings.Split(m[2], "/") {
				n, err := strconv.Atoi(strings.TrimPrefix(d, "D"))
				if err != nil {
					t.Errorf("%s: bad decision ref %q", loc, m[0])
					continue
				}
				if max == 0 {
					t.Errorf("%s: PLAN.md §4.%s does not exist", loc, m[1])
				} else if n > max {
					t.Errorf("%s: decision %s does not exist in PLAN.md §4.%s (max %d)", loc, d, m[1], max)
				}
			}
		}
		for _, m := range todoRef.FindAllStringSubmatch(line, -1) {
			if !hasTodoItem(todoText, m[1]) {
				t.Errorf("%s: TODO.md has no open item %s (closed items leave the file)", loc, m[1])
			}
		}
	}
}

// hasSection reports whether PLAN.md has a heading for §N or §N.M.
func hasSection(planText, major, minor string) bool {
	if minor != "" {
		return regexp.MustCompile(`(?m)^### ` + regexp.QuoteMeta(major) + `\.` + regexp.QuoteMeta(minor) + `(\s|$)`).MatchString(planText)
	}
	return regexp.MustCompile(`(?m)^## ` + regexp.QuoteMeta(major) + `(\.|\s|$)`).MatchString(planText)
}

// hasTodoItem reports whether TODO.md has an open item `## N.`.
func hasTodoItem(todoText, n string) bool {
	return regexp.MustCompile(`(?m)^## ` + regexp.QuoteMeta(n) + `\.(\s|$)`).MatchString(todoText)
}

// maxDecision returns the highest decision number logged in PLAN.md
// §4.N (numbered list or table rows), or 0 when the section is missing.
func maxDecision(planText, era string) int {
	head := "\n### 4." + era + " "
	start := strings.Index(planText, head)
	if start < 0 {
		return 0
	}
	rest := planText[start+len(head):]
	end := len(rest)
	for _, marker := range []string{"\n### ", "\n## "} {
		if j := strings.Index(rest, marker); j >= 0 && j < end {
			end = j
		}
	}
	block := rest[:end]
	max := 0
	num := regexp.MustCompile(`(?m)^(?:\|\s*|)([0-9]+)(?:\s*\||\.)`)
	for _, m := range num.FindAllStringSubmatch(block, -1) {
		if n, err := strconv.Atoi(m[1]); err == nil && n > max {
			max = n
		}
	}
	return max
}

func dot(minor string) string {
	if minor == "" {
		return ""
	}
	return "." + minor
}
