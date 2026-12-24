"use strict";

const crypto = require("node:crypto");
const fs = require("node:fs");
const os = require("node:os");
const path = require("node:path");
const { execFileSync } = require("node:child_process");

const pkg = require("../package.json");

const TOOL_NAME = "aero-ios";
const HAS_DARWIN_CMIO_HELPER = true;
const CMIO_HELPER_NAME = "aero-ios-cmio";

const OFFICIAL_RELEASE_BASE_URL =
  "https://github.com/yingshuaichen/aero-ios/releases/download";

const DEFAULT_CN_MIRROR_BASE_URL =
  "https://gh-proxy.com/https://github.com/yingshuaichen/aero-ios/releases/download";

const SHA256_HEX_RE = /^[0-9a-f]{64}$/;

const PLATFORM_PACKAGES = Object.freeze({
  "darwin-arm64": Object.freeze({
    packageName: "aero-ios-darwin-arm64",
    binaryName: "aero-ios",
    goos: "darwin",
    goarch: "arm64",
    archiveExt: "tar.gz",
  }),
  "darwin-x64": Object.freeze({
    packageName: "aero-ios-darwin-x64",
    binaryName: "aero-ios",
    goos: "darwin",
    goarch: "amd64",
    archiveExt: "tar.gz",
  }),
  "linux-x64": Object.freeze({
    packageName: "aero-ios-linux-x64",
    binaryName: "aero-ios",
    goos: "linux",
    goarch: "amd64",
    archiveExt: "tar.gz",
  }),
  "linux-arm64": Object.freeze({
    packageName: "aero-ios-linux-arm64",
    binaryName: "aero-ios",
    goos: "linux",
    goarch: "arm64",
    archiveExt: "tar.gz",
  }),
  "win32-x64": Object.freeze({
    packageName: "aero-ios-win32-x64",
    binaryName: "aero-ios.exe",
    goos: "windows",
    goarch: "amd64",
    archiveExt: "zip",
  }),
  "win32-arm64": Object.freeze({
    packageName: "aero-ios-win32-arm64",
    binaryName: "aero-ios.exe",
    goos: "windows",
    goarch: "arm64",
    archiveExt: "zip",
  }),
});

function getPlatformTarget(platform = process.platform, arch = process.arch) {
  const key = `${platform}-${arch}`;
  const target = PLATFORM_PACKAGES[key];
  if (!target) {
    const supported = Object.keys(PLATFORM_PACKAGES).join(", ");
    throw new Error(
      `Unsupported platform/architecture: ${key}. Supported targets: ${supported}.`
    );
  }
  return target;
}

function normalizeVersionTag(version = pkg.version) {
  const cleanVersion = String(version || pkg.version).trim();
  return cleanVersion.startsWith("v") ? cleanVersion : `v${cleanVersion}`;
}

function getCacheBinaryPath(options = {}) {
  const {
    version = pkg.version,
    platform = process.platform,
    arch = process.arch,
    cacheDir,
    env = process.env,
  } = options;
  const target = getPlatformTarget(platform, arch);
  const tag = normalizeVersionTag(version);
  const baseDir =
    (typeof cacheDir === "string" && cacheDir.trim()) ||
    (env && typeof env.AERO_IOS_CACHE_DIR === "string" && env.AERO_IOS_CACHE_DIR.trim()) ||
    path.join(os.homedir(), ".aero-ios", "cache");
  return path.join(baseDir, tag, `${platform}-${arch}`, target.binaryName);
}

function normalizeSha256(hash) {
  if (typeof hash !== "string") {
    throw new Error("Invalid SHA-256 digest: expected a 64-character hex string.");
  }
  const normalized = hash.trim().toLowerCase();
  if (!SHA256_HEX_RE.test(normalized)) {
    throw new Error(
      `Invalid SHA-256 digest "${hash}": must match /^[0-9a-f]{64}$/ after lowercase normalization.`
    );
  }
  return normalized;
}

function parseSha256Sums(content) {
  const map = new Map();
  if (typeof content !== "string") {
    return map;
  }
  for (const rawLine of content.split(/\r?\n/)) {
    const line = rawLine.trim();
    if (!line || line.startsWith("#")) {
      continue;
    }
    const match = line.match(/^([0-9a-fA-F]{64})\s+\*?(.+)$/);
    if (!match) {
      continue;
    }
    const digest = normalizeSha256(match[1]);
    const filename = match[2].trim();
    if (filename) {
      map.set(filename, digest);
    }
  }
  return map;
}

