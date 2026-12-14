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
- Never print secrets or customer data in logs, errors, PRs or chat.
- Never read `.env` or `.env.*` files unless a human asks for that exact file.

### Changes

- Never push to `main` or `master` directly. Work on a branch and open a PR.
- Never force-push a shared branch or rewrite its history.
- Never run destructive commands (dropping data, deleting cloud resources, `git reset --hard` on shared work) without a human's explicit go-ahead.
- Never add a dependency without checking it is maintained and needed.
<!-- org-standards:end -->

See [CONTRIBUTING.md](CONTRIBUTING.md) for how the repo is organized and built.

## Deploying to dev

- Add the `deploy-to-dev` label to the PR. A workflow merges the branch into `develop`, runs the develop builds, and comments the result on the PR.
- It swaps the label for `on-develop` on success, or `develop-ci-failed` when a build fails. If the merge conflicts or the push to `develop` fails, it removes the label and only comments: fix it and add the label again.
- You need write access to the repo. Only the labeled commit is deployed: after a new push, add the label again.
- A PR that changes `.github/workflows/` cannot be deployed this way. Merge it into `develop` by hand.
- Never push directly to `main`.

## Workflow actions

- After adding a workflow or changing a `uses:` line in `.github/`, run `gh actions-lock` (install: `gh extension install github/gh-actions-lock`) and commit `.github/workflows/actions.lock`. The `Verify actions lockfile` check fails the PR otherwise.
