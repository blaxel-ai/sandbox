# Deploying a PR to dev with the `deploy-to-dev` label

Repositories with `.github/workflows/deploy-to-dev.yml` put a pull request on dev when it gets the `deploy-to-dev` label. Use the label instead of merging the branch into `develop` by hand.

## What the label does

1. Merges the labeled commit into `develop` and pushes it.
2. Runs the develop build, as a push to `develop` would. A build whose paths the merge does not touch is skipped.
3. Comments the result on the pull request and replaces the label with `on-develop` (build passed) or `develop-ci-failed`.

Add the label again to redeploy, for example after a new push: a push made after the label is not deployed.

## When it refuses

- A pull request from a fork.
- A label added by a bot, or by someone without write access.
- A merge conflict with `develop`: merge `develop` into the branch, then add the label again.
- A change to `.github/workflows/`. The workflow's token cannot push workflow files, so merge that branch into `develop` by hand. The same applies when `develop` is behind `main` on `.github/workflows/`: merge `main` into `develop` by hand once, then add the label again.

## What stays manual

The label runs the build, not the steps that follow it today in some repos, for example restarting the cluster-gateway StatefulSet, rolling a host release onto the dev host in executionplane, or a `helm upgrade`. The repository's own docs list them.
