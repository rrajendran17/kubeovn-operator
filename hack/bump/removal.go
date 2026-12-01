package main

import (
	"fmt"
	"go/ast"
	"go/format"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
)

// removal is an operator field whose upstream value was removed.
type removal struct {
	UpPath, OpPath string
	Field          fieldInfo
	Action         string
}

// fieldUsers returns the Go files (outside api/v1 and hack/) that use a field.
func fieldUsers(repo, goField string) ([]string, error) {
	re := regexp.MustCompile(`\.` + regexp.QuoteMeta(goField) + `\b`)
	var users []string
	err := filepath.WalkDir(repo, func(p string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(repo, p)
		if d.IsDir() {
			switch rel {
			case ".git", "bin", "vendor", "hack", "api", "test":
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(p, ".go") {
			return nil
		}
		b, err := os.ReadFile(p) //nolint:gosec // local repo
		if err != nil {
			return err
		}
		if re.Match(b) {
			users = append(users, rel)
		}
		return nil
	})
	return users, err
}

// planRemovals decides which removed upstream values can be dropped from the
// operator: the field must be a leaf, unused by the templates and by Go code.
func planRemovals(repo string, cands []removal) ([]removal, error) {
	vars, err := loadTemplateVars(repo)
	if err != nil {
		return nil, err
	}
	used := map[string]string{} // operator path -> template var using it
	for _, v := range vars {
		for _, r := range refsIn(v.Text) {
			used[r] = v.Name
		}
	}
	out := make([]removal, 0, len(cands))
	for _, c := range cands {
		switch {
		case c.Action != "":
		case !c.Field.Leaf || c.Field.FieldName == "":
			c.Action = "kept: not a plain field, remove manually if no longer needed"
		case used[c.OpPath] != "":
			c.Action = "kept: still used by template " + used[c.OpPath]
		default:
			users, err := fieldUsers(repo, c.Field.FieldName)
			if err != nil {
				return nil, err
			}
			if len(users) > 0 {
				c.Action = "kept: used in " + strings.Join(users, ", ")
			}
		}
		out = append(out, c)
	}
	return out, nil
}

// removeGoFields deletes fields (with their comments) from api/v1.
func removeGoFields(repo string, rs []removal) error {
	byFile := map[string][][2]int{}
	files, err := filepath.Glob(filepath.Join(repo, "api/v1/*_types.go"))
	if err != nil {
		return err
	}
	want := map[string]bool{}
	for _, r := range rs {
		want[r.Field.StructName+"."+r.Field.FieldName] = true
	}
	for _, path := range files {
		src, err := os.ReadFile(path) //nolint:gosec // local repo
		if err != nil {
			return err
		}
		fset := token.NewFileSet()
		f, err := parser.ParseFile(fset, path, src, parser.ParseComments)
		if err != nil {
			return err
		}
		ast.Inspect(f, func(n ast.Node) bool {
			ts, ok := n.(*ast.TypeSpec)
			if !ok {
				return true
			}
			st, ok := ts.Type.(*ast.StructType)
			if !ok {
				return false
			}
			for _, fld := range st.Fields.List {
				if len(fld.Names) != 1 || !want[ts.Name.Name+"."+fld.Names[0].Name] {
					continue
				}
				start := fset.Position(fld.Pos()).Offset
				if fld.Doc != nil {
					start = fset.Position(fld.Doc.Pos()).Offset
				}
				for start > 0 && src[start-1] != '\n' {
					start--
				}
				end := fset.Position(fld.End()).Offset
				for end < len(src) && src[end] != '\n' {
					end++
				}
				byFile[path] = append(byFile[path], [2]int{start, end + 1})
			}
			return false
		})
	}
	for path, ranges := range byFile {
		src, err := os.ReadFile(path) //nolint:gosec // local repo
		if err != nil {
			return err
		}
		sort.Slice(ranges, func(i, j int) bool { return ranges[i][0] > ranges[j][0] })
		for _, r := range ranges {
			src = append(src[:r[0]:r[0]], src[r[1]:]...)
		}
		out, err := format.Source(src)
		if err != nil {
			return fmt.Errorf("formatting %s after removing fields: %w", path, err)
		}
		if err := os.WriteFile(path, out, 0o644); err != nil { //nolint:gosec // local repo
			return err
		}
	}
	return nil
}

// remove deletes a key and its block from a YAML or template file.
func (d *lineDoc) remove(path []string) string {
	k, ok := d.find(path)
	if !ok {
		return "not present"
	}
	start, end := k.idx, d.blockEnd(k)
	// comments directly above the key belong to it
	for start > 0 && strings.HasPrefix(strings.TrimSpace(d.lines[start-1]), "#") && indentOfLine(d.lines[start-1]) == k.indent {
		start--
	}
	d.lines = append(d.lines[:start:start], d.lines[end:]...)
	return "removed"
}
