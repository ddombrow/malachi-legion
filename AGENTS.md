# legion agent instructions

legion embeds malachi's tagged releases (github.com/ddombrow/malachi). A
change the factory needs in the harness itself belongs in malachi
(`../malachi`), under its own AGENTS.md, not worked around here: release
it, then bump the version in go.mod. Never add a `replace` to a local path:
legion builds its own work orders in worktrees where that path does not
exist.

- `internal/pipeline` owns every rule about what may happen when (states,
  checkpoints, rounds). Frontends (`cmd/legion`, `internal/web`) only call
  `Create`, `Advance` and `Decide`.
- Agents ask for a tier, never a model.
- Anything model-written (checks, test files, worktree contents) runs only
  inside malachi's sandbox; legion's own git commands run with hooks off and
  check the worktree's `.git` link first.
- Item records are training data: never drop a field to save effort, and
  keep human decisions with their reasons.
- Records (projects, items, runs, checks, decisions, embeddings) live in
  Turso via `internal/store`; files under `items/<id>/` are for what agents
  and the sandbox touch. A new record field needs its column too:
  `internal/item`'s round-trip test fails until it has one. Turso locks the
  database to one process, so the CLI reaches records through `legion
  serve`'s API when it runs.
- `go vet ./... && go test ./...` before committing.
