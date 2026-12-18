// Regression test for the semver override (GHSA-rfgr-cjwv-66j6, fixed by 7.8.6). semver reaches this project through
// @blaxel/core -> @hey-api/openapi-ts, which pins `semver: 7.8.4` exactly, so package.json overrides it. Range parsing
// is exercised through that same consumer with the advisory's input: a long run of `=` characters with no version after it, which took 2.5 s
// at 32,000 characters on 7.8.4 (quadratic) and is linear on 7.8.6.
import assert from "node:assert/strict";
import { existsSync, realpathSync } from "node:fs";
import { createRequire } from "node:module";
import { join } from "node:path";
import test from "node:test";

const resolveFrom = (...chain) => {
  let req = createRequire(import.meta.url);
  for (const pkg of chain.slice(0, -1)) {
    const dir = (req.resolve.paths(pkg) ?? []).map((base) => join(base, pkg)).find((c) => existsSync(join(c, "package.json")));
    assert.ok(dir, `cannot resolve ${pkg}`);
    req = createRequire(join(realpathSync(dir), "package.json"));
  }
  return req;
};

test("semver parses a 32,000 character range of `=` without blocking the event loop", () => {
  const req = resolveFrom("@blaxel/core", "@hey-api/openapi-ts", "semver");
  const semver = req("semver");
  const range = "=".repeat(32000);
  const started = process.hrtime.bigint();
  semver.validRange(range);
  const ms = Number(process.hrtime.bigint() - started) / 1e6;
  // 7.8.4 needs about 2.5 s here; 7.8.6 answers in milliseconds. The margin keeps slow runners green.
  assert.ok(ms < 1000, `validRange took ${ms.toFixed(0)} ms`);
});
