# CI Workflows

This directory contains GitHub Actions workflows for the Jaeger project. The workflows are organized into a staged architecture to optimize CI resource usage and provide fail-fast behavior.

## Architecture Overview

The CI system uses a **Forked DAG (Directed Acyclic Graph)** orchestrated by `ci-orchestrator.yml`. The orchestrator supports two execution paths based on the context of the run:

- **Sequential path (~30m)**: Default for external contributors. Stage 1 must pass before Stage 2, and Stage 2 must pass before Stage 3. Provides fail-fast behavior that saves resources when linting or unit tests fail.
- **Parallel path (~10m)**: For trusted maintainers, merge queue, and main branch builds. All three stages start simultaneously after a setup step.

### CI Orchestrator

The main entry point for PR and branch CI is **`ci-orchestrator.yml`**, which:
1. Runs a **`setup`** job to determine the execution mode (parallel or sequential)
2. Triggers either the sequential or parallel path based on the result

#### Setup Job: Execution Mode Detection

The `setup` job determines whether to use parallel execution based on these **OR** conditions:

| Condition | Rationale |
|-----------|-----------|
| Push to `main` branch | Already merged, fully trusted |
| `merge_group` event | Merge Queue entry, high confidence |
| PR author is an org member (`MEMBER` or `OWNER`) | Trusted maintainer |
| PR author has 5+ merged PRs in this repo | Established contributor. Covers private org members whose `author_association` is incorrectly reported as `CONTRIBUTOR` when they lack direct team access. |
| PR author login is `dependabot[bot]`, `renovate-bot`, `Copilot`, or `ysh-bot` | Dependency automation bots, the Copilot coding agent, and the `ysh-bot` maintainer automation account (`Copilot` is the `user.login` for `copilot-swe-agent[bot]`; GitHub Search API returns 422 for that login so the merged-PR fallback cannot detect it) |
| PR has the `ci:parallel` label | Explicit opt-in |

#### Stage Workflows (DRY Encapsulation)

Each stage is encapsulated in a reusable "stage" workflow:

- **ci-orchestrator-stage1.yml** - Stage 1 workflows (Linters only — fast fail-fast gate)
- **ci-orchestrator-stage2.yml** - Stage 2 workflows (Unit Tests)
- **ci-orchestrator-stage3.yml** - Stage 3 workflows (Docker, E2E, Binaries, Static Analysis)

This avoids duplication: both the sequential and parallel paths call the same stage workflows.

#### Stage 1: Fast Gate (Linters only)
- **ci-lint-checks.yaml** - Go linting, DCO checks, generated files validation, shell script linting

`ci-lint-checks.yaml` also fails a pull request whose `jaeger` binary grows by more than 2%. When an
upstream upgrade links in code that the pull request has no way to avoid, no change to the branch can
bring the binary back under the threshold. A maintainer waives the gate for that pull request by
labeling it `accept-binary-size-increase` and describing the growth in the description; the job then
reports the measurement as a warning instead of failing. Adding the label to a pull request whose run
already failed takes effect on re-running the failed job, because the job reads the label from the
API rather than from the event that started the run.

#### Stage 2: Unit Tests
- **ci-unit-tests.yml** - Full unit test suite with coverage

#### Stage 3: Expensive Checks & Static Analysis
Executes in parallel within the stage:
- **ci-build-binaries.yml** - Multi-platform binary builds
- **ci-docker-build.yml** - Docker images for all components
- **ci-docker-all-in-one.yml** - All-in-one Docker image
- **ci-docker-hotrod.yml** - HotROD demo application image
- **ci-e2e-all.yml** - E2E test suite orchestrator (calls individual E2E workflows)
- **ci-e2e-spm.yml** - Service Performance Monitoring tests
- **ci-e2e-tailsampling.yml** - Tail sampling processor tests
- **codeql.yml** - Security scanning with CodeQL
- **dependency-review.yml** - Dependency vulnerability checks
- **fossa.yml** - License compliance scanning

#### Gatekeeper Job
The orchestrator includes a final **`ci-success`** job that:
- Runs after all stage jobs (regardless of which path was taken)
- Determines which path was used and validates its results
- Should be used as the required status check in GitHub branch protection rules

#### Summary Report
- **ci-summary-report.yml** - Runs after `ci-success`; merges the coverage profiles of all jobs and gates on the total

