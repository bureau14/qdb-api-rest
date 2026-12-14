# .buildkite/ -- Conventions

Scope: the Buildkite pipeline file and its generator. The step
scripts the pipeline invokes live in `scripts/cicd/` (see its
`AGENTS.md`). qdb-nats-connector's pipeline is the reference for how
all of this should feel.

## Layout

- `pipeline.yml` is the pipeline: 1 lint step and 1 build, test and
  package step with a matrix of 8 platforms. The `qdb_pipeline` library
  generates it with its `tools/pipeline.py`: one step per platform and
  1 aggregate test report (`tools/README.md`, "The repository file").
  From the root of the repository, run
  `python3 .buildkite/tools/pipeline.py check` (needs
  `pip install -r .buildkite/tools/requirements.txt` and
  `BUILDKITE_BRANCH` set) after any change, and `generate` prints the
  YAML for inspection.
- `tools/` is the `bureau14/qdb-cicd-tools` git submodule (the
  `qdb_pipeline` library). Never edit here. Improvements go upstream in
  that repo and land as a SHA bump, the same rule as
  `scripts/tests/setup`.

## Facts

- The web pipeline's first step runs a commit's own
  `.buildkite/pipeline.py` when it has one, as the pin branches do, and
  `.buildkite/tools/pipeline.py` otherwise. So no branch needs a web-side
  pipeline change.
- The platform matrix mirrors quasardb's pipeline name for name, and
  qdb-duck uploads under the same platform slugs, so every step
  downloads both dependencies under its own variant: from
  `quasardb-build` the c-api, server and utils dists into `qdb/`, the
  QuasarDB project layout that the CGO environment
  (`scripts/cicd/AGENTS.md`) and `scripts/tests/setup/` expect, and from
  `qdb-duck` its package (DuckDB with the quasar extension linked in)
  into `duck/`. The lint step downloads both too, because
  golangci-lint's typecheck compiles the cgo packages. The link flags
  and build tags that consume the two trees are the root `.envrc`'s.
- Every download entry names the dependency's step (`step: build`) and
  this repository's own git ref. The artifacts plugin's plan step fixes
  the commit and key of each dependency before any job runs. It takes a
  dependency from the root build's branch when the dependency's
  repository has that branch, and else from the release line of the root
  build's commit, `master` or `main`. It starts a build of the dependency
  when no build has made that key yet, so a branch of this repository
  gets the dependency's master without `pipeline.yml` naming it. A pin to
  one of a dependency's branches is a literal `git_ref` in
  `pipeline.yml`, because the plan step reads pins from the committed
  YAML and refuses a ref that only the generator writes.
- qdbd runs in CI. The build step starts it via
  `scripts/tests/setup/start-services.sh` before building, and
  `hooks/pre-exit` stops it. The e2e harness in `tests/e2e/` runs last
  in the build step, after the Go tests, through
  `scripts/cicd/40.test-e2e.sh` (ADR-0015, and `docs/e2e.md`, "In
  Buildkite", specifies the step). The hook does not stop the REST
  servers the harness starts, because the harness Makefile's exit trap
  does.
- Every build step uploads and promotes the rest archive that
  `scripts/cicd/50.package.sh` packs, under the variant it downloads its
  dependencies under (`linux-core2-release`, for one). `qdb-pkg-archives`
  downloads it from this pipeline under the same variant and its own git
  ref, so a branch with the same name in both repositories builds the
  packages from this branch's binary.
- Doubled `$$` in env values escapes Buildkite's upload-time
  interpolation so agent-side variables (`QDB_CICD_AGENT_*`) survive to
  the agent shell.
- The pipeline builds from its GitHub webhook only on `master` and
  `3.14.x`, the org-wide `branch_configuration`. A feature branch is
  built by hand through the API, as the `buildkite` skill describes;
  `/rr-workflow`, Tools, holds this repository's parameters.
