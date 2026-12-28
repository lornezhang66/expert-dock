// 专家包浏览器直下载：接口行为（Content-Disposition/文件名/鉴权/404 边界）+ 按钮渲染。
// 事实源 worker/index.js 是 esbuild bundle、仅导出 default.fetch，
// 故全部用例黑盒驱动 fetch()，D1/R2 用内存 stub，零外部依赖（node --test）。
import { test } from "node:test";
import assert from "node:assert/strict";
import worker from "../worker/index.js";

const ORIGIN = "https://ed.lorne.top";
const CTX = { waitUntil() {} };
const SECRET = "unit-test-session-secret-0123456789abcdef";

// 仿 ZIP 头的包字节 + 64 位 hex sha，fixture 与 R2/D1 行共用
const PACKAGE_BYTES = new Uint8Array([0x50, 0x4b, 0x03, 0x04, 1, 2, 3, 4, 5]);
const SHA = "ab".repeat(32);
const SHARE_TOKEN = "A1b2C3d4E5f6G7h8I9j0";
const VERSION_ID = "11111111-2222-3333-4444-555555555555";
const EXPERT_ID = "aaaaaaaa-bbbb-cccc-dddd-eeeeeeeeeeee";
const PACKAGE_KEY = `packages/${EXPERT_ID}/1.2.0-x.zip`;

const shareRow = {
  id: "share-1", name: "demo-expert", description: "演示专家", type: "expert",
  version: "1.2.0", package_key: PACKAGE_KEY, package_sha256: SHA,
  package_size: PACKAGE_BYTES.byteLength,
  manifest: JSON.stringify({ displayName: { zh: "演示专家", en: "Demo" } }),
};
const versionRow = {
  name: "demo-expert", version: "1.2.0", package_key: PACKAGE_KEY,
  package_sha256: SHA, package_size: PACKAGE_BYTES.byteLength,
};
const expertRow = { id: EXPERT_ID, name: "demo-expert", description: "演示专家", type: "expert" };

function base64url(bytes) {
  let value = "";
  for (const byte of bytes) value += String.fromCharCode(byte);
  return btoa(value).replaceAll("+", "-").replaceAll("/", "_").replace(/=+$/, "");
}

// 复刻 worker 的会话签名（HMAC-SHA256(expires, SESSION_SECRET)），构造合法登录 cookie
async function sign(value, secret) {
  const key = await crypto.subtle.importKey("raw", new TextEncoder().encode(secret), { name: "HMAC", hash: "SHA-256" }, false, ["sign"]);
  return base64url(new Uint8Array(await crypto.subtle.sign("HMAC", key, new TextEncoder().encode(value))));
}
async function adminCookie() {
  const expires = Math.floor(Date.now() / 1e3) + 3600;
  return `ed_session=${expires}.${await sign(String(expires), SECRET)}`;
}

// 内存 D1 stub：按 SQL 特征子串路由到 fixture，未覆盖的查询直接抛错防误绿
function makeDb(t) {
  return {
    prepare(sql) {
      const stmt = {
        bind() { return stmt; },
        async first() {
          if (sql.includes("FROM shares s JOIN expert_versions") && sql.includes("s.token=?")) return t.share ?? null;
          if (sql.includes("FROM expert_versions v JOIN experts e")) return t.versionById ?? null;
          if (sql.includes("FROM experts WHERE id=?")) return t.expertRow ?? null;
          throw new Error("first 未模拟的查询: " + sql);
        },
        async all() {
          if (sql.includes("FROM expert_versions WHERE expert_id=?")) return { results: t.versions };
          if (sql.includes("FROM shares s JOIN expert_versions") && sql.includes("v.expert_id=?")) return { results: t.shares };
          throw new Error("all 未模拟的查询: " + sql);
        }
      };
      return stmt;
    },
    async batch() { throw new Error("batch 未模拟"); }
  };
}

// 内存 R2 stub（get 只服务下载路径）；默认预置包对象，缺包用例传空 Map
function makeEnv(t, objects = new Map([[PACKAGE_KEY, PACKAGE_BYTES]])) {
  return {
    DB: makeDb(t),
    PACKAGES: { async get(key) { const bytes = objects.get(key); return bytes ? { body: bytes, size: bytes.byteLength } : null; } },
    SESSION_SECRET: SECRET,
    ADMIN_PASSWORD: "unit-test-password"
  };
}

async function get(path, env, cookie) {
  const headers = cookie ? { cookie } : {};
  return worker.fetch(new Request(ORIGIN + path, { headers }), env, CTX);
}

test("分享下载：200 + attachment 头 + 文件名带专家名版本 + 原始字节", async () => {
  const res = await get(`/api/shares/${SHARE_TOKEN}/download`, makeEnv({ share: shareRow }));
  assert.equal(res.status, 200);
  assert.equal(res.headers.get("content-type"), "application/zip");
  assert.equal(res.headers.get("content-disposition"), 'attachment; filename="demo-expert-1.2.0.zip"');
  assert.equal(res.headers.get("content-length"), String(PACKAGE_BYTES.byteLength));
  assert.equal(res.headers.get("x-expertdock-sha256"), SHA);
  assert.equal(res.headers.get("cache-control"), "private, no-store");
  assert.equal(res.headers.get("x-content-type-options"), "nosniff");
  assert.deepEqual([...new Uint8Array(await res.arrayBuffer())], [...PACKAGE_BYTES]);
});