`ci-summary-report.yml` fails a pull request whose total coverage is below 95% or below the `main`
baseline. Deleting well-covered code lowers total coverage even when the coverage of the remaining
code is unchanged, and restoring it may take tests outside the scope of the pull request. A
maintainer waives the regression gate for that pull request by labeling it
`accept-coverage-decrease` and describing the drop in the description; the job then reports the
drop as a warning instead of failing. The label does not waive the 95% minimum. Adding the label to
a pull request whose run already failed takes effect on re-running the failed job, because the job
reads the label from the API rather than from the event that started the run.

### Execution Flow Diagram

```
                         ┌─────────┐
                         │  setup  │
                         └────┬────┘
              parallel=false  │  parallel=true
           ┌──────────────────┴──────────────────┐
           │  Sequential Path                     │  Parallel Path
           │                                      │
      ┌────▼──────┐                  ┌────────────┼────────────┐
      │ stage1-seq│                  │            │            │
      └────┬──────┘             ┌────▼───┐  ┌────▼───┐  ┌────▼───┐
           │                    │stage1- │  │stage2- │  │stage3- │
      ┌────▼──────┐             │  fast  │  │  fast  │  │  fast  │
      │ stage2-seq│             └────┬───┘  └────┬───┘  └────┬───┘
      └────┬──────┘                  │            │           │
           │                         └────────────┴───────────┘
      ┌────▼──────┐                              │
      │ stage3-seq│                              │
      └────┬──────┘                              │
           └──────────────────┬──────────────────┘
                         ┌────▼────┐
                         │ci-success│
                         └─────────┘
```

### Concurrency Control

The orchestrator manages concurrency centrally:
```yaml
concurrency:
  group: ${{ github.workflow }}-${{ github.event.pull_request.number || github.ref }}
  cancel-in-progress: true
```

This allows a single "kill-switch" to cancel older runs when new commits are pushed to a PR.

### Permissions Model

The orchestrator defaults to read-only repository access:

```yaml
permissions:
  contents: read
```

Reusable workflows can only use permissions passed by their caller, and each
called workflow can only keep or downgrade those permissions. The top-level
`contents: read` declaration is therefore only the default. Jobs that call a
reusable workflow and need additional scopes declare those scopes explicitly at
the call site instead of relying on `write-all`:

- **stage 1 and stage 2**: `contents: read`
- **stage 3**: `contents: read`, plus `packages: read`, `actions: read`, and
  `security-events: write` only so nested Docker and CodeQL workflows can
  request their required scopes
- **codeql.yml**: `security-events: write`, `actions: read`
- **ci-docker-all-in-one.yml**: `packages: read` for pulling from GHCR
- **ci-summary-report.yml**: `actions: write` for cache save and artifact
  download, and `pull-requests: read` for the label that waives the coverage
  regression gate. PR comments and check runs are handled by
  **ci-summary-report-publish.yml**, which runs from `workflow_run` in the base
  repository context with its own explicit `pull-requests: write` and
  `checks: write` permissions.

### Storage e2e Go build-cache pilot

Set the repository Actions variable `JAEGER_E2E_GO_CACHE` to `true` to enable
the pilot for Cassandra 5.x e2e with automatic schema creation, ClickHouse
August e2e, and gRPC e2e. Each job still runs the regular Go setup, builds
its own coverage-enabled executable, and runs its own tests. An extra cache
miss or failure does not skip the build or change coverage or metrics uploads.

Only the gRPC e2e job on a push to `main` saves the cache, after its test
and upload steps. It uses one key per UTC ISO week for each Go environment
and runner image. Older entries for that environment and image are eligible
for restore. Source and dependency edits do not change the Actions key. The
normal `go build` checks package inputs and rebuilds stale entries. PRs do not
save the pilot cache, and no job waits for a writer.

Before enabling, check that there is room for the previous and new snapshots
to coexist without evicting coverage or metrics baselines. The build-only
Trial snapshot was about 593 MiB; measure the full gRPC job's archive rather
than assuming it is the same size. Check a `main` seed, a subsequent PR hit,
and a miss. Compare summed runner time (including the restore and save) and
PR elapsed time separately, and verify that the existing baselines still restore.

