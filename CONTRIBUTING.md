# Contributing to chronicle

Thank you for your interest in chronicle. Bug reports, docs fixes, features and reviews are all welcome.

- For a bug or a feature, open an issue first, so that we can agree on the approach before you write code.
- For a security problem, do not open an issue. Follow [SECURITY.md](SECURITY.md).
- All participation follows the [code of conduct](CODE_OF_CONDUCT.md).

## Set up

You need Go 1.27 or later, Docker, Node.js with pnpm (for the UI), [uv](https://docs.astral.sh/uv/) (for the Python
SDK) and Cargo (for the Rust SDK). The `Makefile` downloads the other tools into `bin/`, pinned and checked with
SHA-256.

```sh
git clone https://github.com/Thinnesen/chronicle && cd chronicle
make test lint
```

| Task | Command |
|---|---|
| Unit and envtest tests | `make test` |
| Tests that need PostgreSQL | `make postgres-up`, then `export CHRONICLE_TEST_POSTGRES=...` (the target prints it), then `make test` |
| Lint | `make lint` |
| End-to-end tests on Kind | `make test-e2e` (creates and deletes the Kind cluster `chronicle-e2e`) |
| Helm chart test on Kind | `make test-chart` |
| UI | `pnpm install`, `pnpm dev`, `pnpm lint`, `pnpm typecheck`, `pnpm test` in `ui/`; Playwright with `pnpm exec playwright test` |
| Python SDK | `uv run pytest` in `sdk/python/` |
| Rust SDK | `cargo test` and `cargo clippy` in `sdk/rust/` |

## Project layout

| Path | Content |
|---|---|
| `api/v1alpha1/` | The custom resources (Workflow, WorkflowTemplate, CronWorkflow) |
| `cmd/` | The binaries: the controller (`cmd/main.go`), the API server, the CLI and the step executor |
| `internal/engine/` | The workflow engine: a pure package without I/O, tested with table tests and fuzzing |
| `internal/controller/` | The reconcilers that apply the decisions of the engine to Kubernetes |
| `internal/server/` | The Connect-RPC API, the login and the web UI server |
| `internal/` (other) | Validation, the archive, artifacts, telemetry and more, one package per concern |
| `proto/` | The API definition. `gen/` and `ui/src/gen/` are generated from it |
| `ui/` | The web UI: TypeScript, React and Vite |
| `sdk/` | The SDKs for Go, Python and Rust |
| `dist/chart/` | The Helm chart |
| `docs/` | The user docs, the design and the decisions |

chronicle is a [Kubebuilder](https://book.kubebuilder.io) v4 project. Use the `kubebuilder` CLI to scaffold, and keep
the `+kubebuilder:scaffold` markers.

### Generated files

Do not edit generated files: `zz_generated.*`, `config/crd/bases/*`, `config/rbac/role.yaml`, `PROJECT`, `gen/` and
`ui/src/gen/`. Regenerate them:

- After a change in `api/`: `make manifests generate helm-crds`. `helm-crds` copies only the CRDs and the rules of
  the controller role into the chart.
- After a change in `proto/`: `make proto ui-proto`.

### The Helm chart

The templates in `dist/chart/` are written by hand. Do not run `kubebuilder edit --plugins=helm/v2-alpha`: it
overwrites `dist/chart/templates/manager/manager.yaml` and removes the executor image, the image volume setting and
the archive. Change the templates directly. `make helm-lint` and `make test-chart` check them.

## Make a change

1. Write the test first where a test protects real behavior: the engine, validation, security and the main user flows.
   Use table tests for pure logic, envtest for the controller and Playwright for the UI. Do not add tests for trivial
   code.
2. Keep the change small and focused. Keep files below 400 lines and functions short.
3. Return wrapped errors: `fmt.Errorf("...: %w", err)`. Never log a token, a cookie or a URL that contains a token.
4. Record a design change in [`docs/DECISIONS.md`](docs/DECISIONS.md) and update
   [`docs/DESIGN.md`](docs/DESIGN.md) in the same pull request.
5. Update the user docs in `docs/` when a behavior changes.
6. After a change to the controller, the server or the chart, run `make test-e2e`.

### Style

- Docs, comments and commit messages use [ASD-STE100 Simplified Technical English](https://www.asd-ste100.org): short
  sentences, the active voice, one instruction per sentence.
- Comments say why, not what. Start a doc comment with the name of the item, as in
  [Effective Go](https://go.dev/doc/effective_go).
- Go code follows `gofmt` and the linters in `.golangci.yml`.

### Dependencies

- Pin exact versions and commit the lockfiles (`go.sum`, `ui/pnpm-lock.yaml`, `sdk/python/uv.lock`,
  `sdk/rust/Cargo.lock`).
- Pin images by digest and GitHub Actions by commit SHA.
- Prefer the standard library. Add a module only when it clearly pays off.

## Commits and pull requests

Each pull request becomes one commit on `main` (squash merge). The PR title becomes the commit subject. The PR body
becomes the commit body. The release notes come from the commit subjects.

### The PR title

- Use [Conventional Commits](https://www.conventionalcommits.org): `type(scope): summary`. The scope is optional.
- The types are `feat`, `fix`, `perf`, `refactor`, `docs`, `test`, `build`, `ci`, `chore` and `revert`. Add `!`
  before the colon for a breaking change.
- Write the scope and the first word of the summary in lowercase.
- Do not end the title with a dot.
- Keep the title at 100 characters or less.
- Example: `fix(controller): keep the outputs of a retried step`.

The check `PR title` in CI applies these rules.

### The PR body

- Write one change on each line. Start each line with a marker:
  - 🔴 for a severe change: a change of behavior, a fix of a serious bug or a fix of a vulnerability.
  - 🟡 for a safe change: docs, tests, small fixes and version updates.
- Write full sentences in Simplified Technical English. End each sentence with a dot.
- Add `Fixes #123` on the last line if the pull request closes an issue.

### Before you ask for a review

- `make test lint` passes.
- For a UI change, `pnpm lint`, `pnpm typecheck` and `pnpm test` pass in `ui/`. Attach screenshots.
- Tests cover the change where they protect real behavior.
- The docs describe a new or changed behavior.
- Generated files are current. CI runs the generators and fails if a file changes.

Open the pull request against `main`. CI must pass before a review.

## After you open an issue

The labels show the state of an issue:

| Label | Meaning |
|---|---|
| `needs triage` | Nobody has examined the issue yet. Each new issue starts with this label. |
| `waiting on author` | The issue needs more data from the author, for example a workflow that reproduces the bug. |
| `accepted` | The bug or the feature is confirmed. A pull request for it is welcome. |

An issue that stays in `waiting on author` for a long time can be closed.

## Releases

A maintainer tags `vX.Y.Z` on `main`. The release workflow then publishes the image
(`ghcr.io/thinnesen/chronicle`), the Helm chart (`oci://ghcr.io/thinnesen/charts/chronicle`) and the CLI binaries, all
signed with Sigstore cosign. chronicle follows [Semantic Versioning](https://semver.org); in the 0.x series a minor
version can contain breaking changes.

## License

By contributing, you agree that your contributions are licensed under the [Apache License 2.0](LICENSE).
