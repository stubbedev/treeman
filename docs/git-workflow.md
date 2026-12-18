# Git workflow

`treeman git` bundles the daily git verbs with a built-in interactive
picker (no fzf needed) and shell completion. All UI renders to stderr,
so stdout stays clean for `cd "$(…)"` wrappers.

```sh
treeman git commit            # message prompt, ticket prefix taken from the branch
treeman git commit fix login  # same, prompt pre-filled (commits directly when scripted)
treeman git push              # guards protected branches and upstream divergence
treeman git add               # multi-select stage: M → add -p, D/A → add
treeman git switch            # switch this worktree in place (creating a missing branch); picker lists branches no worktree holds
treeman git log               # interactive log: show / cherry-pick / revert / copy hash
treeman git diff --pick       # three-dot diff against a picked branch (--patch writes a .diff)
treeman git pull --base       # pull the origin branch the current branch was forked off (recorded, upstream, else inferred from history)
treeman git stash pop         # pick a stash
treeman git amend|undo|discard|branch-delete|sync-branch|fixup
```

Every subcommand and flag is listed in the
[CLI reference](cli.md#treeman-git).

## Picker keys

| Key | Action |
|---|---|
| typing | filter |
| Enter | accept the highlighted row |
| Tab | mark (multi-select pickers) |
| Ctrl+C | the picker's secondary action when it has one (e.g. `create` in `treeman go`), else quit |
| Enter on a query nothing matches | the secondary action when there is one, else nothing |
| Esc | quit the whole command with no action |

The footer under each picker lists its keys, e.g.
`enter go · ctrl+c create · esc quit`.

`TREEMAN_PICKER_HEIGHT` sets the list height (default 10). Colours
respect `NO_COLOR` and `--color`.

## Changing directory

A child process can't `cd` its parent shell, so commands that land you
somewhere print the destination path and the `tm` shell function does
the `cd`. `tm` is also treeman under a short name: a treeman command runs
as treeman and completes as treeman does.

```sh
eval "$(treeman shell-init zsh)"    # or bash / fish
tm KON-1234                         # cd to the worktree whose branch names KON-1234 (create it if needed)
tm -                                # cd to the previously visited worktree
tm main                             # cd to the main worktree
tm -b develop KON-1235             # create the worktree from develop, then cd to it
tm rm                               # delete the current worktree, then cd to main
tm rm --force                       # the same, passing --force to treeman worktree delete
tm ls                               # list worktrees
tm status                           # treeman status
tm go status                        # cd to a worktree named like a treeman command
```

`tm rm` refuses to run in the main worktree. `--name` picks another
function name, so one `eval` replaces a hand-written wrapper:

```sh
eval "$(treeman shell-init zsh --name gwt)"   # gwt KON-1234, gwt -, gwt main, gwt rm, gwt ls
```

`treeman go` prints the directory to `cd` into and never checks a branch
out in the main worktree; use `git switch` there. Without the shim,
`treeman go -f KON-1234` opens `$SHELL` in the worktree instead of
printing it; exit that shell to return. A ticket key finds the branch
that contains it (`feature/KON-1234-login`); several matches open a
picker, and no match opens the branch wizard to pick a prefix instead
of creating a branch named just `KON-1234`. The `contrib/tm.*`
files hold the same shims; see [shell integration](cli.md#shell-integration).