function verifyFileSha256(filePath, expectedSha256) {
  const expected = normalizeSha256(expectedSha256);
  const data = fs.readFileSync(filePath);
  const actual = crypto.createHash("sha256").update(data).digest("hex");
  return {
    ok: actual === expected,
    expected,
    actual,
  };
}

function validateMirrorBaseUrl(mirrorBaseUrl) {
  const trimmedMirror = String(mirrorBaseUrl).trim().replace(/\/+$/, "");
  let parsed;
  try {
    parsed = new URL(trimmedMirror);
  } catch {
    throw new Error(`Invalid mirror URL "${mirrorBaseUrl}": must be a valid HTTPS URL.`);
  }
  if (parsed.protocol !== "https:") {
    throw new Error(
      `Insecure mirror URL "${mirrorBaseUrl}": only HTTPS mirror URLs are permitted.`
    );
  }
  if (parsed.search || parsed.hash) {
    throw new Error(
      `Invalid mirror URL "${mirrorBaseUrl}": query parameters and hash fragments are not permitted.`
    );
  }
  return trimmedMirror;
}

function buildReleaseUrls(options = {}) {
  const {
    version = pkg.version,
    platform = process.platform,
    arch = process.arch,
    mirrorBaseUrl,
    releaseBaseUrlOverride,
  } = options;

  const target = getPlatformTarget(platform, arch);
  const tag = normalizeVersionTag(version);
  const archiveName = `${TOOL_NAME}-${tag}-${target.goos}-${target.goarch}.${target.archiveExt}`;
  const officialBase = releaseBaseUrlOverride
    ? String(releaseBaseUrlOverride).trim().replace(/\/+$/, "")
    : OFFICIAL_RELEASE_BASE_URL;
  const officialArchiveUrl = `${officialBase}/${tag}/${archiveName}`;
  const checksumsUrl = `${officialBase}/${tag}/SHA256SUMS.txt`;
  const cnMirrorArchiveUrl = `${DEFAULT_CN_MIRROR_BASE_URL}/${tag}/${archiveName}`;
  const cnMirrorChecksumsUrl = `${DEFAULT_CN_MIRROR_BASE_URL}/${tag}/SHA256SUMS.txt`;

  let downloadUrl = officialArchiveUrl;
  let mirrorChecksumsUrl = cnMirrorChecksumsUrl;
  if (mirrorBaseUrl && String(mirrorBaseUrl).trim() !== "") {
    const trimmedMirror = validateMirrorBaseUrl(mirrorBaseUrl);
    downloadUrl = `${trimmedMirror}/${tag}/${archiveName}`;
    mirrorChecksumsUrl = `${trimmedMirror}/${tag}/SHA256SUMS.txt`;
  }

  return {
    tag,
    archiveName,
    downloadUrl,
    officialArchiveUrl,
    cnMirrorArchiveUrl,
    checksumsUrl,
    mirrorChecksumsUrl,
  };
}

function isRegularFile(filePath, existsSync, statSync) {
  if (!existsSync(filePath)) {
    return false;
  }
  try {
    const stat = statSync(filePath);
    return Boolean(stat && typeof stat.isFile === "function" && stat.isFile());
  } catch {
    return false;
  }
}

function buildMissingBinaryError(target, urls, extraDetail) {
  const lines = [
    `${TOOL_NAME} precompiled binary package "${target.packageName}" is not installed.`,
    `This usually happens when optional dependencies were skipped (e.g. --no-optional / --omit=optional).`,
  ];
  if (extraDetail) {
    lines.push(``, `Automatic download fallback failed: ${extraDetail}`);
  }
  lines.push(
    ``,
    `To fix:`,
    `  1. Reinstall without skipping optional dependencies: npm install -g ${TOOL_NAME}`,
    `  2. Or download the release archive manually and verify its SHA-256 against the official checksums:`,
    `     Archive:   ${urls.downloadUrl}`,
    `     Checksums: ${urls.checksumsUrl}`,
    `  3. Then point AERO_IOS_BINARY_PATH to the extracted binary:`,
    `     export AERO_IOS_BINARY_PATH=/path/to/${target.binaryName}`
  );
  return new Error(lines.join("\n"));
}

