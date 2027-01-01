// Run: node --experimental-strip-types --test app/api/route.test.mjs   (fetch is stubbed, no network)
import assert from "node:assert/strict";
import { test } from "node:test";
import { DELETE, GET, POST } from "./[...path]/route.ts";

let sent;
globalThis.fetch = async (url, init) => {
  sent = { url, init };
  return url.endsWith("/stream")
    ? new Response("data: {}\n\n", { headers: { "content-type": "text/event-stream" } })
    : Response.json({ ok: true });
};

async function call(handler, method, path, headers) {
  sent = undefined;
  const req = new Request(`http://localhost:3000/api/${path}`, { method, headers, body: method === "POST" ? '{"on":true}' : undefined });
  return handler(req, { params: Promise.resolve({ path: path.split("?")[0].split("/") }) });
}

const evil = "https://evil.example";
for (const [name, headers, ok] of [
  ["localhost", { host: "localhost:3000", origin: "http://localhost:3000", "sec-fetch-site": "same-origin" }, true],
  ["phone, tailscale serve", { host: "mac.tail1234.ts.net", origin: "https://mac.tail1234.ts.net", "sec-fetch-site": "same-origin" }, true],
  ["phone, tailscale ip over http", { host: "100.64.0.1:3000", origin: "http://100.64.0.1:3000" }, true],
  ["curl", { host: "localhost:3000" }, true],
  ["other site", { host: "localhost:3000", origin: evil, "sec-fetch-site": "cross-site" }, false],
  ["other site, no sec-fetch", { host: "100.64.0.1:3000", origin: evil }, false],
  ["other local port", { host: "localhost:3000", origin: "http://localhost:9999", "sec-fetch-site": "same-site" }, false],
  ["sandboxed page", { host: "localhost:3000", origin: "null" }, false],
]) {
  test(`writes from ${name}: ${ok ? "forwarded" : "refused"}`, async () => {
    for (const [handler, method, path] of [[POST, "POST", "executor/kill"], [DELETE, "DELETE", "wallets/x"]]) {
      const res = await call(handler, method, path, headers);
      assert.equal(res.status, ok ? 200 : 403);
      assert.equal(sent !== undefined, ok);
    }
  });
}

test("calendar and SSE reads pass through", async () => {
  const headers = { host: "100.64.0.1:3000" };
  await call(GET, "GET", "calendar?mode=live", headers);
  assert.match(sent.url, /\/api\/calendar\?mode=live$/);
  const res = await call(GET, "GET", "stream", headers);
  assert.equal(res.headers.get("content-type"), "text/event-stream");
  assert.equal(res.headers.get("x-accel-buffering"), "no");
  assert.equal(await res.text(), "data: {}\n\n");
});