If CI slows down or the extra cache displaces other caches, unset the
variable or set it to `false` to stop restores and saves. If needed, remove
only the `jaeger-e2e-go-cover-v1-` entries in the repository's Actions cache
list. Evicted baselines may need a fresh successful `main` run; released
binaries and stored application data are unaffected.

## Independent Workflows

The following workflows operate independently and are **not** part of the orchestrator:

### Release
- **ci-release-draft.yml** - Creates the draft GitHub release when a "Prepare release vX.Y.Z" PR merges to main
- **ci-release.yml** - Triggered on release events to build and publish artifacts

### Build Cache
- **ci-warm-go-cache.yml** - Saves the Go module cache and each part of the Go build cache on `main`, under the keys that `.github/actions/setup-go` computes. A job that uses `.github/actions/setup-go` restores the module cache and the parts that its `build-cache` input names, and saves nothing

### Automated Checks
- **ci-summary-report.yml** - Fan-in workflow triggered after CI Orchestrator completes; posts a consolidated PR comment with performance metrics comparison and code coverage gating (see `docs/adr/004-migrating-coverage-gating-to-github-actions.md`)
- **pr-changelog-label.yml** - Requires a `changelog:` label on every PR
- **pr-author-quota.yml** - Labels the PRs that exceed their author's limit of open PRs
- **pr-duplicates.yml** - Labels the PRs that duplicate an older PR linked to the same issue. Pull request and issue events dispatch the workflow on the default branch, and the dispatched run labels the duplicates
- **pr-linked-issue.yml** - Adds either `missing-issue` or `unapproved-issue` to a PR from an outside contributor that has no linked open `help wanted` issue, and comments with the policy. Pull request and issue events dispatch the workflow on the default branch, once for each pull request to check. A daily run closes the PRs that still carry one of the two labels a week after that comment
- **pr-waiting-for-author.yml** - Adds the `waiting-for-author` label when a maintainer comments in the PR conversation, and removes it when the author replies there or pushes anything other than a merge from the base branch
- **dco_merge_group.yml** - DCO verification for merge groups

### Opt-in Checks
- **ci-backward-compatibility.yml** - Writes the integration corpus with a Jaeger built from both the latest release and `main` and reads it back with the one built from the pull request. A backend joins by adding a matrix entry carrying the command that stands its storage up. Each job builds a second Jaeger and stands up a storage backend, so the workflow runs only on a pull request labelled `ci:backward-compat`, and it gates nothing.

### Scheduled Maintenance
- **stale.yml** - Marks and closes stale issues/PRs
- **scorecard.yml** - Security scorecard scanning

### Special Cases
- **ci-unit-tests-go-tip.yml** - Tests against Go development version (runs on main or when workflow modified)
- **codeql.yml** - Also runs on schedule (weekly) in addition to being called by orchestrator

## E2E Test Workflows

Individual E2E test workflows are called by `ci-e2e-all.yml`:
- ci-e2e-badger.yaml
- ci-e2e-cassandra.yml
- ci-e2e-clickhouse.yml
- ci-e2e-elasticsearch.yml
- ci-e2e-grpc.yml
- ci-e2e-kafka.yml
- ci-e2e-memory.yaml
- ci-e2e-opensearch.yml
- ci-e2e-query.yml

These workflows use `workflow_call` only and don't have independent triggers.

## Branch Protection

To require CI checks before merging, configure branch protection to require:
- **CI Orchestrator / ci-success** - This single check represents the entire CI pipeline

This is much simpler than requiring 10+ individual workflow checks.

## Local Development

Individual workflows can still be triggered manually via the GitHub Actions UI for testing or debugging purposes. On PR events, the CI orchestrator owns CI execution; independent policy workflows such as PR quota management may also run to maintain their own state.

## Benefits

1. **Reduced Feedback Loop**: Trusted contributors get ~10m feedback instead of ~30m
2. **Fail-Fast for External Contributors**: Expensive checks only run after cheaper ones pass, saving resources
3. **Simplified Branch Protection**: Single `ci-success` check represents the entire CI pipeline
4. **Centralized Concurrency Control**: Single kill-switch via `cancel-in-progress: true`
5. **DRY Stage Workflows**: Both execution paths reuse the same `ci-orchestrator-stage*.yml` workflows
6. **Maintainability**: Individual child workflows remain decoupled and independently testable
