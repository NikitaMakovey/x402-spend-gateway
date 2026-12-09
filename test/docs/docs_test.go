// Package docs checks that the documentation's claims point at things that
// exist: every test the threat model cites is defined in the package the
// row names (with its subtest inside that test, if one is named), every row
// cites a test or an ADR, every uncovered part ("—") is a known, listed gap,
// and every ADR it cites is in docs/adr.
package docs

import (
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"
)

const root = "../.."

var (
	backticked = regexp.MustCompile("`([^`]+)`")
	testRef    = regexp.MustCompile(`^(Test[A-Za-z0-9_]+)(?:/(.+))?$`)
	adrRef     = regexp.MustCompile(`ADR-(\d{4})`)
	// gapMarker is an uncovered part of a row: "<what>: —".
	gapMarker = regexp.MustCompile(`([A-Za-z][A-Za-z0-9 _-]*):\s*—`)
)

// knownGaps are the parts of threat-model rows that no test covers yet,
// named in the row as "<gap>: —". A new one must be added here on purpose.
var knownGaps = map[string]bool{
	"rate limit": true, // per-agent request rate limit (I2 row on stored responses)
}

// testFuncs maps a package directory (slash-separated, relative to the
// repository root) to its test functions and, for each, the names of the
// subtests its body runs (t.Run("name", ...) with a literal name).
type testFuncs map[string]map[string]map[string]bool

func loadTests(t *testing.T) testFuncs {
	t.Helper()
	out := testFuncs{}
	fset := token.NewFileSet()
	repo := os.DirFS(root)
	err := fs.WalkDir(repo, ".", func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() && (d.Name() == ".git" || d.Name() == "node_modules" || d.Name() == "testdata") {
			return filepath.SkipDir
		}
		if d.IsDir() || !strings.HasSuffix(path, "_test.go") {
			return nil
		}
		// Build tags (e2ebatch) do not matter here: every file is parsed.
		f, err := parser.ParseFile(fset, filepath.Join(root, path), nil, parser.SkipObjectResolution)
		if err != nil {
			return err
		}
		dir := filepath.ToSlash(filepath.Dir(path))
		if out[dir] == nil {
			out[dir] = map[string]map[string]bool{}
		}
		for _, decl := range f.Decls {
			fn, ok := decl.(*ast.FuncDecl)
			if !ok || fn.Recv != nil || !strings.HasPrefix(fn.Name.Name, "Test") || fn.Body == nil {
				continue
			}
			subs := map[string]bool{}
			ast.Inspect(fn.Body, func(n ast.Node) bool {
				call, ok := n.(*ast.CallExpr)
				if !ok || len(call.Args) == 0 {
					return true
				}
				if sel, ok := call.Fun.(*ast.SelectorExpr); !ok || sel.Sel.Name != "Run" {
					return true
				}
				if lit, ok := call.Args[0].(*ast.BasicLit); ok && lit.Kind == token.STRING {
					if name, err := strconv.Unquote(lit.Value); err == nil {
						subs[name] = true
					}
				}
				return true
			})
			out[dir][fn.Name.Name] = subs
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func TestThreatModelReferencesExist(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join(root, "docs", "threat-model.md"))
	if err != nil {
		t.Fatal(err)
	}
	doc := string(raw)
	tests := loadTests(t)

	// Test references: a backticked package directory sets the package for
	// the backticked test names after it, up to the end of the table cell
	// (or of the line, outside tables).
	refs := 0
	for n, line := range strings.Split(doc, "\n") {
		cells := []string{line}
		if strings.HasPrefix(line, "|") {
			cells = strings.Split(line, "|")
		}
		for _, cell := range cells {
			pkg := ""
			for _, m := range backticked.FindAllStringSubmatch(cell, -1) {
				tok := m[1]
				// #nosec G703 -- a path from the repository's own docs, only stat'ed
				if fi, err := os.Stat(filepath.Join(root, tok)); err == nil && fi.IsDir() {
					pkg = strings.TrimSuffix(tok, "/")
					continue
				}
				tm := testRef.FindStringSubmatch(tok)
				if tm == nil {
					continue
				}
				refs++
				name, sub := tm[1], tm[2]
				if pkg == "" {
					t.Errorf("line %d: %s is cited without its package (put the package directory in backticks before it)", n+1, name)
					continue
				}
				subs, ok := tests[pkg][name]
				if !ok {
					t.Errorf("line %d: threat model cites %s in %s, which no _test.go there defines", n+1, name, pkg)
					continue
				}
				if sub != "" && !subs[strings.ReplaceAll(sub, "_", " ")] {
					t.Errorf("line %d: threat model cites subtest %s/%s, which %s does not run", n+1, name, sub, name)
				}
			}
		}
	}
	if refs < 100 {
		t.Fatalf("only %d test references found: has the table format changed?", refs)
	}

	// Every threat row cites a test or an ADR; uncovered parts are known gaps.
	rows := 0
	inThreats := false
	for n, line := range strings.Split(doc, "\n") {
		if strings.HasPrefix(line, "| Threat |") {
			inThreats = true
			continue
		}
		if !inThreats || !strings.HasPrefix(line, "| ") {
			if inThreats && strings.TrimSpace(line) == "" && rows > 0 {
				inThreats = false
			}
			continue
		}
		cells := strings.Split(strings.Trim(strings.TrimSpace(line), "|"), "|")
		if len(cells) != 4 {
			t.Errorf("line %d: threat row with %d cells, want 4 (threat, mitigation, test/ADR, iteration)", n+1, len(cells))
			continue
		}
		rows++
		cite := cells[2]
		if !strings.Contains(cite, "`Test") && !adrRef.MatchString(cite) {
			t.Errorf("line %d: threat row cites no test and no ADR: %q", n+1, strings.TrimSpace(cite))
		}
		for _, g := range gapMarker.FindAllStringSubmatch(cite, -1) {
			gap := strings.TrimSpace(g[1])
			if !knownGaps[gap] {
				t.Errorf("line %d: uncovered part %q is not a known gap (add it to knownGaps on purpose)", n+1, gap)
			} else {
				t.Logf("known gap, no test yet: %s (line %d)", gap, n+1)
			}
		}
		if strings.Contains(cite, "—") && !gapMarker.MatchString(cite) {
			t.Errorf("line %d: an uncovered part must be named as \"<gap>: —\": %q", n+1, strings.TrimSpace(cite))
		}
	}
	if rows < 50 {
		t.Fatalf("only %d threat rows found: has the table format changed?", rows)
	}

	adrs, err := os.ReadDir(filepath.Join(root, "docs", "adr"))
	if err != nil {
		t.Fatal(err)
	}
	have := map[string]bool{}
	for _, e := range adrs {
		if len(e.Name()) >= 4 {
			have[e.Name()[:4]] = true
		}
	}
	for _, m := range adrRef.FindAllStringSubmatch(doc, -1) {
		if !have[m[1]] {
			t.Errorf("threat model cites ADR-%s, which is not in docs/adr", m[1])
		}
	}
}
