# legion

A software factory on [malachi](../malachi): agents with fixed roles take a
request through a spec, a build and a verification, stopping for a human at
two checkpoints. Proof of concept, built to be used on real repositories
(first: gusto).

```text
request ─► scout ─► spec agent ─► check writer ⇄ check validation + baseline ─► ⏸ you: approve spec
        ─► builder ⇄ checks + gate + verifier ─► final review ─► ⏸ you: accept ─► commit on legion/<id>
```

## Use

```sh
go build -o bin/legion ./cmd/legion
bin/legion serve -repo ~/code/gusto        # UI on http://127.0.0.1:7070
bin/legion new -repo ~/code/gusto "…"      # or from the terminal, to the first checkpoint
bin/legion approve|revise|reject ID [why]  # decide, then continue
bin/legion review ID [why]                 # at result review: ask the final reviewer first
bin/legion ls | show ID | agents
```

Put provider keys in `~/.legion/secrets.env` (`OPENCODE_API_KEY=…`;
`chmod 600`). legion loads it at startup, separately from malachi's own
`.env`, and malachi withholds those variables from every command an agent
runs. It is deliberately not called `.env`: worktrees live under
`~/.legion`, and tools such as `just` search parent directories for one.

Accepting commits to the item's branch `legion/<id>` in the target
repository; merging it is up to you.

## How it works

- **Registry** (`internal/registry`): scout, spec, checker, builder,
  verifier, reviewer. The scout (cheap) explores the repository and briefs
  the spec agent, so the strong model reads a few files instead of
  searching. The check writer (work tier) turns the spec's acceptance
  criteria into tests. The
  reviewer (strong) runs once, on work that passed everything else, and
  judges it against the original request; its questions are shown to you. Each names a
  model *tier*, a thinking level and the malachi tools it gets; role prompts
  are in `roles/`. Each runs as an embedded `coding.Session`.
- **Tiers** (`~/.legion/config.json`): `strong` (scarce; the spec agent),
  `work` (check writer, builder, verifier), `cheap`, `decision` and `embedding` (for the
  stretch goals). Defaults are in `internal/config`; agents can be
  overridden too: `{"agents": {"verifier": {"tier": "strong"}}}`.
- **Budgets.** `prices` in config.json (USD per million tokens, by model)
  let legion price every run itself. Each agent has a per-run cap
  (`maxCost`; scout $0.50, spec $1.50, checker $0.75, builder $1.00,
  verifier $0.50); a run
  that passes it is stopped before its next model call and the item fails
  with Retry available. Models without a price are not capped.
- **Checks are the metric.** The spec agent writes only `SPEC.md`. The
  check writer turns its acceptance criteria into `check.sh` and test
  files, in a clean checkout of the base commit where it can run them
  (sandboxed): it loops until they fail only for want of the work, never
  on their own setup. legion keeps the new files it leaves there and
  nothing else. legion runs the checks itself, in malachi's sandbox with no network, after
  restoring the original test files, and records any the builder changed.
  The builder runs them as its checkpoint but cannot make them pass by
  editing them.
- **The checks are validated before you see them**: they must only add
  files, parse (the repo's `syntax` command), not be named after legion,
  and on the unbuilt code neither already pass nor fail to compile for
  reasons the work will not fix (the baseline). Invalid checks go back to
  the check writer, up to `maxCheckAttempts` runs per version of the spec.
  If the verifier later finds the checks defective, they go back to the
  check writer, not to the spec agent, rather than round after round of
  building. A spec without `SPEC.md` goes back to the spec agent up to
  `maxSpecAttempts` times.
- **Per-repository settings** (`repos` in config.json):
  `{"~/code/gusto": {"syntax": "gofmt -l -e", "gate": "just ci", "links": ["web/node_modules"]}}`.
  The gate is the repository's own bar, run by legion every round. `links`
  are gitignored directories symlinked read-only from the main checkout so
  the gate runs offline; they are never committed. Debug a command with
  `legion sandbox -dir DIR -read DIR -- cmd`, which runs it as legion does.
- **Accepting** work that has not passed everything needs a reason, which
  is recorded and goes into the commit message. The subject comes from the
  builder's `Commit:` line, the body from the spec's Goal.
- **Isolation.** Each item gets a git worktree under `~/.legion/items/<id>/wt`
  (gitignored files such as `.env` are not there). The sandbox lets agents
  write only their working directory; the spec is read-only to the builder,
  and the verifier never sees the builder's transcript.
- **Records.** `~/.legion/items/<id>/` keeps the request, spec, checks, every
  run's transcript and token use, each round's diff, check output and
  verdict, and every human decision with its reason: the labelled data for
  the classifier and memory work to come.
- **UI** (`internal/web`): server-rendered HTML kept live by
  [Datastar](https://data-star.dev) over SSE; the client is vendored in
  `static/`. `serve` resumes items that were mid-flight and runs at most
  `-parallel` at once.

## Limits, for now

- No network for agents or checks (commands get a private loopback):
  anything that needs to download dependencies will not build; link them.
- Builder/verifier loops repeat up to `maxBuildRounds` (3) before asking you.
- An interrupted agent run restarts its step from scratch.
