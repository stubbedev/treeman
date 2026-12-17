# Migrating config

The config format changed in one breaking release: old config keys fail to
load with a message naming their replacement and
`treeman config migrate --write`. There is no compatibility layer; the
migration command converts the file in place while preserving comments,
key order, anchors and aliases.

## The command

```sh
treeman config migrate [--write] [--check] [FILE...]
```

- No `FILE`: every layer of the current repo that exists —
  `.treeman.yaml`, `.treeman.local.yaml`, hierarchical fragments, the global
  config, and every file they `include:`.
- Default: print a unified diff per changed file and exit `0`.
- `--write`: rewrite the files in place (write to a temporary file in the
  same directory, then rename). The previous content is recorded with
  `SnapshotConfig` first, so `treeman config history` and `treeman config
  restore` can bring it back.
- `--check`: exit `1` when any file would change (for CI).

The command parses YAML directly and never goes through the layered loader,
so it works even when the config currently fails to load. It edits the
`yaml.Node` tree, so comments, key order, anchors and aliases survive.
Where a merge key (`<<`) would now carry a renamed field, the converter
expands the merge and prints a warning to review.

## Conversion rules

| Old | New |
|---|---|
| `databases: [ ... ]` | `stores: { <id>: ... }` |
| store id | the name with `{slug}` / `{slug_dash}` and adjacent separators removed, lower-cased, non `[a-z0-9_]` replaced by `_`; on collision append `_2`, `_3` |
| `name_template`, `key_prefix` | `name` |
| `main_worktree.databases[i].name_template` / `.key_prefix` | `stores.<id>.main` (matched by index, the last time an index is used) |
| `main_worktree.databases[i].test_clones` / `.fanout` | dropped; when it differs from what the store's own `workers` derives, keep it as `workers.name` and print a warning |
| `branch_scoped: true` | `per: branch` |
| `test_clones: {clones: X, name_template: T}` | `workers: X` when `T` equals `<name>_test_{n}`; else `workers: {count: X, name: T}` |
| `ephemeral_server: true` | `server: private` plus `port: <id>_server` and a new `ports.<id>_server` range (printed as a warning to review) |
| `{db:N}`, `{db_host:N}`, `{db_port:N}` | `{store.<id>.name}`, `{store.<id>.host}`, `{store.<id>.port}` |
| a patch value that is textually equal to a store's `name` | `{store.<id>.name}` |
| `{target_db}`, `{target_host}`, `{target_port}` | `{name}`, `{host}`, `{port}` |
| `{port_x}` | `{port.x}` |
| `worktrees.links`, `worktrees.copies`, `patches` | `files` |
| `hooks.create-before-engines: [a, b]` | `setup: {step_1: a, step_2: b}`; a step whose first command starts with a known tool is named after it (`composer`, `npm`, `pnpm`, `yarn`, `bundle`, `pip`, `go`, `cargo`) |
| `hooks.create-after-engines`, `delete-before-engines`, `delete-after-engines`, `reset-after-engines`, `file-change` | `hooks.ready`, `delete`, `deleted`, `reset`, `change` |

`worktrees.links` and `worktrees.copies` become `link` / `copy` entries in
`files`. A patch whose file is already copied — exactly or through a copy
glob — becomes one `files` rule with `copy: true`, `format` and `set`.
`{db:N}` addresses the old `databases` list by index, in list order.
Rendered names do not change, so existing worktrees keep their databases.

## Loader error

An old key fails to load with the file, line, key and its replacement, ending
with:

```
run `treeman config migrate --write` to convert
```

Run `treeman doctor` to list every unknown key of every config layer at once.

## Release notes

Config format breaking change:

- `databases` is now the `stores` map keyed by store id; `name_template` and
  `key_prefix` are now `name`; `branch_scoped: true` is `per: branch`;
  `test_clones` is `workers`; `ephemeral_server: true` is `server: private`
  with a `port` slot; `main_worktree.databases[i]` is `stores.<id>.main`.
- `worktrees.links`, `worktrees.copies` and `patches` are now one `files` map.
- `hooks.create-before-engines` is `setup`; `create-after-engines` is
  `hooks.ready`, `delete-before-engines` is `hooks.delete`,
  `delete-after-engines` is `hooks.deleted`, `reset-after-engines` is
  `hooks.reset`, and `file-change` is `hooks.change`.
- `{db:N}`, `{db_host:N}`, `{db_port:N}`, `{target_db}`, `{target_host}`,
  `{target_port}` and `{port_x}` are now `{store.<id>.name}`,
  `{store.<id>.host}`, `{store.<id>.port}`, `{name}`, `{host}`, `{port}` and
  `{port.x}`.

Convert an existing config with:

```sh
treeman config migrate --write
```

Use `treeman config migrate --check` in CI to reject an unmigrated config.
