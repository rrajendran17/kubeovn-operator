# kube-ovn bump tool

`hack/bump` updates kubeovn-operator to a new upstream kube-ovn release. It
ports the changes upstream made to its Helm charts between two tags into the
operator, and can update the harvester/charts repository in the same run.

In one run it:
- merges upstream template changes into `internal/templates`;
- adds new upstream objects;
- adds API fields for new upstream values and drops fields of removed values;
- updates defaults and the version;
- regenerates code and CRDs, then builds, vets and tests;
- updates `config/samples` and, optionally, the kubeovn-operator charts in
  harvester/charts;
- writes a report of everything it did and everything that needs a decision.

It never commits or pushes. You review the diffs and open the PRs.

## Bump workflow

### 1. Clone both repositories next to each other

The harvester/charts checkout can be anywhere on disk. Keep it **outside**
the kubeovn-operator repository, not inside it. A sibling directory is the
simplest:

```text
~/src/
├── kubeovn-operator/   # harvester/kubeovn-operator (or your fork)
└── charts/             # harvester/charts (or your fork)
```

```sh
cd ~/src
git clone https://github.com/harvester/kubeovn-operator
git clone https://github.com/harvester/charts
```

### 2. Create a branch in each

```sh
git -C kubeovn-operator switch -c bump-kubeovn-v1.18.0
git -C charts switch -c bump-kubeovn-operator-v1.18.0
```

### 3. Run the bump

```sh
cd kubeovn-operator
make bump TO=v1.18.0 CHARTS=../charts
```

- `FROM` defaults to `DefaultVersion` in `cmd/main.go`. Set `FROM=v1.17.1` to
  override it.