function resolveBinaryPath(options = {}) {
  const {
    platform = process.platform,
    arch = process.arch,
    env = process.env,
    version = pkg.version,
    resolvePackage = (specifier) => require.resolve(specifier),
    existsSync = fs.existsSync,
    statSync = fs.statSync,
  } = options;

  const override =
    env && typeof env.AERO_IOS_BINARY_PATH === "string"
      ? env.AERO_IOS_BINARY_PATH.trim()
      : "";
  if (override) {
    if (!existsSync(override)) {
      throw new Error(
        `AERO_IOS_BINARY_PATH is set to "${override}", but that file does not exist.`
      );
    }
    let stat;
    try {
      stat = statSync(override);
    } catch (err) {
      throw new Error(
        `AERO_IOS_BINARY_PATH "${override}" could not be inspected: ${err instanceof Error ? err.message : String(err)}`
      );
    }
    if (!stat || typeof stat.isFile !== "function" || !stat.isFile()) {
      throw new Error(
        `AERO_IOS_BINARY_PATH is set to "${override}", but it is not a regular file.`
      );
    }
    return {
      binaryPath: override,
      source: "env",
    };
  }

  const target = getPlatformTarget(platform, arch);

  try {
    const pkgJsonPath = resolvePackage(`${target.packageName}/package.json`);
    const candidate = path.join(path.dirname(pkgJsonPath), "bin", target.binaryName);
    if (isRegularFile(candidate, existsSync, statSync)) {
      return {
        binaryPath: candidate,
        source: "optionalDependency",
        packageName: target.packageName,
      };
    }
  } catch {
    // Fall through to local cache check.
  }

  const cachedPath = getCacheBinaryPath({ version, platform, arch, env });
  if (isRegularFile(cachedPath, existsSync, statSync)) {
    return {
      binaryPath: cachedPath,
      source: "cache",
    };
  }

  const mirrorBaseUrl =
    env && typeof env.AERO_IOS_DOWNLOAD_MIRROR === "string"
      ? env.AERO_IOS_DOWNLOAD_MIRROR.trim()
      : "";
  const urls = buildReleaseUrls({
    version,
    platform,
    arch,
    mirrorBaseUrl: mirrorBaseUrl || undefined,
    releaseBaseUrlOverride: options.releaseBaseUrlOverride,
  });

  throw buildMissingBinaryError(target, urls);
}

async function fetchBufferWithTimeout(url, timeoutMs) {
  const controller = new AbortController();
  const timer = setTimeout(() => controller.abort(), timeoutMs);
  try {
    const res = await fetch(url, {
      redirect: "follow",
      signal: controller.signal,
      headers: {
        "User-Agent": `${TOOL_NAME}-npm/${pkg.version}`,
      },
    });
    if (!res.ok) {
      throw new Error(`HTTP ${res.status} ${res.statusText || ""} from ${url}`.trim());
    }
    const arrayBuf = await res.arrayBuffer();
    return Buffer.from(arrayBuf);
  } finally {
    clearTimeout(timer);
  }
}

function findExtractedFile(rootDir, wantedNames, maxDepth = 3) {
  function walk(dir, depth) {
    if (depth > maxDepth) {
      return null;
    }
    const entries = fs.readdirSync(dir, { withFileTypes: true });
    for (const wanted of wantedNames) {
      for (const entry of entries) {
        if (entry.isFile() && !entry.isSymbolicLink() && entry.name === wanted) {
          return path.join(dir, entry.name);
        }
      }
    }
    for (const entry of entries) {
      if (entry.isDirectory() && !entry.isSymbolicLink()) {
        const found = walk(path.join(dir, entry.name), depth + 1);
        if (found) {
          return found;
        }
      }
    }
    return null;
  }

  return walk(rootDir, 0);
}

