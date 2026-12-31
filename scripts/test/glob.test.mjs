// Regression test for the glob and minimatch overrides (GHSA-ph72-6qx5-m2gq, GHSA-c2rc-mfgr-7g6v, GHSA-hp5p-9wvv-f553,
// GHSA-p9q2-3w37-w9wr, GHSA-49wm-jrhm-7jr8, GHSA-2mvf-44v5-7m6v). glob reaches this project through
// @blaxel/core -> archiver -> archiver-utils, which declares `glob ^10`, so package.json overrides it to 15.x. The test
// resolves both packages through that chain, checks the advisory floors, and runs the glob calls archiver-utils makes
// (`file.expand`, `archiver.glob`) against real files, so a consumer broken by the new major fails here.
import assert from "node:assert/strict";
import { existsSync, mkdirSync, mkdtempSync, readFileSync, realpathSync, writeFileSync } from "node:fs";
import { createRequire } from "node:module";
import { tmpdir } from "node:os";
import { join } from "node:path";
import test from "node:test";

const resolveDir = (...chain) => {
  let req = createRequire(import.meta.url);
  let dir;
  for (const pkg of chain) {
    dir = (req.resolve.paths(pkg) ?? []).map((base) => join(base, pkg)).find((c) => existsSync(join(c, "package.json")));
    assert.ok(dir, `cannot resolve ${pkg}`);
    dir = realpathSync(dir);
    req = createRequire(join(dir, "package.json"));
  }
  return { dir, req };
};

const atLeast = (version, floor) => {
  const a = version.split(".").map(Number);
  const b = floor.split(".").map(Number);
  for (let i = 0; i < 3; i++) if (a[i] !== b[i]) return a[i] > b[i];
  return true;
};

const versionOf = (dir) => JSON.parse(readFileSync(join(dir, "package.json"), "utf8")).version;

test("archiver-utils resolves glob 15 at or above the advisory floor", () => {
  const { dir } = resolveDir("@blaxel/core", "archiver", "archiver-utils", "glob");
  const version = versionOf(dir);
  assert.equal(version.split(".")[0], "15");
  assert.ok(atLeast(version, "15.0.5"), `glob ${version} is below 15.0.5`);
});

test("minimatch resolves at or above the advisory floor for every consumer", () => {
  for (const chain of [
    ["@blaxel/core", "archiver", "archiver-utils", "glob", "minimatch"],
    ["@blaxel/core", "archiver", "readdir-glob", "minimatch"],
  ]) {
    const { dir } = resolveDir(...chain);
    const version = versionOf(dir);
    assert.equal(version.split(".")[0], "11", `${chain.join(" > ")} resolved ${version}`);
    assert.ok(atLeast(version, "11.0.25"), `minimatch ${version} is below 11.0.25`);
  }
});

test("archiver-utils file.expand and archiver.glob still match real files through glob 15", async () => {
  const root = mkdtempSync(join(tmpdir(), "glob-regression-"));
  mkdirSync(join(root, "a", "b"), { recursive: true });
  writeFileSync(join(root, "one.txt"), "1");
  writeFileSync(join(root, "a", "two.txt"), "2");
  writeFileSync(join(root, "a", "b", "three.txt"), "3");
  writeFileSync(join(root, "a", "b", "skip.log"), "x");

  const { req: archiverReq } = resolveDir("@blaxel/core", "archiver");
  const utils = archiverReq("archiver-utils");
  // archiver-utils ignores `cwd` in file.expand, so change into the fixture like its own callers do.
  const previous = process.cwd();
  process.chdir(root);
  let expanded;
  try {
    expanded = utils.file.expand("**/*.txt").sort();
  } finally {
    process.chdir(previous);
  }
  assert.deepEqual(expanded, ["a/b/three.txt", "a/two.txt", "one.txt"]);

  const archiver = archiverReq("archiver");
  const archive = archiver("zip");
  const names = [];
  archive.on("entry", (entry) => names.push(entry.name));
  archive.on("error", (err) => {
    throw err;
  });
  const drained = new Promise((resolve, reject) => {
    archive.on("end", resolve);
    archive.on("error", reject);
  });
  archive.resume();
  archive.glob("**/*.txt", { cwd: root });
  await archive.finalize();
  await drained;
  assert.deepEqual(names.sort(), ["a/b/three.txt", "a/two.txt", "one.txt"]);
});
