package main

import (
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// chartChange is a Configuration API change that the harvester/charts files
// and config/samples have to follow.
type chartChange struct {
	Kind  string      `json:"kind"`            // "add", "default" or "remove"
	Path  string      `json:"path"`            // operator .Values path, e.g. components.enableRecompute
	Value interface{} `json:"value,omitempty"` // add: default value (scalar or map)
	Old   string      `json:"old,omitempty"`   // default: previous default
	New   interface{} `json:"new,omitempty"`   // default: new default
	Force bool        `json:"force,omitempty"` // default: update even if the file has a different value
}

type changeSet struct {
	From    string        `json:"from"`
	To      string        `json:"to"`
	Changes []chartChange `json:"changes"`
}

type fileResult struct {
	File, Path, Action string
}

// chartFile describes a file holding Configuration values and where they live.
type chartFile struct {
	rel      string
	root     []string
	template bool
}

var (
	chartsCRD   = "charts/kubeovn-operator-crd/templates/crd.yaml"
	chartsFiles = []chartFile{
		{"charts/kubeovn-operator/values.yaml", []string{"configurationSpec"}, false},
		{"charts/kubeovn-operator/templates/configmap.yaml", []string{"data", "configuration.yaml"}, true},
		{"charts/kubeovn-operator/templates/configuration.yaml", []string{"spec"}, true},
	}
	sampleFile = chartFile{"config/samples/kubeovn.io_v1_configuration.yaml", []string{"spec"}, false}
)

// applyChanges applies the changes to the files below dir and returns what was
// done per file and path.
func applyChanges(dir string, files []chartFile, changes []chartChange, dryRun bool) ([]fileResult, error) {
	var results []fileResult
	for _, cf := range files {
		path := filepath.Join(dir, cf.rel)
		b, err := os.ReadFile(path) //nolint:gosec // developer tool: local checkout
		if err != nil {
			return nil, err
		}
		doc := newLineDoc(string(b))
		if _, ok := doc.find(cf.root); !ok {
			return nil, fmt.Errorf("%s: %s not found", cf.rel, strings.Join(cf.root, "."))
		}
		for _, c := range changes {
			segs := strings.Split(c.Path, ".")
			full := append(append([]string{}, cf.root...), segs...)
			var action string
			switch c.Kind {
			case "add":
				if _, ok := doc.find(full); ok {
					action = "already present"
					break
				}
				parent, err := doc.ensure(full[:len(full)-1])
				if err != nil {
					action = "FAILED: " + err.Error()
					break
				}
				key := segs[len(segs)-1]
				err = doc.insertChild(parent.path, key, func(indent string) []string {
					if cf.template {
						return renderTemplate(indent, key, c.Path, c.Value)
					}
					return renderYAML(indent, key, c.Value)
				})
				if err != nil {
					action = "FAILED: " + err.Error()
					break
				}
				action = "added"
			case "remove":
				action = doc.remove(full)
			case "default":
				if cf.template {
					action = doc.setTemplateDefault(full, c.Old, c.New, c.Force)
				} else {
					action = doc.setYAMLValue(full, c.Old, c.New, c.Force)
				}
			}
			results = append(results, fileResult{cf.rel, c.Path, action})
		}
		if !dryRun {
			if err := os.WriteFile(path, []byte(doc.String()), 0o644); err != nil { //nolint:gosec // local checkout
				return nil, err
			}
		}
	}
	return results, nil
}

// syncCharts copies the CRD and applies the changes to a harvester/charts checkout.
func syncCharts(repo, charts string, cs changeSet, dryRun bool) ([]fileResult, error) {
	if _, err := os.Stat(filepath.Join(charts, chartsFiles[0].rel)); err != nil {
		return nil, fmt.Errorf("%s does not look like a harvester/charts checkout: %w", charts, err)
	}
	results, err := applyChanges(charts, chartsFiles, cs.Changes, dryRun)
	if err != nil {
		return nil, err
	}
	src := filepath.Join(repo, "deploy/kubeovn-operator/crds/crd.yaml")
	crd, err := os.ReadFile(src) //nolint:gosec // local repo
	if err != nil {
		return nil, err
	}
	dst := filepath.Join(charts, chartsCRD)
	old, _ := os.ReadFile(dst) //nolint:gosec // local checkout
	action := "copied from deploy/kubeovn-operator/crds/crd.yaml"
	switch {
	case string(old) == string(crd):
		action = "already up to date"
	case dryRun:
		action = "would copy from deploy/kubeovn-operator/crds/crd.yaml"
	default:
		if err := os.WriteFile(dst, crd, 0o644); err != nil { //nolint:gosec // local checkout
			return nil, err
		}
	}
	return append(results, fileResult{chartsCRD, "", action}), nil
}

func writeChangeSet(path string, cs changeSet) error {
	b, err := json.MarshalIndent(cs, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(path, append(b, '\n'), 0o644) //nolint:gosec // local report
}

// runCharts applies a change set written by a previous bump to a charts checkout:
//
//	go run ./hack/bump charts --changes hack/bump/reports/v1.17.0-v1.17.1.json --charts ../charts
func runCharts(args []string) int {
	fs := flag.NewFlagSet("charts", flag.ExitOnError)
	repo := fs.String("repo", ".", "path to the kubeovn-operator repository (for the CRD)")
	changes := fs.String("changes", "", "change set written by the bump (hack/bump/reports/<from>-<to>.json)")
	charts := fs.String("charts", "", "path to the harvester/charts checkout")
	dryRun := fs.Bool("dry-run", false, "only print what would change")
	_ = fs.Parse(args)
	if *changes == "" || *charts == "" {
		fs.Usage()
		return 2
	}
	b, err := os.ReadFile(*changes)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 2
	}
	var cs changeSet
	if err := json.Unmarshal(b, &cs); err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 2
	}
	results, err := syncCharts(*repo, *charts, cs, *dryRun)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 2
	}
	failed := 0
	for _, r := range results {
		fmt.Printf("%s: %s: %s\n", r.File, r.Path, r.Action)
		if strings.HasPrefix(r.Action, "FAILED") {
			failed++
		}
	}
	if failed > 0 {
		return 1
	}
	return 0
}
