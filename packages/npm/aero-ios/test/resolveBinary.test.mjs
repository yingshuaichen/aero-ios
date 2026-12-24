import test from "node:test";
import assert from "node:assert/strict";
import fs from "node:fs";
import http from "node:http";
import os from "node:os";
import path from "node:path";
import crypto from "node:crypto";
import { execFileSync } from "node:child_process";
import { createRequire } from "node:module";

const require = createRequire(import.meta.url);
const {
  PLATFORM_PACKAGES,
  OFFICIAL_RELEASE_BASE_URL,
  getPlatformTarget,
  getCacheBinaryPath,
  buildReleaseUrls,
  parseSha256Sums,
  verifyFileSha256,
  resolveBinaryPath,
  ensureBinaryPath,
} = require("../lib/resolveBinary.js");

test("getPlatformTarget maps all 6 supported platforms accurately", () => {
  assert.equal(Object.keys(PLATFORM_PACKAGES).length, 6);
  assert.equal(getPlatformTarget("darwin", "arm64").packageName, "aero-ios-darwin-arm64");
  assert.equal(getPlatformTarget("win32", "x64").binaryName, "aero-ios.exe");
  assert.throws(() => getPlatformTarget("freebsd", "x64"), /Unsupported platform/);
});

test("resolveBinaryPath honors AERO_IOS_BINARY_PATH and optionalDependency", () => {
  const tmpDir = fs.mkdtempSync(path.join(os.tmpdir(), "aero-ios-override-"));
  try {
    const fakeBin = path.join(tmpDir, "aero-ios");
    fs.writeFileSync(fakeBin, "#!/bin/sh\necho ok\n");
    const envRes = resolveBinaryPath({ env: { AERO_IOS_BINARY_PATH: fakeBin } });
    assert.equal(envRes.binaryPath, fakeBin);
    assert.equal(envRes.source, "env");

    const pkgDir = path.join(tmpDir, "aero-ios-darwin-arm64");
    const binDir = path.join(pkgDir, "bin");
    fs.mkdirSync(binDir, { recursive: true });
    const pkgJsonPath = path.join(pkgDir, "package.json");
    const binPath = path.join(binDir, "aero-ios");
    fs.writeFileSync(pkgJsonPath, JSON.stringify({ name: "aero-ios-darwin-arm64" }));
    fs.writeFileSync(binPath, "binary");
    const optRes = resolveBinaryPath({
      platform: "darwin",
      arch: "arm64",
      env: { AERO_IOS_CACHE_DIR: path.join(tmpDir, "empty-cache") },
      resolvePackage: () => pkgJsonPath,
    });
    assert.equal(optRes.binaryPath, binPath);
    assert.equal(optRes.source, "optionalDependency");
  } finally {
    fs.rmSync(tmpDir, { recursive: true, force: true });
  }
});

test("buildReleaseUrls anchors SHA256SUMS.txt to official GitHub and rejects insecure mirrors", () => {
  const urls = buildReleaseUrls({ version: "0.3.2", platform: "linux", arch: "x64" });
  assert.equal(urls.tag, "v0.3.2");
  assert.equal(urls.archiveName, "aero-ios-v0.3.2-linux-amd64.tar.gz");
  assert.equal(urls.checksumsUrl, `${OFFICIAL_RELEASE_BASE_URL}/v0.3.2/SHA256SUMS.txt`);
  assert.match(urls.cnMirrorArchiveUrl, /^https:\/\/gh-proxy\.com\//);
  assert.throws(
    () => buildReleaseUrls({ version: "0.3.2", platform: "linux", arch: "x64", mirrorBaseUrl: "http://bad.example" }),
    /HTTPS/i
  );
});

test("parseSha256Sums & verifyFileSha256 validate checksums strictly", () => {
  const tmpDir = fs.mkdtempSync(path.join(os.tmpdir(), "aero-ios-sha-"));
  try {
    const p = path.join(tmpDir, "a.bin");
    const payload = Buffer.from("aero-ios-payload");
    fs.writeFileSync(p, payload);
    const sha = crypto.createHash("sha256").update(payload).digest("hex");
    assert.equal(verifyFileSha256(p, sha.toUpperCase()).ok, true);
    assert.equal(verifyFileSha256(p, "0".repeat(64)).ok, false);
    const map = parseSha256Sums(`${sha}  aero-ios-v0.3.2-darwin-arm64.tar.gz\n`);
    assert.equal(map.get("aero-ios-v0.3.2-darwin-arm64.tar.gz"), sha);
  } finally {
    fs.rmSync(tmpDir, { recursive: true, force: true });
  }
});

test("ensureBinaryPath auto-downloads, verifies SHA-256, extracts to cache, and reuses cache", async () => {
  if (process.platform === "win32") return;
  const tmpDir = fs.mkdtempSync(path.join(os.tmpdir(), "aero-ios-autodl-"));
  const stageDir = path.join(tmpDir, "stage");
  const cacheDir = path.join(tmpDir, "cache");
  fs.mkdirSync(stageDir, { recursive: true });
  const payload = "#!/bin/sh\necho aero-ios\n";
  fs.writeFileSync(path.join(stageDir, "aero-ios"), payload, { mode: 0o755 });
  fs.writeFileSync(path.join(stageDir, "aero-ios-cmio"), "#!/bin/sh\necho cmio\n", { mode: 0o755 });
  const archiveName = "aero-ios-v0.3.2-darwin-arm64.tar.gz";
  const archivePath = path.join(tmpDir, archiveName);
  execFileSync("tar", ["-czf", archivePath, "-C", stageDir, "."]);
  const archiveBytes = fs.readFileSync(archivePath);
  const archiveSha = crypto.createHash("sha256").update(archiveBytes).digest("hex");

  let server;
  let hits = 0;
  try {
    server = http.createServer((req, res) => {
      if (req.url === `/v0.3.2/${archiveName}`) {
        hits += 1;
        res.writeHead(200);
        res.end(archiveBytes);
        return;
      }
      if (req.url === "/v0.3.2/SHA256SUMS.txt") {
        res.writeHead(200);
        res.end(`${archiveSha}  ${archiveName}\n`);
        return;
      }
      res.writeHead(404);
      res.end();
    });
    await new Promise((resolve) => server.listen(0, "127.0.0.1", resolve));
    const { port } = server.address();
    const missingPkg = () => {
      const err = new Error("MODULE_NOT_FOUND");
      err.code = "MODULE_NOT_FOUND";
      throw err;
    };

    const first = await ensureBinaryPath({
      platform: "darwin",
      arch: "arm64",
      version: "0.3.2",
      env: { AERO_IOS_CACHE_DIR: cacheDir },
      resolvePackage: missingPkg,
      releaseBaseUrlOverride: `http://127.0.0.1:${port}`,
      log: () => {},
    });
    assert.equal(first.source, "downloaded");
    assert.equal(hits, 1);
    assert.equal(fs.readFileSync(first.binaryPath, "utf8"), payload);
    assert.equal(fs.existsSync(path.join(path.dirname(first.binaryPath), "aero-ios-cmio")), true);

    const second = await ensureBinaryPath({
      platform: "darwin",
      arch: "arm64",
      version: "0.3.2",
      env: { AERO_IOS_CACHE_DIR: cacheDir },
      resolvePackage: missingPkg,
      releaseBaseUrlOverride: `http://127.0.0.1:${port}`,
      log: () => {},
    });
    assert.equal(second.source, "cache");
    assert.equal(hits, 1);
  } finally {
    if (server) await new Promise((resolve) => server.close(resolve));
    fs.rmSync(tmpDir, { recursive: true, force: true });
  }
});
