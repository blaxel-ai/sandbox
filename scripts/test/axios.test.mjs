// Regression test for axios (GHSA-6746-99mh-37fc, fixed by 1.21.0). axios 1.7.6 to 1.20.0 look up `unsubscribe` on the
// AbortSignal through the prototype chain when the fetch adapter cleans up. With Object.prototype.unsubscribe polluted
// by some other bug, a truthy non-callable value made that cleanup throw an uncaught TypeError that ends a Node process.
// axios reaches this project through @blaxel/core, so it is loaded through that consumer.
import assert from "node:assert/strict";
import { existsSync, realpathSync } from "node:fs";
import { createServer } from "node:http";
import { createRequire } from "node:module";
import { join } from "node:path";
import test from "node:test";

const requireFrom = (...chain) => {
  let req = createRequire(import.meta.url);
  for (const pkg of chain.slice(0, -1)) {
    const dir = (req.resolve.paths(pkg) ?? []).map((base) => join(base, pkg)).find((c) => existsSync(join(c, "package.json")));
    assert.ok(dir, `cannot resolve ${pkg}`);
    req = createRequire(join(realpathSync(dir), "package.json"));
  }
  return req(chain.at(-1));
};

test("axios fetch adapter ignores a polluted Object.prototype.unsubscribe when cleaning up a real AbortSignal", async () => {
  const axios = requireFrom("@blaxel/core", "axios");
  const server = createServer((_, res) => res.end("ok"));
  await new Promise((resolve) => server.listen(0, "127.0.0.1", resolve));
  const uncaught = [];
  const onUncaught = (err) => uncaught.push(err);
  process.on("uncaughtException", onUncaught);
  Object.prototype.unsubscribe = "polluted";
  try {
    const controller = new AbortController();
    const res = await axios.get(`http://127.0.0.1:${server.address().port}/`, {
      adapter: "fetch",
      signal: controller.signal,
    });
    assert.equal(res.data, "ok");
    // The vulnerable cleanup threw from a microtask after the response completed.
    await new Promise((resolve) => setTimeout(resolve, 50));
  } finally {
    delete Object.prototype.unsubscribe;
    process.off("uncaughtException", onUncaught);
    await new Promise((resolve) => server.close(resolve));
  }
  assert.deepEqual(uncaught.map(String), []);
});