function extractArchive(archivePath, extractDir, archiveExt) {
  if (archiveExt === "tar.gz") {
    execFileSync("tar", ["-xzf", archivePath, "-C", extractDir], {
      stdio: "pipe",
    });
    return;
  }

  if (archiveExt === "zip") {
    try {
      execFileSync("tar", ["-xf", archivePath, "-C", extractDir], {
        stdio: "pipe",
      });
      return;
    } catch {
      if (process.platform === "win32") {
        execFileSync(
          "powershell.exe",
          [
            "-NoProfile",
            "-NonInteractive",
            "-Command",
            "Expand-Archive -LiteralPath $env:AERO_ZIP_SRC -DestinationPath $env:AERO_ZIP_DST -Force",
          ],
          {
            stdio: "pipe",
            env: {
              ...process.env,
              AERO_ZIP_SRC: archivePath,
              AERO_ZIP_DST: extractDir,
            },
          }
        );
        return;
      }
      execFileSync("unzip", ["-oq", archivePath, "-d", extractDir], {
        stdio: "pipe",
      });
      return;
    }
  }

  throw new Error(`Unsupported archive extension: ${archiveExt}`);
}

function loadBundledChecksums() {
  const checksumsPath = path.join(__dirname, "..", "checksums.json");
  if (!fs.existsSync(checksumsPath)) {
    return null;
  }
  try {
    const parsed = JSON.parse(fs.readFileSync(checksumsPath, "utf8"));
    if (parsed && typeof parsed === "object" && parsed.files && typeof parsed.files === "object") {
      return parsed;
    }
  } catch {
    // Ignore malformed optional checksums file.
  }
  return null;
}

