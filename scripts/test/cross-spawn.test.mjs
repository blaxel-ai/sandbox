// Regression test for the cross-spawn override (GHSA-ghv9-86vm-4v8m, fixed by 7.1.0). cross-spawn reaches this
// project through @blaxel/core -> @hey-api/openapi-ts, which pins `cross-spawn: 7.0.6` exactly, so package.json
// overrides it. The parser is loaded through that same consumer, with process.platform spoofed to win32 before
// the load (cross-spawn reads it once at require time), and given an input from the advisory.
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
  return { req, path: req.resolve(chain.at(-1)) };
};

test("cross-spawn rejects line breaks in arguments of a batch file on Windows", () => {
  const { req, path } = resolveFrom("@blaxel/core", "@hey-api/openapi-ts", "cross-spawn/lib/parse");
  const platform = Object.getOwnPropertyDescriptor(process, "platform");
  Object.defineProperty(process, "platform", { value: "win32" });
  try {
    delete req.cache[path];
    const parse = req(path);
    // cmd.exe cannot escape a line break: 7.0.6 returns a command line carrying it, 7.1.0 throws.
    assert.throws(() => parse("tool.bat", ["a\nb"], { shell: false }), TypeError);
  } finally {
    Object.defineProperty(process, "platform", platform);
    delete req.cache[path];
  }
});