test("分享无效（不存在/停用/过期）→ 404 JSON", async () => {
  const res = await get(`/api/shares/${SHARE_TOKEN}/download`, makeEnv({ share: null }));
  assert.equal(res.status, 404);
  assert.match(res.headers.get("content-type") || "", /application\/json/);
  assert.equal((await res.json()).error, "分享链接不存在、已停用或已过期");
});

test("分享有效但 R2 包缺失 → 404 专家包不存在", async () => {
  const res = await get(`/api/shares/${SHARE_TOKEN}/download`, makeEnv({ share: shareRow }, new Map()));
  assert.equal(res.status, 404);
  assert.equal((await res.json()).error, "专家包不存在");
});

test("非法 token（路由白名单外字符）不进下载端点：未登录 → 302 /login", async () => {
  const res = await get(`/api/shares/bad$token/download`, makeEnv({ share: shareRow }));
  assert.equal(res.status, 302);
  assert.equal(res.headers.get("location"), `${ORIGIN}/login`);
});

test("文件名消毒：引号/换行等注入字符不进 Content-Disposition", async () => {
  const hostile = { ...shareRow, name: 'na"me\r\nX', version: '1.0.0"!' };
  const res = await get(`/api/shares/${SHARE_TOKEN}/download`, makeEnv({ share: hostile }));
  assert.equal(res.status, 200);
  const disposition = res.headers.get("content-disposition");
  // 整值锚定：只允许安全文件名形态，引号/CR/LF 一律进不来
  assert.match(disposition, /^attachment; filename="[A-Za-z0-9._-]+\.zip"$/);
});

test("分享页渲染「下载专家压缩包」按钮指向下载端点", async () => {
  const res = await get(`/s/${SHARE_TOKEN}`, makeEnv({ share: shareRow }));
  assert.equal(res.status, 200);
  const html = await res.text();
  assert.ok(html.includes("下载专家压缩包"));
  assert.ok(html.includes(`href="/api/shares/${SHARE_TOKEN}/download"`));
});

test("分享页无效 token → 404 且无下载按钮", async () => {
  const res = await get(`/s/${SHARE_TOKEN}`, makeEnv({ share: null }));
  assert.equal(res.status, 404);
  const html = await res.text();
  assert.ok(!html.includes("下载专家压缩包"));
});

test("管理后台按版本下载：未登录 → 302 /login", async () => {
  const res = await get(`/api/versions/${VERSION_ID}/download`, makeEnv({ versionById: versionRow }));
  assert.equal(res.status, 302);
  assert.equal(res.headers.get("location"), `${ORIGIN}/login`);
});

test("管理后台按版本下载：登录后 200 + attachment + 原始字节", async () => {
  const cookie = await adminCookie();
  const res = await get(`/api/versions/${VERSION_ID}/download`, makeEnv({ versionById: versionRow }), cookie);
  assert.equal(res.status, 200);
  assert.equal(res.headers.get("content-type"), "application/zip");
  assert.equal(res.headers.get("content-disposition"), 'attachment; filename="demo-expert-1.2.0.zip"');
  assert.equal(res.headers.get("x-expertdock-sha256"), SHA);
  assert.deepEqual([...new Uint8Array(await res.arrayBuffer())], [...PACKAGE_BYTES]);
});

test("管理后台按版本下载：版本不存在 → 404 页", async () => {
  const cookie = await adminCookie();
  const res = await get(`/api/versions/${VERSION_ID}/download`, makeEnv({ versionById: null }), cookie);
  assert.equal(res.status, 404);
  assert.ok((await res.text()).includes("版本不存在"));
});

test("管理后台按版本下载：R2 包缺失 → 404 页", async () => {
  const cookie = await adminCookie();
  const res = await get(`/api/versions/${VERSION_ID}/download`, makeEnv({ versionById: versionRow }, new Map()), cookie);
  assert.equal(res.status, 404);
  assert.ok((await res.text()).includes("包文件缺失"));
});

test("专家详情页版本表渲染「下载」按钮指向按版本端点", async () => {
  const cookie = await adminCookie();
  const t = { expertRow, versions: [{ id: VERSION_ID, version: "1.2.0", package_size: 1234, created_at: "2026-12-28 00:00:00" }], shares: [] };
  const res = await get(`/dashboard/experts/${EXPERT_ID}`, makeEnv(t), cookie);
  assert.equal(res.status, 200);
  const html = await res.text();
  assert.ok(html.includes(`href="/api/versions/${VERSION_ID}/download"`));
  assert.ok(html.includes(">下载</a>"));
});
