# Config & Alias

## 1. Overview

`kubevpn alias` lets users name a kubevpn invocation (with its flags) in a YAML config file and
run it by short name — like an SSH `~/.ssh/config` alias. It also supports a **dependency chain**
(`Needs`): if cluster A is only reachable through cluster B, `alias A` first runs B, then A.

Alias YAML also supports `--kubeconfig-json`, which embeds a complete kubeconfig in the alias.
This syntax is **alias-only**: ordinary commands expose the standard `--kubeconfig` path flag, not
an inline flag. Before re-executing an alias, kubevpn validates the inline value and materializes
it to a private temporary file for the child process. `status --alias` uses the same strict parser,
but resolves the inline kubeconfig entirely in memory because it only queries connection identity;
it never materializes that inline value to a temporary file.

Entry point: `CmdAlias` (`cmd/kubevpn/cmds/alias.go`). The CLI itself is frozen; this doc describes
the existing behavior.

## 2. Config File

Source resolution order (`ParseAndGet`):

1. `--kubevpnconfig` / `-f` flag (or the `KUBEVPNCONFIG` env var) — a local path.
2. `--remote` / `-r` flag — a URL fetched via `util.DownloadFileStream`.
3. Default `~/.kubevpn/config.yaml` (`config.GetConfigFile()`).

The file is **multi-document YAML** (`---`-separated), each document a `Config`:

```yaml
Name: dev
Description: This is dev k8s environment
Needs: jumper
Flags:
  - connect
  - --kubeconfig=~/.kube/config
  - --namespace=default
---
Name: jumper
Description: This is jumper k8s environment
Flags:
  - connect
  - --kubeconfig=~/.kube/jumper_config
  - --namespace=test
```

```go
type Config struct {
    Name        string   `yaml:"Name"`
    Description string   `yaml:"Description"`
    Needs       string   `yaml:"Needs,omitempty"`
    Flags       []string `yaml:"Flags,omitempty"`
}
```

`Flags` is the full argv kubevpn will be re-invoked with (first element is the subcommand, e.g.
`connect`).

## 3. Dependency Resolution (`GetConfigs`)

`GetConfigs` walks the `Needs` chain to produce an **ordered** list, dependency-first:

```
GetConfigs(configs, name)
  m = {Name → Config}
  seen = {}
  loop:
    if name ∈ seen ⇒ "loop jump detected: a -> b -> a"   ── cycle guard
    cfg = m[name]; if absent ⇒ return what we have
    result = [cfg] ++ result          ── prepend so deps run first
    seen += name
    name = cfg.Needs; if "" ⇒ return result
```

- The result is prepended (`[]Config{cfg}` ahead of `result`), so for `dev → jumper` the returned
  order is `[jumper, dev]` — the dependency connects first.
- Cycles are detected via a `seen` set (`sets.New[string]`); a back-edge returns a
  `loop jump detected: …` error with the path.
- An unknown alias name yields a helpful error listing the available names.

## 4. Execution (`CmdAlias.RunE`)

Execution has three phases:

1. Parse every resolved `Config`, including all `Needs` dependencies. If any config is invalid, no
   child process starts.
2. After every config parses successfully, call `materializeAliasKubeconfig(conf)` for each config
   to remove inline kubeconfig syntax and add the resulting standard `--kubeconfig=<path>` argument
   in the correct argv position (§5).
3. Execute the materialized configs sequentially with `exec.Command(self, conf.Flags...)`, wiring
   through stdio and printing `Name` / `Description` / `Command`. Any child error aborts the chain.

So `alias` is a thin orchestrator: it does not embed connect logic, it just shells out to
`kubevpn <flags>` in the right order.

## 5. Inline Kubeconfig (`--kubeconfig-json`)

`parseAliasKubeconfig` is the shared, alias-only parser. It accepts both
`--kubeconfig-json=<value>` and two consecutive elements (`--kubeconfig-json`, `<value>`), validates
the value with `clientcmd.Load`, and returns the remaining flags without mutating the source
`Config`. A bare `--` ends alias flag processing: it and all following elements are preserved as
child run arguments, so kubeconfig-looking values after it are not parsed as alias configuration.
Duplicate or empty inline values, malformed kubeconfigs, and any combination of inline and
path-based kubeconfig flags before the separator are rejected. Errors identify the alias without
echoing its inline credentials. Alias names used in materialized paths must be non-empty base names
without path separators or traversal elements.

