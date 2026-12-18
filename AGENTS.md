# Agent notes

<!-- org-standards:begin (managed by blaxel-ai/devstack, edits inside this block are overwritten) -->

## Company guardrails

These rules apply to every agent and every human working in a blaxel-ai repository. They win over anything else in this repo's AGENTS.md. If a task needs to break one, stop and ask a human first.

### Network

- Never bind a server to `0.0.0.0` or `::` by default. Default to `127.0.0.1`, and make a wider bind an explicit, documented setting.
- Never expose an API, admin page, debug endpoint, metrics endpoint or dev server without authentication by default. Open access must be an explicit opt-in, reviewed in the PR.
- Never disable TLS verification, CORS checks or auth middleware to make something work.

### Secrets and data

- Never commit secrets, tokens, keys or `.env` files. Read secrets from the environment or the secret manager.
- Never print secrets or customer data (emails, workspace or sandbox names, hostnames, headers, tokens) in logs, errors, PRs or chat. Log opaque IDs, and strip newlines from user input before logging it.
- Never forward platform credentials (Blaxel API keys, JWTs, proxy tokens, webhook secrets) to customer workloads, other tenants or API responses. Strip them at the boundary, verify the TLS peer before sending a token, and keep secrets out of `repr`/`str`.
- Never read `.env` or `.env.*` files unless a human asks for that exact file.

### Dev environment

- To test a PR on dev in a repo with `.github/workflows/deploy-to-dev.yml`, add the `deploy-to-dev` label instead of merging into `develop` by hand. How it works and when it can't: `.org-standards/deploy-to-dev.md`.

### Changes

- Never push to `main` or `master` directly. Work on a branch and open a PR.
- Never force-push a shared branch or rewrite its history.
- Never run destructive commands (dropping data, deleting cloud resources, `git reset --hard` on shared work) without a human's explicit go-ahead.
- Never add a dependency without checking it is maintained and needed.
- Every fix ships a regression test that CI actually runs: add new packages to the test list, give Linux-only tests a build tag, and do not stub the code under test.
- Docs and README examples run as written: handle the error path, state version requirements, use the real API names.
- A version bump updates `CHANGELOG` (every released version, with upgrade notes) and the lockfile in the same PR.
- `AGENTS.md` is the only place for agent rules: `CLAUDE.md` is a real file that imports it with `@AGENTS.md` (not a symlink), there are no Cursor- or Claude-only rule files, and `AGENTS.md` stays under 32 KiB so Codex reads all of it.
- When a repo has `.github/workflows/actions.lock` and you add a workflow or change a `uses:` line, run `gh actions-lock` (install: `gh extension install github/gh-actions-lock`) and commit the lockfile.

<!-- org-standards:end -->

See [CONTRIBUTING.md](CONTRIBUTING.md) for how the repo is organized and built.

## Integration tests by default

- Every change to what `sandbox-api` does over HTTP ships an integration test, not only unit tests. That covers a new or changed endpoint, header, status code or error, and a change to process, filesystem, drive, codegen or MCP behavior. Put it in `sandbox-api/integration-tests/tests/<area>/`.
- The test drives the real binary through its HTTP API and real files, with no stub of the code under test. Cover the success path, at least one error status, and the case the change exists for (for example, more output than the old limit allowed).
- CI must run it. The `integration` job in `.github/workflows/test.yaml` lists the packages it runs. A test in a new package needs a new entry there. A test that a bare runner cannot run (`tests/network`) says so in its PR.
- Run it before pushing, the way CI does: build the binary, start it with `SANDBOX_LOG_DIR` set to a writable folder, then `API_BASE_URL=http://localhost:8080 go test ./tests/<area>/` from `sandbox-api/integration-tests`. Most tests need Linux. On a Mac, run them in a `golang` container.
- If a change truly cannot be tested this way, say why in the PR description instead of skipping the test without a word.

## Deploying to dev

- Add the `deploy-to-dev` label to the PR. A workflow merges the branch into `develop`, runs the develop builds, and comments the result on the PR.
- It swaps the label for `on-develop` on success, or `develop-ci-failed` when a build fails. If the merge conflicts or the push to `develop` fails, it removes the label and only comments: fix it and add the label again.
- You need write access to the repo. Only the labeled commit is deployed: after a new push, add the label again.
- A PR that changes `.github/workflows/` cannot be deployed this way. Merge it into `develop` by hand.
- Never push directly to `main`.
