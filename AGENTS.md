# legion agent instructions

legion embeds malachi (`../malachi`, via a `replace` in go.mod). A change
the factory needs in the harness itself belongs in malachi, under its own
AGENTS.md, not worked around here.

- `internal/pipeline` owns every rule about what may happen when (states,
  checkpoints, rounds). Frontends (`cmd/legion`, `internal/web`) only call
  `Create`, `Advance` and `Decide`.
- Agents ask for a tier, never a model.
- Anything model-written (checks, test files, worktree contents) runs only
  inside malachi's sandbox; legion's own git commands run with hooks off and
  check the worktree's `.git` link first.
- Item records are training data: never drop a field to save effort, and
  keep human decisions with their reasons.
- `go vet ./... && go test ./...` before committing.