async function ensureBinaryPath(options = {}) {
  const {
    platform = process.platform,
    arch = process.arch,
    env = process.env,
    version = pkg.version,
    releaseBaseUrlOverride,
    bundledChecksums,
    log = (msg) => console.error(`[${TOOL_NAME}] ${msg}`),
  } = options;

  try {
    return resolveBinaryPath(options);
  } catch (syncErr) {
    if (
      (env && typeof env.AERO_IOS_BINARY_PATH === "string" && env.AERO_IOS_BINARY_PATH.trim()) ||
      (env && env.AERO_IOS_NO_DOWNLOAD === "1")
    ) {
      throw syncErr;
    }
    getPlatformTarget(platform, arch);
  }

  const target = getPlatformTarget(platform, arch);
  const mirrorBaseUrl =
    env && typeof env.AERO_IOS_DOWNLOAD_MIRROR === "string"
      ? env.AERO_IOS_DOWNLOAD_MIRROR.trim()
      : "";
  const urls = buildReleaseUrls({
    version,
    platform,
    arch,
    mirrorBaseUrl: mirrorBaseUrl || undefined,
    releaseBaseUrlOverride,
  });
  const cacheBinaryPath = getCacheBinaryPath({ version, platform, arch, env });

  const archiveCandidates = [urls.downloadUrl];
  if (!releaseBaseUrlOverride) {
    if (urls.downloadUrl !== urls.officialArchiveUrl) {
      archiveCandidates.push(urls.officialArchiveUrl);
    }
    if (urls.downloadUrl !== urls.cnMirrorArchiveUrl) {
      archiveCandidates.push(urls.cnMirrorArchiveUrl);
    }
  }

  const tmpDir = fs.mkdtempSync(path.join(os.tmpdir(), `${TOOL_NAME}-dl-`));
  try {
    log(
      `Platform package "${target.packageName}" not found; downloading ${TOOL_NAME} ${urls.tag} (${target.goos}/${target.goarch})...`
    );

    const archivePath = path.join(tmpDir, urls.archiveName);
    let archiveBuf = null;
    let lastDownloadErr = null;
    for (const candidateUrl of archiveCandidates) {
      try {
        archiveBuf = await fetchBufferWithTimeout(candidateUrl, 120000);
        break;
      } catch (err) {
        lastDownloadErr = err;
        log(`Download attempt failed (${candidateUrl}): ${err instanceof Error ? err.message : String(err)}`);
      }
    }
    if (!archiveBuf) {
      throw buildMissingBinaryError(
        target,
        urls,
        lastDownloadErr instanceof Error ? lastDownloadErr.message : String(lastDownloadErr)
      );
    }
    fs.writeFileSync(archivePath, archiveBuf);

    let expectedSha =
      env && typeof env.AERO_IOS_EXPECTED_SHA256 === "string"
        ? env.AERO_IOS_EXPECTED_SHA256.trim()
        : "";
    if (!expectedSha) {
      const bundled =
        bundledChecksums !== undefined
          ? bundledChecksums
          : releaseBaseUrlOverride
            ? null
            : loadBundledChecksums();
      if (
        bundled &&
        bundled.tag === urls.tag &&
        bundled.files &&
        typeof bundled.files[urls.archiveName] === "string"
      ) {
        expectedSha = bundled.files[urls.archiveName].trim();
      }
    }
    if (!expectedSha) {
      let sumsText = null;
      try {
        sumsText = (await fetchBufferWithTimeout(urls.checksumsUrl, 20000)).toString("utf8");
      } catch (err) {
        if (!releaseBaseUrlOverride && env && env.AERO_IOS_ALLOW_MIRROR_CHECKSUM === "1") {
          log(
            `WARNING: Official checksum endpoint unreachable; falling back to mirror SHA256SUMS.txt because AERO_IOS_ALLOW_MIRROR_CHECKSUM=1 is set.`
          );
          sumsText = (await fetchBufferWithTimeout(urls.mirrorChecksumsUrl, 20000)).toString("utf8");
        } else {
          throw buildMissingBinaryError(
            target,
            urls,
            `Failed to fetch authoritative SHA256SUMS.txt from ${urls.checksumsUrl}: ${err instanceof Error ? err.message : String(err)}`
          );
        }
      }

      const sumsMap = parseSha256Sums(sumsText);
      expectedSha = sumsMap.get(urls.archiveName) || "";
      if (!expectedSha) {
        throw new Error(
          `SHA-256 verification failed: "${urls.archiveName}" was not found in SHA256SUMS.txt.`
        );
      }
    }

    const check = verifyFileSha256(archivePath, expectedSha);
    if (!check.ok) {
      throw new Error(
        `SHA-256 verification failed for ${urls.archiveName}: expected ${check.expected}, got ${check.actual}.`
      );
    }

    const extractDir = path.join(tmpDir, "extracted");
    fs.mkdirSync(extractDir, { recursive: true });
    extractArchive(archivePath, extractDir, target.archiveExt);

    const extractedBinary = findExtractedFile(extractDir, [target.binaryName]);
    if (!extractedBinary) {
      throw new Error(
        `Downloaded archive ${urls.archiveName} did not contain expected binary (${target.binaryName}).`
      );
    }

    const cacheDir = path.dirname(cacheBinaryPath);
    fs.mkdirSync(cacheDir, { recursive: true });
    const stagedPath = `${cacheBinaryPath}.tmp.${process.pid}.${Date.now()}`;
    fs.copyFileSync(extractedBinary, stagedPath);
    if (platform !== "win32") {
      fs.chmodSync(stagedPath, 0o755);
    }
    fs.renameSync(stagedPath, cacheBinaryPath);

    if (HAS_DARWIN_CMIO_HELPER && platform === "darwin") {
      const extractedCmio = findExtractedFile(extractDir, [CMIO_HELPER_NAME]);
      if (extractedCmio) {
        const cmioDest = path.join(cacheDir, CMIO_HELPER_NAME);
        const cmioStage = `${cmioDest}.tmp.${process.pid}.${Date.now()}`;
        fs.copyFileSync(extractedCmio, cmioStage);
        fs.chmodSync(cmioStage, 0o755);
        fs.renameSync(cmioStage, cmioDest);
      }
    }

    log(`Verified SHA-256 and cached binary at ${cacheBinaryPath}`);
    return {
      binaryPath: cacheBinaryPath,
      source: "downloaded",
    };
  } finally {
    fs.rmSync(tmpDir, { recursive: true, force: true });
  }
}

module.exports = {
  TOOL_NAME,
  PLATFORM_PACKAGES,
  OFFICIAL_RELEASE_BASE_URL,
  DEFAULT_CN_MIRROR_BASE_URL,
  SHA256_HEX_RE,
  getPlatformTarget,
  getCacheBinaryPath,
  normalizeSha256,
  parseSha256Sums,
  verifyFileSha256,
  buildReleaseUrls,
  resolveBinaryPath,
  ensureBinaryPath,
};