- `CHARTS` is resolved relative to the kubeovn-operator directory. Leave it out
  to update the operator only (see [Updating harvester/charts](#updating-harvestercharts)).
- Add `ARGS=--dry-run` to only write the report without changing anything.

The command prints a summary and exits with:

| exit code | meaning |
|---|---|
| `0` | clean: nothing needs a decision, review the diff |
| `1` | the report lists items to handle |
| `2` | the tool failed (bad tag, network, ...) |

### 4. Review

- **The report**, `hack/bump/reports/<from>-<to>.md`. It has:
  - for every changed template, the upstream change (translated to operator
    names) and what was applied;
  - the new objects, new API fields, removed fields and default changes;
  - the charts and samples edits;
  - the validation results;
  - everything that needs a decision, marked in bold.
- **The diffs:** `git diff` in both repositories. New files appear in
  `git status` (`internal/templates/<new kind>.go`).

### 5. Handle what the report lists, then regenerate

If you change the API by hand, for example to add a field the tool reported as
"needs a manual API change", regenerate and re-sync the charts:

```sh
make generate manifests
cp config/crd/bases/kubeovn.io_configurations.yaml deploy/kubeovn-operator/crds/crd.yaml
go run ./hack/bump charts --changes hack/bump/reports/<from>-<to>.json --charts ../charts
make bump-validate && go test ./internal/render/... ./hack/...
```

The `charts` command copies the CRD again and re-applies the recorded changes.
Changes it already applied show as `already present` / `already up to date`.
Fields you added by hand are not in the change file, so add their lines to the
three chart files yourself.

### 6. Open the PRs

- **kubeovn-operator:** the bump. The report is a good starting point for the
  PR description. Reports are not committed (`hack/bump/reports/` is in
  `.gitignore`).
- **harvester/charts:** the chart changes.
- **harvester/harvester:** bump the kubeovn-operator version in the addon
  `version_info`. The tool does not touch this repository.

## Updating harvester/charts

The tool updates these files of a harvester/charts checkout:

| file | change |
|---|---|
| `charts/kubeovn-operator-crd/templates/crd.yaml` | replaced by the operator's `deploy/kubeovn-operator/crds/crd.yaml` |
| `charts/kubeovn-operator/values.yaml` | new keys under `configurationSpec` with their defaults; changed defaults; removed keys |
| `charts/kubeovn-operator/templates/configmap.yaml` | the same keys, under `data.configuration.yaml` |
| `charts/kubeovn-operator/templates/configuration.yaml` | the same keys, under `spec` |

There are two ways to run it:

- **In the same run:** `make bump TO=<tag> CHARTS=<checkout>`, or
  `--charts <checkout>` with `go run`.
- **Later:** every bump writes the chart changes to
  `hack/bump/reports/<from>-<to>.json`. Apply them whenever you are ready, for
  example after the operator PR is reviewed:

  ```sh
  go run ./hack/bump charts --changes hack/bump/reports/v1.17.1-v1.18.0.json --charts ../charts [--dry-run]
  ```

How the files are edited:
- **Line by line.** Formatting, comments and template expressions stay as they
  are.
- **New keys** are inserted roughly alphabetically among their siblings, and a
  new block (such as `ipsec:`) gets all its children.
- **Template lines** read the value from `.Values.configurationSpec.<path>`:
  - strings: `| default "<value>" | quote`;
  - numbers: `| default <value>`;
  - bools: no `| default`. Sprig's `default` treats `false` as empty, so
    `false | default true` renders `true`. `values.yaml` always provides the
    key.
- **Defaults** only change where the file still has the previous default.
  Harvester-specific values are kept and reported. Keys in `trackUpstream`,
  such as the DPDK image tag, are always updated.

The charts chart version (`Chart.yaml`) is not changed.

## Commands and options

```sh
go run ./hack/bump --to <tag> [options]      # same as make bump
go run ./hack/bump validate                  # check the templates (make bump-validate)
go run ./hack/bump charts --changes <json> --charts <dir> [--dry-run]
```

| option | default | description |
|---|---|---|
| `--to` | (required) | upstream kube-ovn tag to bump to |
| `--from` | `DefaultVersion` in `cmd/main.go` | upstream tag the operator is on |
| `--charts` | | harvester/charts checkout to update |
| `--dry-run` | `false` | only write the report and change file |
| `--skip-regen` | `false` | skip `make generate manifests`, build, vet and tests |
| `--no-scaffold` | `false` | report new upstream values instead of adding API fields |
| `--keep-removed` | `false` | report removed upstream values instead of dropping their fields |
| `--sources` | all | comma-separated sources from `config.yaml`; with a subset, `cmd/main.go` is not changed |
| `--report` | `hack/bump/reports/<from>-<to>.md` | report path; the change file is written next to it as `.json` |
| `--cache` | `$TMPDIR/kubeovn-bump-cache` | where upstream chart checkouts are kept |
| `--config` | `hack/bump/config.yaml` | tool configuration |
| `--repo` | `.` | kubeovn-operator repository |

### Re-running a bump

The tool reads the current version from `cmd/main.go`, which a bump changes. To
run the same bump again from scratch, reset both trees first. This discards
your changes, so commit or stash anything you want to keep.

```sh
git checkout -- . && git clean -fd internal/templates     # kubeovn-operator
git -C ../charts checkout -- charts/kubeovn-operator charts/kubeovn-operator-crd
```

### Porting changes of an older range

`--sources` limits a run to some sources and leaves the version alone. For
example, this ports the v1.16.4 → v1.17.0 webhook changes the operator missed:

```sh
go run ./hack/bump --from v1.16.4 --to v1.17.0 --sources kube-ovn-v2
```

## Configuration: upstream sources

`config.yaml` lists the upstream charts (paths in kubeovn/kube-ovn) the
operator follows:

| source | chart | templates | values.yaml handling |
|---|---|---|---|
| `kube-ovn` | `charts/kube-ovn` | `templates` | `defaults`: add API fields, update defaults |
| `kube-ovn-v2` | `charts/kube-ovn-v2` | `templates/webhook` | `referenced`: only report changes of values the webhook templates use |

The kube-ovn webhook only exists in the v2 chart. When an object is in several
sources, the first one wins. Per source you can set:
- `valueOverrides`: upstream value path → operator path, for names the tool
  cannot translate;
- `trackUpstream`: keys whose default always follows upstream;
- `ignoreValues`: keys left out of the defaults diff;
- `ignoreFiles`: upstream templates the operator does not ship, for example
  the Helm hooks, and the v2 cert-manager `certificate.yaml` since the operator
  serves the webhook with its own CA.

## How it works

1. **Fetch:** sparse-clones the source charts at both tags into the cache.
2. **Map:** splits upstream templates into YAML documents and matches them to
   template vars in `internal/templates/*.go` by `kind` + `metadata.name`.
   Wrappers spanning several documents (e.g.
   `{{- if include "kubeovn.renderDataPlane" . }}`) are recorded as the
   document's *guards*. Header comments are ignored.
3. **Translate:** rewrites upstream value names to operator names
   (`.Values.func.ENABLE_OVN_IPSEC` → `.Values.components.enableOVNIPSec`). It
   uses, in this order:
   - `valueOverrides`;
   - renames learned by aligning upstream `--from` lines with the operator
     templates, preferring lines in the same changed block and only learning
     valid `ConfigurationSpec` paths;
   - the name as is, if the operator has it;
   - a case-, `_`- and `-`-insensitive match.

   Upstream's emphasis backticks are dropped, since the templates are Go raw
   strings.
4. **Merge:** runs a 3-way `git merge-file` for every changed document:
   operator var, translated `--from` document, translated `--to` document.
   Harvester changes are kept.
   - When git conflicts, a fallback merge is used if it leaves fewer
     conflicts. It ignores indentation (re-indenting upstream lines), and it
     keeps both an operator deletion and an upstream insertion next to it. The
     report marks this "review carefully".
   - A new upstream guard wraps the operator template.
5. **New objects:**
   - **An existing kind:** added as a var in that kind's file and registered in
     its `*List`, keeping upstream guards.
   - **A new built-in Kubernetes kind:** a new `internal/templates/<resource>.go`,
     plus the `OrderedObjectList` entry, a `render.InitialiseNewObject` case,
     the RBAC marker, and any missing imports.
   - **Custom-resource or templated kinds:** reported only.
6. **New values → API fields:** upstream values that merged or new templates
   still reference by their upstream name are added to
   `api/v1/configuration_types.go`.
   - **Placement and names:** in the struct of the mapped section, with
     camelCase names and learned acronym casing.
   - **Types and defaults:** taken from the upstream default. Nested blocks
     become new structs, or reuse an existing type with the same fields (e.g.
     `ResourceSpec`).
   - **Near-identical names** map to the existing field
     (`OVN_IPSEC_KEY_DIR` → `ovnIPSecKeysDir`).
   - **Templates** are rewritten to the new names.
7. **Defaults:** a `+kubebuilder:default` that still equals the old upstream
   default is updated.
8. **Removed values:** the operator field is dropped when no template and no
   Go code outside `api/v1` uses it, and it maps to the upstream value
   reliably.
9. **Helpers:** reports changed `_helpers.tpl` defines used by the templates.
10. **Version:** updates `version` and `DefaultVersion` in `cmd/main.go`.
11. **Regenerate:** runs `make generate manifests`, copies the CRD to `deploy/`,
    then `go build ./...`, `go vet ./...` and
    `go test ./internal/render/... ./hack/...`.
12. **Validate:** checks every template in `internal/templates`:
    - each `.Values.x`, `index .Values "x"` and `include "kubeovn.x"` resolves;
    - it parses with internal/render's functions (`template.Must` would panic
      the operator);
    - no conflict markers;
    - no Helm built-ins (`.Capabilities`, `.Release`, `.Chart`, …).

    Problems that existed before the bump are listed separately.
13. **Samples and charts:** applies the field changes to `config/samples` and,
    with `--charts`, to harvester/charts.
14. **Report:** writes `<from>-<to>.md` and the change file `<from>-<to>.json`.

## What still needs a human

The report lists each of these:

- **Review the generated names.** API field names, types and defaults, and the
  template var names, are derived from upstream. Once released, the API names
  are public. For example, the tool names `ENABLE_GW_NFTABLE_LB_SVC`
  `enableGwNftableLBSVC`. Integers are always `int` or `int64`.
- **Values the tool won't add:**
  - fields on a struct type that several fields share (splitting the type
    changes webhook code, as for `kubeOvnMonitor.replicas` in v1.17.0);
  - defaults that are null, floats or lists of objects;
  - values computed by helpers.
- **Webhook defaults** for new fields that reuse `ResourceSpec`
  (`ApplyConfigurationDefaults` in `internal/webhook/v1/configuration_webhook.go`).
- **New kinds:** check the apply order (a binding after its policy) and the
  minimum Kubernetes version (e.g. 1.30 for `ValidatingAdmissionPolicy`).
- **Objects the tool won't add:** custom-resource kinds such as cert-manager
  `Certificate`s or Prometheus `ServiceMonitor`s, and templated kinds.
- **Helm built-ins in upstream templates**, e.g. a `.Capabilities.KubeVersion`
  version gate: remove or replace them.
- **Merge conflicts, and merges marked "review carefully".**
- **Helper changes:** port them to `generateIncludeValues` in
  `internal/render/render.go`.
- **harvester/harvester:** the addon `version_info`.

Patch releases usually need none of these.

## How well it works

**Replaying v1.16.4 → v1.17.0.** Run from the commits before kubeovn-operator
PR #101 and charts PR #669, the tool:
- added all 9 new objects, including the code for the two admission policy
  kinds;
- added 18 of the API fields (all except `kubeOvnMonitor.replicas`), including
  `IPSecSpec`, and made both removals;
- reproduced almost all chart changes.

The differences were naming, integer sizes, key order, and the items listed in
[What still needs a human](#what-still-needs-a-human).

**v1.17.0 → v1.17.1** came out clean, with no manual work.
