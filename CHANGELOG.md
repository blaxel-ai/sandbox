# Changelog

## [0.2.104](https://github.com/blaxel-ai/sandbox/compare/v0.2.103...v0.2.104) (2026-12-31)


### Bug Fixes

* **deps:** bump glob to 15.0.20 and minimatch to 11.0.31 in scripts/ ([#505](https://github.com/blaxel-ai/sandbox/issues/505)) ([5bf99c0](https://github.com/blaxel-ai/sandbox/commit/5bf99c0cbba2d952e3ad1accd0fa9d672229c7fb))
* **deps:** bump js-yaml and ws in scripts/ (GHSA-2xrw-5p2q-h55j, GHSA-rx28-c24h-x234, GHSA-w7p6-25gg-jppr) ([#503](https://github.com/blaxel-ai/sandbox/issues/503)) ([c0423e5](https://github.com/blaxel-ai/sandbox/commit/c0423e500466a9c0de53519707cd894b48736bdc))

## [0.2.103](https://github.com/blaxel-ai/sandbox/compare/v0.2.102...v0.2.103) (2026-12-30)


### Bug Fixes

* **deps:** remove orjson from the jupyter-server image ([#498](https://github.com/blaxel-ai/sandbox/issues/498)) ([205d4c0](https://github.com/blaxel-ai/sandbox/commit/205d4c0473f18014aacf588c9b02eb6e8d2af609))
* **mcp:** pass end-of-options marker before grep query ([#500](https://github.com/blaxel-ai/sandbox/issues/500)) ([3394147](https://github.com/blaxel-ai/sandbox/commit/33941473c82eb1e761b54f6b8eb116e393d0b462))

## [0.2.102](https://github.com/blaxel-ai/sandbox/compare/v0.2.101...v0.2.102) (2026-12-24)


### Bug Fixes

* **ci:** keep the develop sandbox-api release published and tagged at its build commit ([#492](https://github.com/blaxel-ai/sandbox/issues/492)) ([ce01980](https://github.com/blaxel-ai/sandbox/commit/ce0198097a545707977ed493308c3e2e57470e83))
* **isolation:** refuse upgrades to releases without per-port isolation ([#494](https://github.com/blaxel-ai/sandbox/issues/494)) ([4d8847f](https://github.com/blaxel-ai/sandbox/commit/4d8847f2463db31bd6246f64da1e602eba471678))

## [0.2.101](https://github.com/blaxel-ai/sandbox/compare/v0.2.100...v0.2.101) (2026-12-24)


### Bug Fixes

* **isolation:** drop the validation port's rules once an upgrade's validation ends ([#490](https://github.com/blaxel-ai/sandbox/issues/490)) ([8b1d57f](https://github.com/blaxel-ai/sandbox/commit/8b1d57fcfe0f8d2cb90b9b4f86f45be8f1f3fcba))
* **isolation:** keep the live API's rules while an upgrade validates the new binary ([#473](https://github.com/blaxel-ai/sandbox/issues/473)) ([eed6f7e](https://github.com/blaxel-ai/sandbox/commit/eed6f7e80a99f701b1b1c257510f5031588d51f7))
* **sandbox-api:** keep proxy state out of /tmp and verify it before trusting it ([#472](https://github.com/blaxel-ai/sandbox/issues/472)) ([e1c29fd](https://github.com/blaxel-ai/sandbox/commit/e1c29fdc160f90434eca4694d336222e3db055b1))

## [0.2.100](https://github.com/blaxel-ai/sandbox/compare/v0.2.99...v0.2.100) (2026-12-23)


### Bug Fixes

* **deps:** bump axios to 1.23.0 and hono to 4.13.28 in scripts ([#485](https://github.com/blaxel-ai/sandbox/issues/485)) ([95f1171](https://github.com/blaxel-ai/sandbox/commit/95f1171da083a1433ff705e7c16a9fedff5c88b0))
* **sandbox-api:** retry the first WireGuard handshake every second ([#488](https://github.com/blaxel-ai/sandbox/issues/488)) ([82f3602](https://github.com/blaxel-ai/sandbox/commit/82f3602d9ae7c16beaeea95fd4b23297330eb26c))

## [0.2.99](https://github.com/blaxel-ai/sandbox/compare/v0.2.98...v0.2.99) (2026-12-22)


### Bug Fixes

* **sandbox-api:** pin the WireGuard peer route before the first handshake ([#482](https://github.com/blaxel-ai/sandbox/issues/482)) ([ada09f7](https://github.com/blaxel-ai/sandbox/commit/ada09f71f304305be7bd2a7e13c4ce4519305d40))

## [0.2.98](https://github.com/blaxel-ai/sandbox/compare/v0.2.97...v0.2.98) (2026-12-22)


### Bug Fixes

* **sandbox-api:** renew the WireGuard session before the first packet after a standby ([#479](https://github.com/blaxel-ai/sandbox/issues/479)) ([c8f9898](https://github.com/blaxel-ai/sandbox/commit/c8f9898edb8b57ba4336ede42c129038b95695b0))

## [0.2.97](https://github.com/blaxel-ai/sandbox/compare/v0.2.96...v0.2.97) (2026-12-22)


### Bug Fixes

* **drive:** lower the blfs read cache from 128 MB to 32 MB ([#474](https://github.com/blaxel-ai/sandbox/issues/474)) ([25f73a1](https://github.com/blaxel-ai/sandbox/commit/25f73a1b109c0ef8279f70d1427e05e7c473b8d5))

## [0.2.96](https://github.com/blaxel-ai/sandbox/compare/v0.2.95...v0.2.96) (2026-12-18)


### Features

* **hub:** ship GNU coreutils and openssl in the node image ([#471](https://github.com/blaxel-ai/sandbox/issues/471)) ([65ce5cc](https://github.com/blaxel-ai/sandbox/commit/65ce5cc608fcc3cc88e86dca7a60346bedd28fa8))


### Bug Fixes

* **ci:** run merge-to-develop on pull_request so deploy-to-dev works ([#470](https://github.com/blaxel-ai/sandbox/issues/470)) ([8e4446f](https://github.com/blaxel-ai/sandbox/commit/8e4446f01fcc704cbd45f2e7747e316e49f8d37c))
* **hub:** ship ubuntu-latest's default Node and Yarn in the github-runner image ([#468](https://github.com/blaxel-ai/sandbox/issues/468)) ([84d6200](https://github.com/blaxel-ai/sandbox/commit/84d62003daf76aea2c2947cc17cf25a71eca395d))

## [0.2.95](https://github.com/blaxel-ai/sandbox/compare/v0.2.94...v0.2.95) (2026-12-18)


### Bug Fixes

* **hub:** resolve *.localhost to loopback in the github-runner image ([#464](https://github.com/blaxel-ai/sandbox/issues/464)) ([e8cd333](https://github.com/blaxel-ai/sandbox/commit/e8cd333735b3edeb9290d621c214eb1aff9ebe5a))

## [0.2.94](https://github.com/blaxel-ai/sandbox/compare/v0.2.93...v0.2.94) (2026-12-18)


### Features

* **process:** read any range of a process' output from GET /process/{id}/logs/raw ([#462](https://github.com/blaxel-ai/sandbox/issues/462)) ([a82d5f7](https://github.com/blaxel-ai/sandbox/commit/a82d5f7a908e4e9bd6361f27e91f40b49dd75fbf))