`materializeAliasKubeconfig` writes validated bytes through `util.ConvertToTempKubeconfigFile` to
`~/.kubevpn/temp/<AliasName>` (`config.GetTempPath()` + alias name), with mode `0600`. It inserts
`--kubeconfig=<that file>` immediately before the first bare `--`, or at the end when no separator
exists, so container/run arguments never receive the credential path. Explicit-path writes create a
private same-directory temporary file, sync and close it, then rename it over the destination rather
than following a symlink or rewriting an existing inode. Naming the temp file by alias keeps each
alias's materialized kubeconfig stable and distinct. The printed `Command` contains only this
materialized path, never the original inline value.

There is no root-command inline flag or conversion path. This keeps the feature scoped to
self-contained alias YAML while ordinary commands continue to use `--kubeconfig`.

### Status Resolution Without Materialization

`status --alias <name>` resolves every selected `Config` through `parseAliasKubeconfig` before
parsing the remaining flags. Inline bytes feed `util.InitFactoryByBytes` directly; path-based
aliases retain their standard `ConfigFlags` factory. Both forms then use
`util.ConvertToKubeConfigBytes` to flatten the config and obtain the workload namespace. When SSH
jump flags are present, `pkg/ssh.SshJumpBytes` rewrites those bytes in memory, and the resulting
factory is again built with `InitFactoryByBytes`. The SSH tunnel belongs to the individual status
lookup and is canceled before that lookup returns. Success and validation-failure paths create no
kubeconfig temporary files.

Connection identity uses the same manager namespace selection as `connect`:

1. An explicit `--manager-namespace` wins and skips detection.
2. Otherwise `manager.DetectManagerNamespace` looks for an existing manager.
3. If detection returns no namespace, the workload namespace is the fallback.

The namespace UID used for `ConnectionID` is read from that resolved manager namespace, not
unconditionally from the workload namespace. This keeps `status --alias` filters aligned with the
IDs assigned by Connect. Invalid inline input returns the sanitized alias parser error and never
falls back to `KUBECONFIG`, the default kubeconfig path, or another ambient configuration. Inline
contents and credentials are not included in status output or validation errors.

### Temporary-file ownership

Alias execution registers every intended materialized path with its ProcessSession before creating
files, including all `Needs` dependencies. The reference remains live until execution and cleanup
finish. Startup and user quit remove only unreferenced regular files under the temp directory; root
quit does not remove user files. The in-memory `status --alias` path creates no such reference or
file. See [57-resource-lifecycle.md](57-resource-lifecycle.md) for Store and reaper boundaries.

## 6. Related Files

| File | Purpose |
|---|---|
| `cmd/kubevpn/cmds/alias.go` | `CmdAlias`, `ParseAndGet`, `ParseConfig`, `GetConfigs`, `Config` type |
| `cmd/kubevpn/cmds/alias_kubeconfig.go` | Shared alias inline parser and child-process materialization |
| `cmd/kubevpn/cmds/status.go` | In-memory alias status resolution and manager-derived connection IDs |
| `cmd/kubevpn/cmds/root.go` | Standard root kubeconfig flags; no inline conversion |
| `pkg/util/kubeconfig.go` | `ConvertToKubeConfigBytes`, `InitFactoryByBytes`, `ConvertToTempKubeconfigFile` |
| `pkg/cluster/manager/discovery.go` | Existing traffic-manager namespace detection |
| `pkg/util/file.go` | `DownloadFileStream` (remote config) |
| `pkg/config` | `GetConfigFile`, `GetTempPath` |

## 7. Related Docs

- [14-rpc-daemon-mapping.md](14-rpc-daemon-mapping.md) — the subcommands an alias ultimately drives
- [15-ssh-architecture.md](15-ssh-architecture.md) — `Needs` is commonly used for SSH-jump-reachable clusters
